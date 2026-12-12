"""Seeded and fresh evaluation-question generation.

`generate_seeded` is fully deterministic and offline: it builds questions from
document structure and text heuristics across all axes. `generate_fresh` adds
model-written questions through any OpenAI-compatible chat client, but only
after validating every expected chunk id against the bundle. `generate_questions`
combines both, removes duplicates, and assigns stratified train/dev/test splits.
"""

from __future__ import annotations

import random
from collections import Counter
from dataclasses import replace
from typing import Any, Iterable, Mapping, Protocol, Sequence

from qgen.axes import (
    CHUNK_AXES,
    PAIR_AXES,
    axis_applicable,
    excerpt,
    item_id,
    normalize_question,
    seeded_item,
    seeded_pair_item,
    unanswerable_count,
    unanswerable_item,
)
from qgen.models import (
    AXES,
    AXIS_ORDER,
    SPLIT_ORDER,
    Chunk,
    QGenItem,
    QGenResult,
)
from qgen.prompts import (
    DEFAULT_SYSTEM_PROMPT,
    QGenParseError,
    build_messages,
    parse_questions,
)

DEFAULT_SPLITS: dict[str, float] = {"train": 0.6, "dev": 0.2, "test": 0.2}


class ChatLike(Protocol):
    model: str

    def chat(
        self,
        messages: list[dict[str, Any]],
        *,
        temperature: float = 0.2,
        max_tokens: int = 700,
        stream: bool = False,
        on_token: Any = None,
        extra: dict[str, Any] | None = None,
    ) -> Any: ...


def _ordered_languages(
    languages: Iterable[str], default_language: str = "en"
) -> tuple[str, ...]:
    out: list[str] = []
    for lang in languages:
        lang = str(lang)
        if lang in ("en", "ru") and lang not in out:
            out.append(lang)
    if not out:
        out.append(default_language if default_language in ("en", "ru") else "en")
    return tuple(out)


def _group_chunks(chunks: Sequence[Chunk]) -> dict[str, list[Chunk]]:
    grouped: dict[str, list[Chunk]] = {}
    for chunk in chunks:
        grouped.setdefault(chunk.doc_id, []).append(chunk)
    return grouped


def _axis_available(axis: str, languages: Sequence[str], max_followups: int) -> bool:
    if axis == "cross_lingual":
        return len(languages) > 1
    if axis == "follow_up":
        return max_followups > 0
    return axis in CHUNK_AXES


