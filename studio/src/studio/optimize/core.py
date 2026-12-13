"""Optuna-driven optimizer over chunking, retrieval, answer, and prompt knobs.

Flow per trial:

1. apply the sampled parameter dict to a deep copy of the Studio config,
2. rebuild the bundle (chunking changes the chunks; runtime knobs live in the
   manifest),
3. ask the trial evaluator for a train-split `EvalReport`,
4. record quality/latency/cost and hand the scalar to Optuna.

After the search, the best candidates by train quality are validated on the dev
split in order; the first one that satisfies the acceptance rule is confirmed on
the held-out test split, rewritten with a bumped `bundle.version`, and written
under `accepted/bundle.reab`. The held-out numbers are reported but never used
to choose or accept a candidate.

Hard limits: `optimize.max_iterations` bounds attempted trials and
`optimize.max_spend_usd` stops the run before the next evaluation once the
reported cost reaches the cap (0 disables the spend cap). Spend is what the
evaluator reports for answer and judge model tokens at the configured prices;
bundle builds themselves are local and free.
"""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any, Callable, Iterable, Sequence

import optuna

from qgen.models import QGenItem

from studio.bundle import rewrite_bundle, utc_now
from studio.config import StudioConfig
from studio.eval import EvalReport, write_report
from studio.ingest.pipeline import build_bundle
from studio.optimize.models import Candidate, OptimizeResult
from studio.optimize.params import apply_params, search_space
from studio.optimize.quality import (
    acceptance,
    pareto_front,
    quality_components,
    quality_score,
)
from studio.optimize.report import write_optimization_report
from studio.versions import bump_patch, check_version

EVAL_CANDIDATES = 3

optuna.logging.set_verbosity(optuna.logging.WARNING)


def _limit(items: Sequence[QGenItem], limit: int) -> list[QGenItem]:
    if limit > 0:
        return list(items[:limit])
    return list(items)


def _split_items(
    items: Iterable[QGenItem], cfg: StudioConfig
) -> tuple[list[QGenItem], list[QGenItem], list[QGenItem], list[str]]:
    by_split: dict[str, list[QGenItem]] = {"train": [], "dev": [], "test": []}
    warnings: list[str] = []
    for item in items:
        name = item.split if item.split in by_split else ""
        if not name:
            warnings.append(
                f"question {item.id!r} has no train/dev/test split; it was skipped"
            )
            continue
        by_split[name].append(item)
    train = _limit(by_split["train"], cfg.optimize.train_limit)
    dev = _limit(by_split["dev"], cfg.optimize.dev_limit)
    test = _limit(by_split["test"], cfg.optimize.test_limit)
    if not train:
        raise ValueError(
            "no train-split questions; run `studio qgen` and pass its questions.jsonl"
        )
    if not dev:
        raise ValueError(
            "no dev-split questions; the acceptance rule needs a validation split"
        )
    if not test:
        warnings.append(
            "no test-split questions; the held-out confirmation is skipped"
        )
    return train, dev, test, warnings


def _record(
    *,
    number: int,
    params: dict[str, Any],
    report: EvalReport,
    split: str,
    bundle_path: Path,
    bundle_sha256: str,
    bundle_version: str,
) -> Candidate:
    aggregate = report.aggregate
    latency = (aggregate.get("latency") or {}).get("client_ms") or {}
    return Candidate(
        number=number,
        params=dict(params),
        split=split,
        bundle_path=str(bundle_path),
        bundle_sha256=bundle_sha256,
        bundle_version=bundle_version,
        quality=quality_score(aggregate),
        components=quality_components(aggregate),
        latency_p95_ms=float(latency.get("p95", 0.0) or 0.0),
        cost_usd=float((aggregate.get("cost") or {}).get("total_usd", 0.0) or 0.0),
        errors=int(aggregate.get("errors", 0) or 0),
        evaluated=int(aggregate.get("evaluated", 0) or 0),
        aggregate=aggregate,
    )


def _failed(
    *,
    number: int,
    params: dict[str, Any],
    split: str,
    error: str,
    bundle_path: Path | None = None,
    bundle_sha256: str = "",
    bundle_version: str = "",
) -> Candidate:
    return Candidate(
        number=number,
        params=dict(params),
        split=split,
        bundle_path=str(bundle_path or ""),
        bundle_sha256=bundle_sha256,
        bundle_version=bundle_version,
        failed=True,
        error=error,
    )


