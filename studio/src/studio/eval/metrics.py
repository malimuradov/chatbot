"""Deterministic evaluator checks and aggregates.

These functions are intentionally pure: they turn one bot reply and one piece of
ground truth into numbers. The judge adds semantic scoring, but retrieval, cite
validity, refusal behavior, invented numbers, latency, and cost are all measured
without a model so they stay stable across judge providers.
"""

from __future__ import annotations

import re
from collections import Counter, defaultdict
from typing import Any, Iterable, Mapping, Sequence

from studio.eval.models import EvalRow
from studio.text import tokenize

_SOURCES_LINE_RE = re.compile(r"^\s*\[\d+\]\s+.*$", re.M)
_CITATION_RE = re.compile(r"\[\d{1,3}\]")
_NUMBER_RE = re.compile(r"(?<![\w.])\d+(?:[.,]\d+)?(?![\w.])")

REFUSAL_MARKERS = (
    "don't know",
    "do not know",
    "couldn't find",
    "could not find",
    "cannot find",
    "can't find",
    "no answer",
    "not in the documentation",
    "не нашёл",
    "не нашел",
    "не знаю",
    "нет ответа",
    "не указано",
    "не содержится",
)

# A small stopword set; content-token overlap is only a weak deterministic
# cross-check, never the acceptance signal.
_STOPWORDS = frozenset(
    {
        "the",
        "a",
        "an",
        "and",
        "or",
        "of",
        "to",
        "in",
        "on",
        "for",
        "with",
        "is",
        "are",
        "be",
        "was",
        "were",
        "it",
        "this",
        "that",
        "as",
        "at",
        "by",
        "from",
        "if",
        "you",
        "your",
        "we",
        "can",
        "will",
        "not",
        "и",
        "в",
        "во",
        "на",
        "с",
        "со",
        "по",
        "к",
        "ко",
        "о",
        "об",
        "из",
        "от",
        "до",
        "за",
        "для",
        "это",
        "как",
        "что",
        "не",
        "или",
        "а",
        "но",
        "же",
        "ли",
        "бы",
    }
)


def answer_body(text: str) -> str:
    """Drop the rendered Sources block before lexical/judge checks."""
    return _SOURCES_LINE_RE.sub("", text or "").strip()


def _mean(values: Sequence[float]) -> float:
    return (sum(values) / len(values)) if values else 0.0


def _rate(values: Iterable[bool]) -> float:
    items = list(values)
    return (sum(1 for value in items if value) / len(items)) if items else 0.0


def percentile(values: Sequence[float], fraction: float) -> float:
    """Nearest-rank percentile; deterministic for small samples."""
    if not values:
        return 0.0
    ordered = sorted(values)
    if fraction <= 0:
        return ordered[0]
    if fraction >= 1:
        return ordered[-1]
    import math

    index = max(0, min(len(ordered) - 1, math.ceil(fraction * len(ordered)) - 1))
    return ordered[index]


def stats(values: Sequence[float]) -> dict[str, Any]:
    if not values:
        return {"n": 0, "mean": 0.0, "p50": 0.0, "p95": 0.0, "max": 0.0}
    return {
        "n": len(values),
        "mean": round(_mean(values), 3),
        "p50": round(percentile(values, 0.5), 3),
        "p95": round(percentile(values, 0.95), 3),
        "max": round(max(values), 3),
    }


def retrieval_metrics(
    expected_chunk_ids: Sequence[str],
    ranked_chunk_ids: Sequence[str],
    k: int,
) -> dict[str, Any]:
    """hit@1, hit@k, recall@k, and MRR for one answerable question."""
    expected = list(dict.fromkeys(expected_chunk_ids))
    ranked = list(ranked_chunk_ids)
    if not expected:
        return {}
    k = max(1, int(k))
    top = ranked[:k]
    matches = [chunk_id for chunk_id in expected if chunk_id in top]
    rank = next(
        (index + 1 for index, chunk_id in enumerate(top) if chunk_id in expected),
        None,
    )
    return {
        "k": k,
        "rank": rank,
        "hit@1": bool(rank == 1),
        "hit@k": bool(matches),
        "recall@k": round(len(matches) / len(expected), 4),
        "mrr": round(1.0 / rank, 4) if rank else 0.0,
    }


def citation_checks(
    citations: Sequence[int],
    sources: Sequence[Any],
    expected_chunk_ids: Sequence[str],
) -> dict[str, Any]:
    """Validate citation indices and whether a cited source is relevant."""
    source_count = len(sources)
    valid = [index for index in citations if 1 <= index <= source_count]
    out_of_range = [index for index in citations if index < 1 or index > source_count]
    cited_chunks = {
        getattr(sources[index - 1], "chunk_id", "")
        for index in valid
        if 0 <= index - 1 < source_count
    }
    expected = set(expected_chunk_ids)
    return {
        "citation_present": bool(citations),
        "citation_valid": not out_of_range,
        "citation_out_of_range": out_of_range,
        "cited_expected_source": bool(cited_chunks & expected) if expected else None,
        "cited_chunk_ids": sorted(chunk for chunk in cited_chunks if chunk),
    }