def generate_seeded(
    chunks: Sequence[Chunk],
    *,
    languages: Iterable[str] = ("en", "ru"),
    seed: int = 0,
    questions_per_chunk: int = 2,
    min_per_axis: int = 1,
    max_followups: int = 3,
    bundle_version: str = "",
    build_id: str = "",
) -> tuple[list[QGenItem], list[str]]:
    """Build deterministic questions without any model or network access."""
    chunks = list(chunks)
    if not chunks:
        raise ValueError("qgen needs at least one chunk")
    langs = _ordered_languages(languages)
    by_doc = _group_chunks(chunks)
    rng = random.Random(f"qgen-seeded:{seed}")
    items: list[QGenItem] = []
    warnings: list[str] = []
    seen: set[tuple[str, str]] = set()
    counts: Counter[str] = Counter()

    def add(item: QGenItem) -> bool:
        key = (normalize_question(item.question), item.language)
        if key in seen:
            return False
        seen.add(key)
        items.append(item)
        counts[item.axis] += 1
        return True

    base_axes = [
        axis for axis in CHUNK_AXES if _axis_available(axis, langs, max_followups)
    ]
    if not base_axes:
        base_axes = ["direct"]
    rng.shuffle(base_axes)

    # Rotate axes across chunks so a small per-chunk budget still covers the set.
    cursor = 0
    per_chunk = max(1, int(questions_per_chunk))
    for chunk in chunks:
        applicable = [
            axis
            for axis in base_axes
            if axis_applicable(axis, chunk, langs, max_followups)
        ]
        if not applicable:
            applicable = ["direct"]
        chosen: list[str] = []
        for _ in range(per_chunk):
            picked: str | None = None
            for _ in range(len(base_axes)):
                axis = base_axes[cursor % len(base_axes)]
                cursor += 1
                if axis in applicable and axis not in chosen:
                    picked = axis
                    break
            if picked is None:
                for axis in applicable:
                    if axis not in chosen:
                        picked = axis
                        break
            if picked is None:
                break
            chosen.append(picked)
        for axis in chosen:
            add(
                seeded_item(
                    axis,
                    chunk,
                    languages=langs,
                    variant=rng.randrange(3),
                    bundle_version=bundle_version,
                    build_id=build_id,
                )
            )

    # Pair questions exercise synthesis/comparison over document structure.
    for doc_id in sorted(by_doc):
        doc_chunks = by_doc[doc_id]
        if len(doc_chunks) < 2:
            continue
        pairs = list(zip(doc_chunks, doc_chunks[1:]))
        rng.shuffle(pairs)
        for first, second in pairs[:2]:
            add(
                seeded_pair_item(
                    "multi_chunk",
                    first,
                    second,
                    variant=rng.randrange(3),
                    bundle_version=bundle_version,
                    build_id=build_id,
                )
            )
        if len({c.section for c in doc_chunks if c.section}) >= 2:
            first, second = rng.sample(doc_chunks, 2)
            add(
                seeded_pair_item(
                    "comparison",
                    first,
                    second,
                    variant=rng.randrange(3),
                    bundle_version=bundle_version,
                    build_id=build_id,
                )
            )

    # At least one genuinely unanswerable probe per language.
    for lang in langs:
        add(
            unanswerable_item(
                lang,
                variant=rng.randrange(unanswerable_count(lang)),
                bundle_version=bundle_version,
                build_id=build_id,
            )
        )

    # Honour qgen.min_per_axis even when the per-chunk axis rotation missed one.
    if min_per_axis > 0:
        for axis in AXES:
            if counts[axis] >= min_per_axis:
                continue
            if axis in CHUNK_AXES:
                candidates = [
                    chunk
                    for chunk in chunks
                    if axis_applicable(axis, chunk, langs, max_followups)
                ]
                rng.shuffle(candidates)
                for chunk in candidates:
                    if counts[axis] >= min_per_axis:
                        break
                    add(
                        seeded_item(
                            axis,
                            chunk,
                            languages=langs,
                            variant=counts[axis] + rng.randrange(3),
                            bundle_version=bundle_version,
                            build_id=build_id,
                        )
                    )
            elif axis in PAIR_AXES:
                doc_ids = sorted(by_doc)
                rng.shuffle(doc_ids)
                for doc_id in doc_ids:
                    if counts[axis] >= min_per_axis:
                        break
                    doc_chunks = by_doc[doc_id]
                    if len(doc_chunks) < 2:
                        continue
                    if axis == "comparison" and len(
                        {c.section for c in doc_chunks if c.section}
                    ) < 2:
                        continue
                    first, second = rng.sample(doc_chunks, 2)
                    add(
                        seeded_pair_item(
                            axis,
                            first,
                            second,
                            variant=counts[axis] + rng.randrange(3),
                            bundle_version=bundle_version,
                            build_id=build_id,
                        )
                    )
            elif axis == "unanswerable":
                for lang in langs:
                    for offset in range(unanswerable_count(lang)):
                        if counts[axis] >= min_per_axis:
                            break
                        add(
                            unanswerable_item(
                                lang,
                                variant=offset,
                                bundle_version=bundle_version,
                                build_id=build_id,
                            )
                        )
            if counts[axis] < min_per_axis:
                warnings.append(
                    f"could not reach min_per_axis={min_per_axis} for axis "
                    f"{axis!r} (got {counts[axis]})"
                )

    return items, warnings


def _infer_axis(
    expected: Sequence[str],
    language: str,
    by_id: Mapping[str, Chunk],
) -> str:
    if not expected:
        return "unanswerable"
    if len(expected) > 1:
        return "multi_chunk"
    chunk = by_id.get(expected[0])
    if chunk is not None and chunk.lang != language:
        return "cross_lingual"
    return "direct"