def _write_json(path: Path, payload: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(
        json.dumps(payload, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
        encoding="utf-8",
    )


def _eval_and_write(
    evaluator: Any,
    bundle_path: Path,
    items: Sequence[QGenItem],
    *,
    split: str,
    out_dir: Path,
) -> EvalReport:
    report = evaluator.evaluate(bundle_path, items, split=split)
    write_report(report, out_dir)
    return report


def _trial_version(base: str, number: int) -> str:
    return f"{base}+trial.{number}"


def optimize(
    cfg: StudioConfig,
    questions: Sequence[QGenItem],
    *,
    evaluator: Any,
    out_dir: str | Path | None = None,
    trials: int | None = None,
    seed: int | None = None,
    accepted_version: str | None = None,
    clock: Callable[[], str] = utc_now,
    progress: Callable[[str], None] | None = None,
) -> OptimizeResult:
    """Run the study and persist every artifact under `<out_dir>/<study_name>`."""
    space = search_space(cfg)
    train, dev, test, warnings = _split_items(questions, cfg)
    limit = trials if trials is not None else cfg.optimize.max_iterations
    if limit < 1:
        raise ValueError("optimize.max_iterations must be >= 1")
    sampler_name = (cfg.optimize.sampler or "tpe").strip().lower()
    if sampler_name == "random":
        sampler: optuna.samplers.BaseSampler = optuna.samplers.RandomSampler(
            seed=seed if seed is not None else cfg.optimize.seed
        )
    elif sampler_name == "tpe":
        sampler = optuna.samplers.TPESampler(
            seed=seed if seed is not None else cfg.optimize.seed
        )
    else:
        raise ValueError("optimize.sampler must be tpe or random")

    base_dir = Path(out_dir or cfg.optimize.out_dir) / cfg.optimize.study_name
    base_dir.mkdir(parents=True, exist_ok=True)
    study = optuna.create_study(
        direction="maximize", sampler=sampler, study_name=cfg.optimize.study_name
    )

    spend_cap = cfg.optimize.max_spend_usd
    spent = 0.0
    stopped_reason = "max_iterations"
    records: list[Candidate] = []

    def budget_left() -> bool:
        return spend_cap <= 0 or spent < spend_cap

    if progress:
        progress(
            f"study {cfg.optimize.study_name}: {limit} trials, "
            f"train {len(train)} dev {len(dev)} test {len(test)}"
        )

    for number in range(limit):
        if not budget_left():
            stopped_reason = "max_spend_usd"
            break
        trial = study.ask()
        params = {
            name: trial.suggest_categorical(name, list(values))
            for name, values in space.items()
        }
        trial_dir = base_dir / "trials" / f"trial-{number:03d}"
        trial_dir.mkdir(parents=True, exist_ok=True)
        bundle_path = trial_dir / "bundle.reab"
        record: Candidate
        try:
            candidate_cfg = apply_params(cfg, params)
            built = build_bundle(
                candidate_cfg,
                out=bundle_path,
                version=_trial_version(cfg.bundle.version, number),
            )
            report = _eval_and_write(
                evaluator,
                built.artifact.path,
                train,
                split="train",
                out_dir=trial_dir / "eval-train",
            )
            record = _record(
                number=number,
                params=params,
                report=report,
                split="train",
                bundle_path=Path(built.artifact.path),
                bundle_sha256=built.artifact.sha256,
                bundle_version=str(
                    built.artifact.manifest["bundle"]["version"]
                ),
            )
            if built.ingest.warnings:
                warnings.extend(
                    f"trial {number}: {warning}" for warning in built.ingest.warnings
                )
        except FileNotFoundError:
            raise
        except Exception as exc:  # one bad candidate must not end the study
            record = _failed(
                number=number,
                params=params,
                split="train",
                error=f"{type(exc).__name__}: {exc}",
                bundle_path=bundle_path,
            )
            if progress:
                progress(f"trial {number}: failed ({record.error})")
        spent += record.cost_usd
        records.append(record)
        _write_json(
            trial_dir / "trial.json",
            {
                "trial": number,
                "params": params,
                "failed": record.failed,
                "error": record.error,
                "summary": record.to_row(),
                "aggregate": record.aggregate,
            },
        )
        if record.failed:
            study.tell(trial, state=optuna.trial.TrialState.FAIL)
        else:
            study.tell(trial, record.quality)
            if progress:
                progress(
                    f"trial {number}: quality {record.quality:.3f} "
                    f"p95 {record.latency_p95_ms:.0f} ms "
                    f"${record.cost_usd:.4f}"
                )

    if not budget_left():
        stopped_reason = "max_spend_usd"

    successful = [record for record in records if not record.failed]
    pareto = pareto_front(successful)
    ranked = sorted(
        successful,
        key=lambda record: (
            -record.quality,
            record.latency_p95_ms,
            record.number,
        ),
    )

    dev_record: Candidate | None = None
    accepted_record: Candidate | None = None
    test_record: Candidate | None = None
    verdict: dict[str, Any] | None = None
    dev_verdicts: list[dict[str, Any]] = []

    for candidate in ranked[:EVAL_CANDIDATES]:
        if not budget_left():
            stopped_reason = "max_spend_usd"
            break
        try:
            report = _eval_and_write(
                evaluator,
                Path(candidate.bundle_path),
                dev,
                split="dev",
                out_dir=base_dir / "eval" / "dev" / f"trial-{candidate.number:03d}",
            )
            evaluated = _record(
                number=candidate.number,
                params=candidate.params,
                report=report,
                split="dev",
                bundle_path=Path(candidate.bundle_path),
                bundle_sha256=candidate.bundle_sha256,
                bundle_version=candidate.bundle_version,
            )
            spent += evaluated.cost_usd
            evaluated.acceptance = acceptance(
                report.aggregate,
                quality_floor=cfg.optimize.quality_floor,
                latency_budget_p95_ms=cfg.optimize.latency_budget_p95_ms,
            )
            dev_verdicts.append(
                {
                    "trial": candidate.number,
                    "failed": False,
                    "error": "",
                    "verdict": evaluated.acceptance,
                }
            )
            if dev_record is None:
                dev_record = evaluated
            if evaluated.acceptance["accepted"]:
                accepted_record = candidate
                verdict = evaluated.acceptance
                dev_record = evaluated
                break
        except FileNotFoundError:
            raise
        except Exception as exc:
            dev_verdicts.append(
                {
                    "trial": candidate.number,
                    "failed": True,
                    "error": f"{type(exc).__name__}: {exc}",
                    "verdict": None,
                }
            )
            warnings.append(
                f"trial {candidate.number}: dev evaluation failed: "
                f"{type(exc).__name__}: {exc}"
            )

    # Keep the best dev verdict even when every candidate was rejected, so the
    # report shows why instead of claiming no validation happened.
    if verdict is None and dev_record is not None:
        verdict = dev_record.acceptance

    accepted_version_text = ""
    accepted_bundle = ""
    if accepted_record is not None:
        accepted_version_text = check_version(
            accepted_version
            if accepted_version is not None
            else bump_patch(cfg.bundle.version)
        )
        if test and budget_left():
            try:
                report = _eval_and_write(
                    evaluator,
                    Path(accepted_record.bundle_path),
                    test,
                    split="test",
                    out_dir=base_dir / "eval" / "test",
                )
                test_record = _record(
                    number=accepted_record.number,
                    params=accepted_record.params,
                    report=report,
                    split="test",
                    bundle_path=Path(accepted_record.bundle_path),
                    bundle_sha256=accepted_record.bundle_sha256,
                    bundle_version=accepted_record.bundle_version,
                )
                spent += test_record.cost_usd
            except FileNotFoundError:
                raise
            except Exception as exc:
                warnings.append(
                    f"held-out test evaluation failed: {type(exc).__name__}: {exc}"
                )
        elif test:
            stopped_reason = "max_spend_usd"
            warnings.append(
                "spend cap reached before the held-out test evaluation"
            )

        labels = {
            "optimize": {
                "study": cfg.optimize.study_name,
                "base_version": cfg.bundle.version,
                "version": accepted_version_text,
                "trial": accepted_record.number,
                "params": dict(accepted_record.params),
                "accepted": True,
                "quality_floor": cfg.optimize.quality_floor,
                "latency_budget_p95_ms": cfg.optimize.latency_budget_p95_ms,
                "dev": {
                    "quality": round(dev_record.quality, 6) if dev_record else 0.0,
                    "components": dict(dev_record.components) if dev_record else {},
                    "latency_p95_ms": (
                        round(dev_record.latency_p95_ms, 3) if dev_record else 0.0
                    ),
                    "errors": dev_record.errors if dev_record else 0,
                },
                "test": (
                    {
                        "quality": round(test_record.quality, 6),
                        "latency_p95_ms": round(test_record.latency_p95_ms, 3),
                        "errors": test_record.errors,
                    }
                    if test_record
                    else None
                ),
                "spent_usd": round(spent, 9),
                "generated_at": clock(),
            }
        }
        target = base_dir / "accepted" / "bundle.reab"
        artifact = rewrite_bundle(
            accepted_record.bundle_path,
            target,
            version=accepted_version_text,
            labels_patch=labels,
            generator="studio optimize",
        )
        accepted_bundle = str(artifact.path)
        _write_json(
            base_dir / "accepted" / "acceptance.json",
            {
                "schema": "studio-optimize-acceptance/1",
                "version": accepted_version_text,
                "bundle": str(artifact.path),
                "sha256": artifact.sha256,
                "size": artifact.size,
                "trial": accepted_record.number,
                "params": dict(accepted_record.params),
                "dev": dev_record.to_row() if dev_record else None,
                "test": test_record.to_row() if test_record else None,
                "verdict": verdict,
                "spent_usd": round(spent, 9),
                "generated_at": clock(),
            },
        )
        if progress:
            progress(
                f"accepted trial {accepted_record.number} as {accepted_version_text} "
                f"({artifact.path})"
            )

    result = OptimizeResult(
        study_name=cfg.optimize.study_name,
        base_version=cfg.bundle.version,
        space=space,
        trials=records,
        pareto=pareto,
        accepted=accepted_record,
        accepted_version=accepted_version_text,
        accepted_bundle=accepted_bundle,
        dev=dev_record,
        test=test_record,
        dev_verdicts=dev_verdicts,
        acceptance=verdict,
        spent_usd=spent,
        stopped_reason=stopped_reason,
        generated_at=clock(),
        out_dir=str(base_dir),
        warnings=warnings,
    )
    result.report_paths = write_optimization_report(result)
    return result


__all__ = ["EVAL_CANDIDATES", "optimize"]