def _normalize_number(value: str) -> str:
    text = value.replace(",", ".").strip()
    try:
        number = float(text)
    except ValueError:
        return text
    if number.is_integer():
        return str(int(number))
    return format(number, "f").rstrip("0").rstrip(".")


def numbers_check(
    answer: str,
    source_texts: Sequence[str],
    reference: str,
) -> dict[str, Any]:
    """Find numbers in the answer that no source or reference supports."""
    body = _CITATION_RE.sub("", answer_body(answer))
    answer_numbers = [_normalize_number(m) for m in _NUMBER_RE.findall(body)]
    if not answer_numbers:
        return {"unsupported_numbers": [], "number_count": 0}
    known: set[str] = set()
    for text in list(source_texts) + [reference]:
        for match in _NUMBER_RE.findall(text or ""):
            known.add(_normalize_number(match))
    unsupported = [number for number in answer_numbers if number not in known]
    # Preserve order, drop duplicates.
    unsupported = list(dict.fromkeys(unsupported))
    return {"unsupported_numbers": unsupported, "number_count": len(answer_numbers)}


def lexical_overlap(answer: str, source_texts: Sequence[str]) -> float:
    """Weak, deterministic content-token overlap in [0, 1]."""
    answer_tokens = [
        token
        for token in tokenize(answer_body(answer))
        if token not in _STOPWORDS and len(token) > 2
    ]
    if not answer_tokens:
        return 0.0
    source_tokens: set[str] = set()
    for text in source_texts:
        source_tokens.update(tokenize(text or ""))
    if not source_tokens:
        return 0.0
    covered = sum(1 for token in answer_tokens if token in source_tokens)
    return round(covered / len(answer_tokens), 4)


def is_refusal(answer: str) -> bool:
    lowered = (answer or "").lower()
    return any(marker in lowered for marker in REFUSAL_MARKERS)


def refusal_check(row: EvalRow) -> dict[str, Any]:
    """Unanswerable probes must refuse/hand off; answerable turns must not."""
    reply = row.reply
    refused = reply.handoff or is_refusal(reply.text)
    if row.answerable:
        ok = refused if reply.degraded else not refused
    else:
        ok = refused
    return {"refused": refused, "refusal_ok": ok}


def _judge_scores(rows: Iterable[EvalRow]) -> list[int]:
    scores: list[int] = []
    for row in rows:
        if row.judge and isinstance(row.judge.get("score"), int):
            scores.append(int(row.judge["score"]))
    return scores


