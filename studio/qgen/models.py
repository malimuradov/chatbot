"""Typed records shared by the question generator, evaluator, and optimizer.

`qgen` is a deliberately separate package from `studio`: it has no dependency on
the bot runtime, and it never imports the bot's answer prompt or models. The
records below are the stable JSONL contract used by M6 (eval) and M7 (optimize).
"""

from __future__ import annotations

from collections import Counter
from dataclasses import dataclass, field
from typing import Any, Iterable, Mapping

SPLIT_ORDER = ("train", "dev", "test")
SPLITS = frozenset(SPLIT_ORDER)

# Question axes. Keep this list stable: reports and optimizer splits group by it.
AXES = (
    "direct",
    "paraphrase",
    "troubleshooting",
    "how_to",
    "numeric",
    "policy",
    "cross_lingual",
    "multi_chunk",
    "comparison",
    "follow_up",
    "unanswerable",
)
AXIS_ORDER = {axis: index for index, axis in enumerate(AXES)}

DIFFICULTIES = ("easy", "medium", "hard")

SOURCES = ("seeded", "fresh")


def _as_tuple(value: Any) -> tuple[str, ...]:
    if value is None:
        return ()
    if isinstance(value, str):
        return (value,)
    return tuple(str(item) for item in value)


@dataclass(frozen=True, slots=True)
class Chunk:
    """One retrievable passage, copied out of a REAB bundle or a test fixture."""

    id: str
    doc_id: str
    doc_title: str
    section: str
    lang: str
    text: str
    ordinal: int = 0
    labels: tuple[str, ...] = ()

    def __post_init__(self) -> None:
        if not self.id:
            raise ValueError("chunk id must not be empty")
        if not self.doc_id:
            raise ValueError(f"chunk {self.id!r} has no doc_id")
        if not self.text.strip():
            raise ValueError(f"chunk {self.id!r} has empty text")
        if not self.lang:
            raise ValueError(f"chunk {self.id!r} has no language")
        object.__setattr__(self, "section", self.section.strip())
        object.__setattr__(self, "labels", _as_tuple(self.labels))