def _fresh_item(
    raw: Mapping[str, Any],
    source_chunk: Chunk,
    by_id: Mapping[str, Chunk],
    languages: Sequence[str],
    *,
    model: str,
    prompt_version: str,
    bundle_version: str,
    build_id: str,
    warnings: list[str],
) -> QGenItem | None:
    question = str(raw.get("question") or "").strip()
    if len(question) < 4:
        warnings.append(
            f"fresh question for {source_chunk.id!r} was empty or too short; dropped"
        )
        return None

    raw_language = str(raw.get("language") or source_chunk.lang).strip().lower()
    language = raw_language if raw_language in languages else source_chunk.lang

    raw_ids = raw.get("expected_chunk_ids") or raw.get("expected_chunks") or []
    if isinstance(raw_ids, str):
        raw_ids = [raw_ids]
    expected: list[str] = []
    for value in raw_ids:
        chunk_id = str(value)
        if chunk_id in by_id:
            if chunk_id not in expected:
                expected.append(chunk_id)
        else:
            warnings.append(
                f"fresh question for {source_chunk.id!r} referenced unknown chunk "
                f"{chunk_id!r}; id ignored"
            )

    raw_answerable = bool(raw.get("answerable", True))
    if not expected and raw_answerable:
        # Models sometimes omit the id for a question grounded in the source
        # chunk. Fall back to that chunk rather than losing a valid question.
        expected = [source_chunk.id]

    axis = str(raw.get("axis") or "").strip().lower()
    if axis not in AXIS_ORDER:
        axis = _infer_axis(expected, language, by_id)
    if not expected:
        axis = "unanswerable"
    elif axis == "unanswerable":
        axis = _infer_axis(expected, language, by_id)
    if axis in PAIR_AXES and len(expected) < 2:
        axis = _infer_axis(expected, language, by_id)
    if axis == "cross_lingual" and expected:
        if all(by_id[chunk_id].lang == language for chunk_id in expected):
            axis = "multi_chunk" if len(expected) > 1 else "direct"
    if axis in ("direct", "paraphrase") and len(expected) == 1:
        if by_id[expected[0]].lang != language:
            axis = "cross_lingual"

    context_raw = raw.get("context") or []
    context = tuple(
        {
            "role": str(message.get("role", "")),
            "content": str(message.get("content", "")),
        }
        for message in context_raw
        if isinstance(message, Mapping) and str(message.get("content", "")).strip()
    )
    if axis == "follow_up" and not context:
        axis = "direct"

    reference = str(raw.get("reference_answer") or raw.get("reference") or "").strip()
    if expected and not reference:
        reference = " ".join(excerpt(by_id[chunk_id]) for chunk_id in expected)[:900]
    if expected and not reference:
        warnings.append(
            f"fresh question for {source_chunk.id!r} had no reference answer; dropped"
        )
        return None

    difficulty = str(raw.get("difficulty") or "medium").strip().lower()
    if difficulty not in ("easy", "medium", "hard"):
        difficulty = "medium"
    kind = str(raw.get("kind") or "").strip() or {
        "direct": "factual",
        "paraphrase": "factual",
        "troubleshooting": "procedural",
        "how_to": "procedural",
        "numeric": "numeric",
        "policy": "policy",
        "cross_lingual": "factual",
        "multi_chunk": "synthesis",
        "comparison": "comparison",
        "follow_up": "contextual",
        "unanswerable": "refusal",
    }.get(axis, "factual")

    expected_ids = tuple(expected)
    return QGenItem(
        id=item_id(question, language, expected_ids),
        question=question,
        language=language,
        axis=axis,
        kind=kind,
        difficulty=difficulty,
        reference_answer=reference,
        expected_chunk_ids=expected_ids,
        expected_doc_ids=tuple(sorted({by_id[chunk_id].doc_id for chunk_id in expected})),
        answerable=bool(expected_ids),
        source="fresh",
        context=context,
        prompt_version=prompt_version,
        model=model,
        bundle_version=bundle_version,
        build_id=build_id,
    )