def aggregate_rows(
    rows: Sequence[EvalRow],
    *,
    top_k: int,
    judge_pass_threshold: int = 3,
) -> dict[str, Any]:
    """Overall metrics for a set of rows. Never raises on partial rows."""
    evaluated = [row for row in rows if not row.error]
    answerable = [row for row in evaluated if row.answerable]
    unanswerable = [row for row in evaluated if not row.answerable]
    retrieval_rows = [row for row in answerable if "hit@k" in row.retrieval]
    judged_rows = [row for row in evaluated if row.judge and "score" in row.judge]

    hit1 = [bool(row.retrieval.get("hit@1")) for row in retrieval_rows]
    hitk = [bool(row.retrieval.get("hit@k")) for row in retrieval_rows]
    recall = [float(row.retrieval.get("recall@k", 0.0)) for row in retrieval_rows]
    mrr = [float(row.retrieval.get("mrr", 0.0)) for row in retrieval_rows]

    citation_valid = [bool(row.checks.get("citation_valid")) for row in evaluated]
    citation_present = [bool(row.checks.get("citation_present")) for row in answerable]
    cited_expected = [
        bool(row.checks.get("cited_expected_source"))
        for row in answerable
        if row.checks.get("cited_expected_source") is not None
    ]
    language_ok = [bool(row.checks.get("language_ok")) for row in evaluated]
    refusal_ok = [
        bool(row.checks.get("refusal_ok"))
        for row in unanswerable
        if "refusal_ok" in row.checks
    ]

    judge_scores = _judge_scores(judged_rows)
    correctness = [
        float(row.judge.get("correctness", 0.0)) for row in judged_rows
    ]
    groundedness = [
        float(row.judge.get("groundedness", 0.0)) for row in judged_rows
    ]
    distribution = Counter(judge_scores)

    client_latency = [row.reply.client_latency_ms for row in evaluated]
    engine_latency = [row.reply.latency_ms for row in evaluated if row.reply.latency_ms]
    llm_latency = [
        row.reply.llm_latency_ms for row in evaluated if row.reply.llm_latency_ms
    ]
    ttft = [
        row.reply.client_ttft_ms or row.reply.ttft_ms
        for row in evaluated
        if (row.reply.client_ttft_ms or row.reply.ttft_ms)
    ]
    prompt_tokens = sum(row.reply.prompt_tokens for row in evaluated)
    completion_tokens = sum(row.reply.completion_tokens for row in evaluated)
    total_cost = sum(row.reply.cost_usd for row in evaluated)

    unsupported_rows = [
        row for row in evaluated if row.checks.get("unsupported_numbers")
    ]
    degraded = sum(1 for row in evaluated if row.reply.degraded)
    cached = sum(1 for row in evaluated if row.reply.cached)
    handoff = sum(1 for row in evaluated if row.reply.handoff)
    rate_limited = sum(1 for row in evaluated if row.reply.rate_limited)

    return {
        "total": len(rows),
        "evaluated": len(evaluated),
        "errors": len(rows) - len(evaluated),
        "answerable": len(answerable),
        "unanswerable": len(unanswerable),
        "retrieval": {
            "n": len(retrieval_rows),
            "hit@1": round(_rate(hit1), 4),
            "hit@k": round(_rate(hitk), 4),
            "recall@k": round(_mean(recall), 4),
            "mrr": round(_mean(mrr), 4),
            "k": int(top_k),
        },
        "answering": {
            "citation_valid_rate": round(_rate(citation_valid), 4),
            "citation_present_rate": round(_rate(citation_present), 4),
            "cited_expected_rate": round(_rate(cited_expected), 4),
            "language_ok_rate": round(_rate(language_ok), 4),
            "refusal_ok_rate": round(_rate(refusal_ok), 4),
            "unsupported_number_rows": len(unsupported_rows),
            "degraded": degraded,
            "cached": cached,
            "handoff": handoff,
            "rate_limited": rate_limited,
        },
        "judge": {
            "n": len(judged_rows),
            "mean_score": round(_mean([float(score) for score in judge_scores]), 4),
            "pass_rate": round(
                _rate([score >= judge_pass_threshold for score in judge_scores]), 4
            ),
            "pass_threshold": int(judge_pass_threshold),
            "mean_correctness": round(_mean(correctness), 4),
            "mean_groundedness": round(_mean(groundedness), 4),
            "distribution": {
                str(score): distribution.get(score, 0) for score in range(5)
            },
        },
        "latency": {
            "client_ms": stats(client_latency),
            "engine_ms": stats(engine_latency),
            "llm_ms": stats(llm_latency),
            "ttft_ms": stats(ttft),
        },
        "tokens": {
            "prompt_total": prompt_tokens,
            "completion_total": completion_tokens,
            "total": prompt_tokens + completion_tokens,
            "mean_total": round(
                (prompt_tokens + completion_tokens) / len(evaluated), 3
            )
            if evaluated
            else 0.0,
        },
        "cost": {
            "total_usd": round(total_cost, 9),
            "mean_usd": round(total_cost / len(evaluated), 9) if evaluated else 0.0,
        },
    }


def _row_compact(row: EvalRow) -> dict[str, Any]:
    score = row.judge.get("score") if row.judge else None
    return {
        "n": 1,
        "hit@k": bool(row.retrieval.get("hit@k")) if "hit@k" in row.retrieval else None,
        "mrr": float(row.retrieval.get("mrr", 0.0)) if "mrr" in row.retrieval else None,
        "judge_score": score if isinstance(score, int) else None,
        "citation_valid": bool(row.checks.get("citation_valid")),
        "latency_ms": row.reply.client_latency_ms,
    }


def group_summary(rows: Sequence[EvalRow], key: str) -> dict[str, Any]:
    """Compact per-group metrics for reports (axis, language, split)."""
    groups: dict[str, list[EvalRow]] = defaultdict(list)
    for row in rows:
        if row.error:
            continue
        value = getattr(row, key, "")
        groups[str(value or "unknown")].append(row)
    out: dict[str, Any] = {}
    for name in sorted(groups):
        group = groups[name]
        retrieval = [row for row in group if "hit@k" in row.retrieval]
        judge_scores = [
            int(row.judge["score"])
            for row in group
            if row.judge and isinstance(row.judge.get("score"), int)
        ]
        refusals = [
            bool(row.checks.get("refusal_ok"))
            for row in group
            if not row.answerable and "refusal_ok" in row.checks
        ]
        out[name] = {
            "n": len(group),
            "hit@k": round(
                _rate([bool(row.retrieval.get("hit@k")) for row in retrieval]), 4
            ),
            "mrr": round(
                _mean([float(row.retrieval.get("mrr", 0.0)) for row in retrieval]), 4
            ),
            "judge_mean": round(
                _mean([float(score) for score in judge_scores]), 4
            ),
            "citation_valid_rate": round(
                _rate([bool(row.checks.get("citation_valid")) for row in group]), 4
            ),
            "refusal_ok_rate": round(_rate(refusals), 4) if refusals else None,
            "p95_latency_ms": round(
                percentile([row.reply.client_latency_ms for row in group], 0.95), 3
            ),
        }
    return out


__all__ = [
    "REFUSAL_MARKERS",
    "aggregate_rows",
    "answer_body",
    "citation_checks",
    "group_summary",
    "is_refusal",
    "lexical_overlap",
    "numbers_check",
    "percentile",
    "refusal_check",
    "retrieval_metrics",
    "stats",
]