@dataclass(frozen=True, slots=True)
class QGenItem:
    """One evaluation question with its ground truth.

    `answerable` is always derived from `expected_chunk_ids`: a question with no
    expected passage is an unanswerable/refusal probe, and a question with
    expected passages must have at least one. `expected_doc_ids` is derived from
    the chunks so evaluators do not have to parse chunk ids.
    """

    id: str
    question: str
    language: str
    axis: str
    kind: str
    difficulty: str
    reference_answer: str
    expected_chunk_ids: tuple[str, ...]
    expected_doc_ids: tuple[str, ...]
    answerable: bool
    source: str
    split: str = ""
    context: tuple[dict[str, str], ...] = ()
    prompt_version: str = ""
    model: str = ""
    bundle_version: str = ""
    build_id: str = ""

    def __post_init__(self) -> None:
        if not self.id:
            raise ValueError("qgen item id must not be empty")
        if not self.question.strip():
            raise ValueError(f"qgen item {self.id!r} has an empty question")
        if self.axis not in AXIS_ORDER:
            raise ValueError(f"qgen item {self.id!r} has unknown axis {self.axis!r}")
        if self.language not in ("en", "ru"):
            raise ValueError(
                f"qgen item {self.id!r} has unsupported language {self.language!r}"
            )
        if self.difficulty not in DIFFICULTIES:
            raise ValueError(
                f"qgen item {self.id!r} has bad difficulty {self.difficulty!r}"
            )
        if self.source not in SOURCES:
            raise ValueError(f"qgen item {self.id!r} has bad source {self.source!r}")
        if self.split and self.split not in SPLITS:
            raise ValueError(f"qgen item {self.id!r} has bad split {self.split!r}")
        object.__setattr__(self, "question", self.question.strip())
        object.__setattr__(self, "reference_answer", self.reference_answer.strip())
        object.__setattr__(self, "expected_chunk_ids", _as_tuple(self.expected_chunk_ids))
        object.__setattr__(self, "expected_doc_ids", _as_tuple(self.expected_doc_ids))
        object.__setattr__(
            self,
            "context",
            tuple(
                {"role": str(m.get("role", "")), "content": str(m.get("content", ""))}
                for m in self.context
                if isinstance(m, Mapping) and str(m.get("content", "")).strip()
            ),
        )

    def to_row(self) -> dict[str, Any]:
        return {
            "id": self.id,
            "question": self.question,
            "language": self.language,
            "axis": self.axis,
            "kind": self.kind,
            "difficulty": self.difficulty,
            "reference_answer": self.reference_answer,
            "expected_chunk_ids": list(self.expected_chunk_ids),
            "expected_doc_ids": list(self.expected_doc_ids),
            "answerable": self.answerable,
            "source": self.source,
            "split": self.split,
            "context": [dict(m) for m in self.context],
            "prompt_version": self.prompt_version,
            "model": self.model,
            "bundle_version": self.bundle_version,
            "build_id": self.build_id,
        }

    @classmethod
    def from_row(cls, row: Mapping[str, Any]) -> "QGenItem":
        expected = _as_tuple(row.get("expected_chunk_ids"))
        return cls(
            id=str(row.get("id") or ""),
            question=str(row.get("question") or ""),
            language=str(row.get("language") or "en"),
            axis=str(row.get("axis") or "direct"),
            kind=str(row.get("kind") or "factual"),
            difficulty=str(row.get("difficulty") or "medium"),
            reference_answer=str(row.get("reference_answer") or ""),
            expected_chunk_ids=expected,
            expected_doc_ids=_as_tuple(row.get("expected_doc_ids")),
            answerable=bool(row.get("answerable", bool(expected))),
            source=str(row.get("source") or "seeded"),
            split=str(row.get("split") or ""),
            context=tuple(row.get("context") or ()),
            prompt_version=str(row.get("prompt_version") or ""),
            model=str(row.get("model") or ""),
            bundle_version=str(row.get("bundle_version") or ""),
            build_id=str(row.get("build_id") or ""),
        )


def summarize_items(items: Iterable[QGenItem]) -> dict[str, Any]:
    items = list(items)
    axis_counts = Counter(item.axis for item in items)
    split_counts = Counter(item.split for item in items)
    source_counts = Counter(item.source for item in items)
    language_counts = Counter(item.language for item in items)
    return {
        "total": len(items),
        "answerable": sum(1 for item in items if item.answerable),
        "unanswerable": sum(1 for item in items if not item.answerable),
        "seeded": source_counts.get("seeded", 0),
        "fresh": source_counts.get("fresh", 0),
        "by_axis": {axis: axis_counts.get(axis, 0) for axis in AXES},
        "by_split": {split: split_counts.get(split, 0) for split in SPLIT_ORDER},
        "by_language": dict(sorted(language_counts.items())),
    }


@dataclass(slots=True)
class QGenResult:
    """Generated questions plus provenance and non-fatal generation warnings."""

    items: list[QGenItem]
    seed: int
    languages: tuple[str, ...]
    prompt_version: str
    model: str
    bundle_version: str
    build_id: str
    warnings: list[str] = field(default_factory=list)
    meta: dict[str, Any] = field(default_factory=dict)

    def summary(self) -> dict[str, Any]:
        out = {
            "seed": self.seed,
            "languages": list(self.languages),
            "prompt_version": self.prompt_version,
            "model": self.model,
            "bundle_version": self.bundle_version,
            "build_id": self.build_id,
            "warnings": list(self.warnings),
        }
        out.update(summarize_items(self.items))
        out.update(self.meta)
        return out

    def write_jsonl(self, path: str | Any) -> Any:
        from qgen.serialization import write_jsonl

        return write_jsonl(path, self.items)

    def write_meta(self, path: str | Any, extra: Mapping[str, Any] | None = None) -> Any:
        from qgen.serialization import write_meta

        return write_meta(path, self, extra=extra)

    @classmethod
    def read_jsonl(cls, path: str | Any) -> list[QGenItem]:
        from qgen.serialization import read_jsonl

        return read_jsonl(path)