def generate_fresh(
    chunks: Sequence[Chunk],
    client: ChatLike,
    *,
    languages: Iterable[str] = ("en", "ru"),
    questions_per_chunk: int = 2,
    max_followups: int = 3,
    system_prompt: str = DEFAULT_SYSTEM_PROMPT,
    prompt_version: str = "qgen-v1",
    bundle_version: str = "",
    build_id: str = "",
) -> tuple[list[QGenItem], list[str]]:
    """Ask a model for questions, validating every claim against the bundle."""
    if client is None:
        raise ValueError("fresh generation requires a chat client")
    chunks = list(chunks)
    if not chunks or questions_per_chunk <= 0:
        return [], []
    langs = _ordered_languages(languages)
    by_id = {chunk.id: chunk for chunk in chunks}
    model = str(getattr(client, "model", "") or "")
    items: list[QGenItem] = []
    warnings: list[str] = []

    for index, chunk in enumerate(chunks):
        axes = [
            axis
            for axis in CHUNK_AXES
            if axis_applicable(axis, chunk, langs, max_followups)
        ]
        # Rotate the question language so fresh output also exercises
        # cross-lingual retrieval; the reference answer stays in chunk language.
        question_language = langs[index % len(langs)]
        messages = build_messages(
            system_prompt,
            [chunk],
            count=max(1, int(questions_per_chunk)),
            language=question_language,
            axes=axes or ["direct"],
            prompt_version=prompt_version,
            bundle_version=bundle_version,
            build_id=build_id,
        )
        try:
            result = client.chat(messages, temperature=0.7, max_tokens=1200)
        except Exception as exc:  # provider failures are non-fatal for a test-set build
            warnings.append(f"fresh qgen failed for chunk {chunk.id}: {exc}")
            continue
        text = getattr(result, "text", None)
        if text is None and isinstance(result, str):
            text = result
        if not isinstance(text, str):
            warnings.append(f"fresh qgen returned no text for chunk {chunk.id}")
            continue
        try:
            raw_questions = parse_questions(text)
        except QGenParseError as exc:
            warnings.append(f"fresh qgen response for chunk {chunk.id} was invalid: {exc}")
            continue

        accepted = 0
        for raw in raw_questions:
            if accepted >= questions_per_chunk:
                break
            item = _fresh_item(
                raw,
                chunk,
                by_id,
                langs,
                model=model,
                prompt_version=prompt_version,
                bundle_version=bundle_version,
                build_id=build_id,
                warnings=warnings,
            )
            if item is None:
                continue
            items.append(item)
            accepted += 1

    return items, warnings


def _normalize_splits(splits: Mapping[str, float] | None) -> dict[str, float]:
    if not splits:
        return dict(DEFAULT_SPLITS)
    out = {name: float(splits.get(name, 0.0)) for name in SPLIT_ORDER}
    total = sum(out.values())
    if total <= 0:
        raise ValueError("qgen splits must have a positive sum")
    if abs(total - 1.0) > 1e-6:
        raise ValueError("qgen splits must sum to 1.0")
    for name, value in out.items():
        if value < 0:
            raise ValueError(f"qgen split {name!r} must be >= 0")
    return out


def _allocate_counts(n: int, ratios: Sequence[float]) -> list[int]:
    raw = [n * ratio for ratio in ratios]
    counts = [int(value) for value in raw]
    remaining = n - sum(counts)
    order = sorted(
        range(len(ratios)),
        key=lambda index: (-(raw[index] - counts[index]), index),
    )
    for index in order[:remaining]:
        counts[index] += 1
    if n > 0 and counts[0] == 0:
        donor = max(range(len(counts)), key=lambda index: counts[index])
        if counts[donor] > 0:
            counts[donor] -= 1
            counts[0] += 1
    assert sum(counts) == n
    return counts


def assign_splits(
    items: Sequence[QGenItem],
    splits: Mapping[str, float] | None,
    seed: int,
) -> list[QGenItem]:
    """Deterministic train/dev/test assignment with no passage leakage.

    Questions about the same expected passage (or passage set) stay together in
    one split. Otherwise the same chunk could appear in both train and held-out
    data, which makes retrieval and judge scores look better than they are.
    Unanswerable probes are independent, so each is its own group. Group sizes
    are assigned greedily to the split with the most remaining capacity, which
    keeps split sizes close to the configured ratios.
    """
    ratios = _normalize_splits(splits)
    ratio_values = [ratios[name] for name in SPLIT_ORDER]

    groups: dict[tuple[str, ...], list[QGenItem]] = {}
    for item in items:
        if item.expected_chunk_ids:
            key = ("chunks", *sorted(item.expected_chunk_ids))
        else:
            key = ("unanswerable", item.id)
        groups.setdefault(key, []).append(item)

    keys = sorted(groups)
    random.Random(f"qgen-split:{seed}").shuffle(keys)

    targets = _allocate_counts(len(items), ratio_values)
    assigned_counts = [0] * len(SPLIT_ORDER)
    buckets: dict[str, list[list[QGenItem]]] = {name: [] for name in SPLIT_ORDER}
    for key in keys:
        group = groups[key]
        index = max(
            range(len(SPLIT_ORDER)),
            key=lambda i: (targets[i] - assigned_counts[i], -i),
        )
        buckets[SPLIT_ORDER[index]].append(group)
        assigned_counts[index] += len(group)

    # Guarantee every non-empty split gets at least one group when possible.
    for split in SPLIT_ORDER:
        if buckets[split] or not items:
            continue
        donor = max(SPLIT_ORDER, key=lambda name: len(buckets[name]))
        if len(buckets[donor]) > 1:
            buckets[split].append(buckets[donor].pop())

    assigned: list[QGenItem] = []
    for split in SPLIT_ORDER:
        for group in buckets[split]:
            assigned.extend(replace(item, split=split) for item in group)

    assigned.sort(
        key=lambda item: (
            SPLIT_ORDER.index(item.split) if item.split in SPLIT_ORDER else 99,
            item.language,
            AXIS_ORDER.get(item.axis, 99),
            item.question,
        )
    )
    return assigned


