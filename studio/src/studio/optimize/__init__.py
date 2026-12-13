"""M7 optimizer: search chunking/retrieval/answer/prompt knobs with Optuna.

Public surface:

- `optimize` — run a bounded study and write bundles, reports, and a changelog.
- `OptimizeResult` / `Candidate` — typed artifacts of one run.
- `LiveTrialEvaluator` — evaluate a candidate bundle through the public `/chat`.
- `apply_params` / `search_space` — the only config-name-to-field mapping.
- `acceptance`, `quality_score`, `pareto_front` — the selection rule.

The optimizer rebuilds a bundle per trial and validates on train/dev/held-out
splits; only an accepted dev result is confirmed on test and gets a version bump.
"""

from __future__ import annotations

from studio.optimize.bot import BotProcess, resolve_binary
from studio.optimize.core import optimize
from studio.optimize.models import Candidate, OptimizeResult
from studio.optimize.params import (
    DEFAULT_SPACE,
    PARAM_KINDS,
    apply_params,
    search_space,
)
from studio.optimize.quality import (
    QUALITY_WEIGHTS,
    acceptance,
    pareto_front,
    quality_components,
    quality_score,
)
from studio.optimize.report import (
    append_changelog,
    render_report,
    report_payload,
    write_optimization_report,
)
from studio.optimize.runner import LiveTrialEvaluator, TrialEvaluator

__all__ = [
    "BotProcess",
    "Candidate",
    "DEFAULT_SPACE",
    "LiveTrialEvaluator",
    "OptimizeResult",
    "PARAM_KINDS",
    "QUALITY_WEIGHTS",
    "TrialEvaluator",
    "acceptance",
    "append_changelog",
    "apply_params",
    "optimize",
    "pareto_front",
    "quality_components",
    "quality_score",
    "render_report",
    "report_payload",
    "resolve_binary",
    "search_space",
    "write_optimization_report",
]
