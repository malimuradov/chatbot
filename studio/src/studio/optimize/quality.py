"""Candidate quality, acceptance rule, and Pareto front.

An optimizer trial is a bundle plus an evaluation report. This module turns the
aggregate into one comparable number without hiding what it is made of:

- retrieval: `hit@k` over answerable questions (the passage was retrieved)
- judge: pass rate from the separate judge model, when judging is enabled
- citation: share of replies whose numeric citations resolve to returned sources
- refusal: correct refusal/handoff on unanswerable probes
- language: reply language matched the question language

Weights are fixed and renormalized over the components actually present, so a
deterministic-only run (no judge) is still comparable with a judged run, but the
report always shows which components contributed.
"""

from __future__ import annotations

from typing import Any, Iterable, Protocol

QUALITY_WEIGHTS: dict[str, float] = {
    "retrieval": 0.35,
    "judge": 0.25,
    "citation": 0.15,
    "refusal": 0.15,
    "language": 0.10,
}


def quality_components(aggregate: dict[str, Any]) -> dict[str, float]:
    """Return the present quality components, each in [0, 1]."""
    retrieval = aggregate.get("retrieval") or {}
    answering = aggregate.get("answering") or {}
    judge = aggregate.get("judge") or {}
    components: dict[str, float] = {}

    if int(retrieval.get("n", 0) or 0) > 0:
        components["retrieval"] = float(retrieval.get("hit@k", 0.0) or 0.0)
    if int(judge.get("n", 0) or 0) > 0:
        components["judge"] = float(judge.get("pass_rate", 0.0) or 0.0)
    if int(aggregate.get("answerable", 0) or 0) > 0:
        components["citation"] = float(
            answering.get("citation_valid_rate", 0.0) or 0.0
        )
    refusal_ok = answering.get("refusal_ok_rate")
    if int(aggregate.get("unanswerable", 0) or 0) > 0 and refusal_ok is not None:
        components["refusal"] = float(refusal_ok or 0.0)
    if int(aggregate.get("evaluated", 0) or 0) > 0:
        components["language"] = float(
            answering.get("language_ok_rate", 0.0) or 0.0
        )
    return components


def quality_score(aggregate: dict[str, Any]) -> float:
    """Weighted mean of the available quality components."""
    components = quality_components(aggregate)
    total_weight = sum(QUALITY_WEIGHTS[name] for name in components)
    if total_weight <= 0:
        return 0.0
    score = sum(
        QUALITY_WEIGHTS[name] * value for name, value in components.items()
    ) / total_weight
    return round(max(0.0, min(1.0, score)), 6)


def acceptance(
    aggregate: dict[str, Any],
    *,
    quality_floor: float,
    latency_budget_p95_ms: float,
) -> dict[str, Any]:
    """Apply the documented acceptance rule to one dev-split report."""
    quality = quality_score(aggregate)
    latency = float((aggregate.get("latency") or {}).get("client_ms", {}).get("p95", 0.0))
    errors = int(aggregate.get("errors", 0) or 0)
    evaluated = int(aggregate.get("evaluated", 0) or 0)
    checks = {
        "quality": {
            "ok": quality >= quality_floor,
            "value": quality,
            "floor": quality_floor,
        },
        "latency_p95": {
            "ok": latency <= latency_budget_p95_ms,
            "value": latency,
            "budget_ms": latency_budget_p95_ms,
        },
        "errors": {"ok": errors == 0, "value": errors},
        "evaluated": {"ok": evaluated > 0, "value": evaluated},
    }
    return {
        "accepted": all(check["ok"] for check in checks.values()),
        "quality": quality,
        "components": quality_components(aggregate),
        "latency_p95_ms": latency,
        "errors": errors,
        "evaluated": evaluated,
        "checks": checks,
    }


class _Tradeoff(Protocol):
    quality: float
    latency_p95_ms: float
    cost_usd: float
    failed: bool


def pareto_front(trials: Iterable[_Tradeoff]) -> list[_Tradeoff]:
    """Non-dominated trials over (quality↑, latency↓, cost↓), best first."""
    candidates = [trial for trial in trials if not trial.failed]
    front: list[_Tradeoff] = []
    for candidate in candidates:
        dominated = False
        for other in candidates:
            if other is candidate:
                continue
            no_worse = (
                other.quality >= candidate.quality
                and other.latency_p95_ms <= candidate.latency_p95_ms
                and other.cost_usd <= candidate.cost_usd
            )
            strictly_better = (
                other.quality > candidate.quality
                or other.latency_p95_ms < candidate.latency_p95_ms
                or other.cost_usd < candidate.cost_usd
            )
            if no_worse and strictly_better:
                dominated = True
                break
        if not dominated:
            front.append(candidate)
    front.sort(
        key=lambda trial: (
            -trial.quality,
            trial.latency_p95_ms,
            trial.cost_usd,
        )
    )
    return front


__all__ = [
    "QUALITY_WEIGHTS",
    "acceptance",
    "pareto_front",
    "quality_components",
    "quality_score",
]
