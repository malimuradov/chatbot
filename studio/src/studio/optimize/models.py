"""Typed records for one optimizer run (M7).

A `Candidate` is one trial bundle plus its train/dev/test evaluation. The same
shape is used for the search phase and for the validation/held-out phases, with
`split` naming which report produced the numbers. Rows are serialized to
`trials.jsonl`; `report.json` adds the acceptance record and Pareto front.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any


@dataclass(slots=True)
class Candidate:
    number: int
    params: dict[str, Any]
    split: str = "train"
    bundle_path: str = ""
    bundle_sha256: str = ""
    bundle_version: str = ""
    quality: float = 0.0
    components: dict[str, float] = field(default_factory=dict)
    latency_p95_ms: float = 0.0
    cost_usd: float = 0.0
    errors: int = 0
    evaluated: int = 0
    aggregate: dict[str, Any] = field(default_factory=dict)
    failed: bool = False
    error: str = ""
    acceptance: dict[str, Any] | None = None

    def to_row(self) -> dict[str, Any]:
        return {
            "trial": self.number,
            "split": self.split,
            "params": dict(self.params),
            "quality": round(self.quality, 6),
            "components": {
                name: round(value, 6)
                for name, value in sorted(self.components.items())
            },
            "latency_p95_ms": round(self.latency_p95_ms, 3),
            "cost_usd": round(self.cost_usd, 9),
            "errors": self.errors,
            "evaluated": self.evaluated,
            "bundle": self.bundle_path,
            "bundle_version": self.bundle_version,
            "bundle_sha256": self.bundle_sha256,
            "failed": self.failed,
            "error": self.error,
        }


@dataclass(slots=True)
class OptimizeResult:
    study_name: str
    base_version: str
    space: dict[str, list[Any]]
    trials: list[Candidate]
    pareto: list[Candidate]
    accepted: Candidate | None
    accepted_version: str
    accepted_bundle: str
    dev: Candidate | None
    test: Candidate | None
    dev_verdicts: list[dict[str, Any]]
    acceptance: dict[str, Any] | None
    spent_usd: float
    stopped_reason: str
    generated_at: str
    out_dir: str
    report_paths: dict[str, str] = field(default_factory=dict)
    warnings: list[str] = field(default_factory=list)

    def summary(self) -> dict[str, Any]:
        successful = [trial for trial in self.trials if not trial.failed]
        return {
            "study": self.study_name,
            "base_version": self.base_version,
            "accepted_version": self.accepted_version,
            "accepted": self.accepted is not None,
            "stopped_reason": self.stopped_reason,
            "spent_usd": round(self.spent_usd, 9),
            "trials": len(self.trials),
            "failed_trials": len(self.trials) - len(successful),
            "best_quality": round(
                max((trial.quality for trial in successful), default=0.0), 6
            ),
            "pareto": [trial.number for trial in self.pareto],
            "dev": self.dev.to_row() if self.dev else None,
            "test": self.test.to_row() if self.test else None,
            "acceptance": self.acceptance,
            "accepted_bundle": self.accepted_bundle,
            "paths": dict(self.report_paths),
            "warnings": list(self.warnings),
        }


__all__ = ["Candidate", "OptimizeResult"]