def _dedupe(
    items: Sequence[QGenItem],
) -> tuple[list[QGenItem], list[str]]:
    warnings: list[str] = []
    seen: dict[tuple[str, str], QGenItem] = {}
    out: list[QGenItem] = []
    for item in items:
        key = (normalize_question(item.question), item.language)
        previous = seen.get(key)
        if previous is None:
            seen[key] = item
            out.append(item)
            continue
        if previous.expected_chunk_ids != item.expected_chunk_ids:
            warnings.append(
                f"dropped duplicate question with conflicting expected chunks: "
                f"{item.question!r}"
            )
    return out, warnings


def _dedupe_warnings(warnings: Iterable[str]) -> list[str]:
    seen: set[str] = set()
    out: list[str] = []
    for warning in warnings:
        if warning not in seen:
            seen.add(warning)
            out.append(warning)
    return out


def generate_questions(
    chunks: Sequence[Chunk],
    *,
    languages: Iterable[str] = ("en", "ru"),
    default_language: str = "en",
    seed: int = 0,
    questions_per_chunk: int = 2,
    min_per_axis: int = 1,
    max_followups: int = 3,
    splits: Mapping[str, float] | None = None,
    client: ChatLike | None = None,
    fresh: bool = False,
    system_prompt: str = DEFAULT_SYSTEM_PROMPT,
    prompt_version: str = "qgen-v1",
    model: str = "",
    bundle_version: str = "",
    build_id: str = "",
) -> QGenResult:
    chunks = list(chunks)
    if not chunks:
        raise ValueError("qgen needs at least one chunk")
    langs = _ordered_languages(languages, default_language)
    if fresh and client is None:
        raise ValueError("fresh generation requires a chat client")
    if questions_per_chunk < 0:
        raise ValueError("questions_per_chunk must be >= 0")
    if min_per_axis < 0:
        raise ValueError("min_per_axis must be >= 0")

    seeded, warnings = generate_seeded(
        chunks,
        languages=langs,
        seed=seed,
        questions_per_chunk=questions_per_chunk,
        min_per_axis=min_per_axis,
        max_followups=max_followups,
        bundle_version=bundle_version,
        build_id=build_id,
    )
    fresh_items: list[QGenItem] = []
    if fresh:
        fresh_items, fresh_warnings = generate_fresh(
            chunks,
            client,  # type: ignore[arg-type]
            languages=langs,
            questions_per_chunk=questions_per_chunk,
            max_followups=max_followups,
            system_prompt=system_prompt,
            prompt_version=prompt_version,
            bundle_version=bundle_version,
            build_id=build_id,
        )
        warnings.extend(fresh_warnings)

    combined, duplicate_warnings = _dedupe([*seeded, *fresh_items])
    warnings.extend(duplicate_warnings)
    items = assign_splits(combined, splits, seed)

    valid_ids = {chunk.id for chunk in chunks}
    for item in items:
        missing = [cid for cid in item.expected_chunk_ids if cid not in valid_ids]
        if missing:
            raise ValueError(f"qgen item {item.id!r} references unknown chunks {missing}")
        if item.answerable != bool(item.expected_chunk_ids):
            raise ValueError(
                f"qgen item {item.id!r} has inconsistent answerable/expected chunks"
            )

    model_name = str(model or getattr(client, "model", "") or "")
    result = QGenResult(
        items=items,
        seed=seed,
        languages=langs,
        prompt_version=prompt_version,
        model=model_name,
        bundle_version=bundle_version,
        build_id=build_id,
        warnings=_dedupe_warnings(warnings),
        meta={
            "generator": "qgen",
            "fresh_enabled": bool(fresh),
            "questions_per_chunk": int(questions_per_chunk),
            "min_per_axis": int(min_per_axis),
            "max_followups": int(max_followups),
            "splits": _normalize_splits(splits),
            "axes": list(AXES),
        },
    )
    return result


__all__ = [
    "ChatLike",
    "DEFAULT_SPLITS",
    "assign_splits",
    "generate_fresh",
    "generate_questions",
    "generate_seeded",
]

