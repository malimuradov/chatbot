"""Optimizer artifacts: `trials.jsonl`, `report.json`, `report.md`, changelog.

`trials.jsonl` is the durable per-trial record; the reports are projections of
it plus the acceptance record. A changelog entry is appended only when a
candidate is accepted, because only accepted runs bump the bundle version.
"""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any, Iterable

from studio.optimize.models import Candidate, OptimizeResult

CHANGELOG_HEADER = (
    "# Bundle changelog\n"
    "\n"
    "Accepted optimizer runs append one entry per version bump. Repo-level\n"
    "publications are recorded in `CHANGELOG.md` by `studio publish`.\n"
)


def _write_json(path: Path, payload: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(
        json.dumps(payload, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
        encoding="utf-8",
    )


def _write_jsonl(path: Path, rows: Iterable[dict[str, Any]]) -> None:
    lines = [
        json.dumps(row, ensure_ascii=False, sort_keys=True, allow_nan=False)
        for row in rows
    ]
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(
        "\n".join(lines) + ("\n" if lines else ""), encoding="utf-8"
    )


def _metric(candidate: Candidate | None, *path: str) -> Any:
    if candidate is None:
        return "—"
    value: Any = candidate.aggregate
    for key in path:
        if not isinstance(value, dict):
            return "—"
        value = value.get(key)
    return value if value is not None else "—"


def _num(value: Any, digits: int = 3) -> str:
    if isinstance(value, bool):
        return "yes" if value else "no"
    if isinstance(value, (int, float)):
        return f"{float(value):.{digits}f}"
    return str(value)


def _pct(value: Any) -> str:
    if isinstance(value, (int, float)):
        return f"{float(value) * 100.0:.1f}%"
    return "—"


def _table(headers: list[str], rows: list[list[Any]]) -> list[str]:
    lines = [
        "| " + " | ".join(headers) + " |",
        "| " + " | ".join("---" for _ in headers) + " |",
    ]
    for row in rows:
        lines.append("| " + " | ".join(str(cell) for cell in row) + " |")
    return lines


def _trial_table(candidates: Iterable[Candidate]) -> list[str]:
    rows: list[list[Any]] = []
    for candidate in candidates:
        rows.append(
            [
                candidate.number,
                "failed" if candidate.failed else _num(candidate.quality),
                _pct(_metric(candidate, "retrieval", "hit@k")),
                _pct(_metric(candidate, "judge", "pass_rate")),
                _num(candidate.latency_p95_ms, 1),
                _num(candidate.cost_usd, 6),
                candidate.errors,
                candidate.error[:120] if candidate.error else "",
            ]
        )
    return _table(
        [
            "trial",
            "quality",
            "hit@k",
            "judge pass",
            "p95 ms",
            "cost usd",
            "errors",
            "note",
        ],
        rows,
    )


def _params_table(candidate: Candidate) -> list[str]:
    return _table(
        ["parameter", "value"],
        [
            [name, json.dumps(value, ensure_ascii=False)]
            for name, value in sorted(candidate.params.items())
        ],
    )


def render_report(result: OptimizeResult) -> str:
    lines = [f"# Optimizer report — {result.study_name}", ""]
    lines.append(f"- base bundle version: {result.base_version}")
    lines.append(
        f"- accepted version: {result.accepted_version or 'none (no candidate passed)'}"
    )
    lines.append(f"- stopped: {result.stopped_reason}")
    lines.append(
        f"- trials: {len(result.trials)} "
        f"({sum(1 for trial in result.trials if trial.failed)} failed), "
        f"spent ${result.spent_usd:.6f}"
    )
    lines.append(f"- generated: {result.generated_at}")
    if result.accepted_bundle:
        lines.append(f"- accepted bundle: {result.accepted_bundle}")
    lines.append("")

    lines += ["## Acceptance rule", ""]
    lines.append(
        "A candidate is accepted when the dev split reaches the quality floor, "
        "stays within the p95 latency budget, has zero failed questions, and "
        "evaluated at least one question. The held-out test split is reported "
        "but never used to accept a candidate."
    )
    lines.append("")
    if result.acceptance:
        checks = result.acceptance["checks"]
        lines += _table(
            ["check", "value", "target", "ok"],
            [
                [
                    "quality",
                    _num(checks["quality"]["value"]),
                    f">= {_num(checks['quality']['floor'])}",
                    _num(checks["quality"]["ok"]),
                ],
                [
                    "latency p95",
                    f"{_num(checks['latency_p95']['value'], 1)} ms",
                    f"<= {_num(checks['latency_p95']['budget_ms'], 1)} ms",
                    _num(checks["latency_p95"]["ok"]),
                ],
                [
                    "errors",
                    checks["errors"]["value"],
                    "0",
                    _num(checks["errors"]["ok"]),
                ],
                [
                    "evaluated",
                    checks["evaluated"]["value"],
                    "> 0",
                    _num(checks["evaluated"]["ok"]),
                ],
            ],
        )
        lines += [
            "",
            f"**Result: {'ACCEPTED' if result.acceptance['accepted'] else 'REJECTED'}**"
            f" (trial {result.accepted.number if result.accepted else '—'})",
        ]
    else:
        lines += [
            "**Result: REJECTED** — no candidate was validated on the dev split.",
        ]

    if result.dev_verdicts:
        lines += ["", "### Dev validations", ""]
        lines += _table(
            ["trial", "accepted", "quality", "p95 ms", "error"],
            [
                [
                    entry["trial"],
                    _num(bool(entry["verdict"] and entry["verdict"]["accepted"])),
                    _num(
                        entry["verdict"]["quality"]
                        if entry["verdict"]
                        else "—"
                    ),
                    _num(
                        entry["verdict"]["latency_p95_ms"]
                        if entry["verdict"]
                        else "—",
                        1,
                    ),
                    (entry.get("error") or "")[:120],
                ]
                for entry in result.dev_verdicts
            ],
        )

    if result.accepted:
        lines += ["", "## Accepted candidate", ""]
        lines += [f"Parameters for trial {result.accepted.number}:", ""]
        lines += _params_table(result.accepted)
        lines += ["", "### Metrics", ""]
        rows = [
            [
                "dev",
                _num(result.dev.quality) if result.dev else "—",
                _pct(_metric(result.dev, "retrieval", "hit@k")),
                _num(result.dev.latency_p95_ms if result.dev else "—", 1),
            ]
        ]
        if result.test:
            rows.append(
                [
                    "test (held out)",
                    _num(result.test.quality),
                    _pct(_metric(result.test, "retrieval", "hit@k")),
                    _num(result.test.latency_p95_ms, 1),
                ]
            )
        lines += _table(
            ["split", "quality", "hit@k", "p95 ms"], rows
        )

    lines += ["", "## Pareto front", ""]
    if result.pareto:
        lines += _trial_table(result.pareto)
    else:
        lines += ["_No successful trials._"]

    lines += ["", "## All trials", ""]
    if result.trials:
        lines += _trial_table(result.trials)
    else:
        lines += ["_No trials ran._"]

    failed = [trial for trial in result.trials if trial.failed]
    if failed:
        lines += ["", "## Failed trials", ""]
        lines += _table(
            ["trial", "params", "error"],
            [
                [
                    trial.number,
                    json.dumps(trial.params, ensure_ascii=False, sort_keys=True)[:200],
                    trial.error[:240],
                ]
                for trial in failed
            ],
        )

    if result.warnings:
        lines += ["", "## Warnings", ""]
        lines += [f"- {warning}" for warning in result.warnings]

    lines += ["", "## Artifacts", ""]
    for name, path in result.report_paths.items():
        lines.append(f"- {name}: {path}")
    lines.append("")
    return "\n".join(lines)


def _changelog_entry(result: OptimizeResult) -> str:
    accepted = result.accepted
    assert accepted is not None
    lines = [
        "",
        f"## {result.accepted_version} — {result.generated_at[:10]}",
        "",
        f"- study: `{result.study_name}`, trial {accepted.number}",
        f"- base version: {result.base_version}",
    ]
    if result.dev:
        lines.append(
            f"- dev quality: {result.dev.quality:.3f} "
            f"(p95 {result.dev.latency_p95_ms:.0f} ms)"
        )
    if result.test:
        lines.append(
            f"- held-out quality: {result.test.quality:.3f} "
            f"(p95 {result.test.latency_p95_ms:.0f} ms)"
        )
    lines.append(f"- params: `{json.dumps(accepted.params, sort_keys=True)}`")
    lines.append(f"- bundle: `{result.accepted_bundle}`")
    lines.append("")
    return "\n".join(lines)


def append_changelog(path: str | Path, result: OptimizeResult) -> Path:
    target = Path(path)
    existing = (
        target.read_text(encoding="utf-8")
        if target.exists()
        else CHANGELOG_HEADER
    )
    if result.accepted is None:
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(existing, encoding="utf-8")
        return target
    if not existing.endswith("\n"):
        existing += "\n"
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(existing + _changelog_entry(result), encoding="utf-8")
    return target


def report_payload(result: OptimizeResult) -> dict[str, Any]:
    return {
        "schema": "studio-optimize/1",
        "generated_at": result.generated_at,
        "study": result.study_name,
        "base_version": result.base_version,
        "accepted_version": result.accepted_version,
        "accepted_bundle": result.accepted_bundle,
        "stopped_reason": result.stopped_reason,
        "spent_usd": round(result.spent_usd, 9),
        "space": result.space,
        "acceptance": result.acceptance,
        "dev_verdicts": result.dev_verdicts,
        "accepted": result.accepted.to_row() if result.accepted else None,
        "dev": result.dev.to_row() if result.dev else None,
        "test": result.test.to_row() if result.test else None,
        "pareto": [candidate.to_row() for candidate in result.pareto],
        "trials": [candidate.to_row() for candidate in result.trials],
        "warnings": list(result.warnings),
    }


def write_optimization_report(result: OptimizeResult) -> dict[str, str]:
    out = Path(result.out_dir)
    out.mkdir(parents=True, exist_ok=True)
    paths = {
        "trials": str(out / "trials.jsonl"),
        "json": str(out / "report.json"),
        "markdown": str(out / "report.md"),
        "changelog": str(out / "changelog.md"),
    }
    if result.accepted_bundle:
        paths["bundle"] = result.accepted_bundle
    # Set paths before rendering so the Markdown "Artifacts" table is complete.
    result.report_paths = paths
    _write_jsonl(Path(paths["trials"]), (candidate.to_row() for candidate in result.trials))
    _write_json(Path(paths["json"]), report_payload(result))
    Path(paths["markdown"]).write_text(render_report(result), encoding="utf-8")
    append_changelog(paths["changelog"], result)
    return paths


__all__ = [
    "append_changelog",
    "render_report",
    "report_payload",
    "write_optimization_report",
]
