"""Evaluation artifacts: per-question JSONL, JSON report, and Markdown summary.

The JSONL rows are the durable record; every report is a projection of those
rows. The optimizer (M7) reads the same rows, so a number in a Markdown report
can always be traced back to one bot reply.
"""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any, Iterable, Mapping, Sequence

from studio.eval.models import EvalReport, EvalRow


def write_rows(path: str | Path, rows: Iterable[EvalRow]) -> Path:
    target = Path(path)
    target.parent.mkdir(parents=True, exist_ok=True)
    lines = [
        json.dumps(row.to_row(), ensure_ascii=False, sort_keys=True, allow_nan=False)
        for row in rows
    ]
    target.write_text("\n".join(lines) + ("\n" if lines else ""), encoding="utf-8")
    return target


def read_rows(path: str | Path) -> list[EvalRow]:
    source = Path(path)
    rows: list[EvalRow] = []
    for number, line in enumerate(source.read_text(encoding="utf-8").splitlines(), 1):
        if not line.strip():
            continue
        try:
            row = json.loads(line)
        except json.JSONDecodeError as exc:
            raise ValueError(f"{source}:{number}: invalid JSON: {exc}") from exc
        if not isinstance(row, Mapping):
            raise ValueError(f"{source}:{number}: expected a JSON object")
        rows.append(EvalRow.from_row(row))
    return rows


def failures(report: EvalReport) -> list[dict[str, str]]:
    """Rows that failed transport or judging, in input order."""
    out: list[dict[str, str]] = []
    for row in report.rows:
        if row.error:
            out.append({"id": row.item_id, "stage": "chat", "error": row.error})
        elif row.judge and row.judge.get("error"):
            out.append(
                {"id": row.item_id, "stage": "judge", "error": str(row.judge["error"])}
            )
    return out


def report_payload(report: EvalReport) -> dict[str, Any]:
    return {
        "schema": "studio-eval/1",
        "meta": dict(report.meta),
        "aggregate": dict(report.aggregate),
        "calibration": report.calibration,
        "warnings": list(report.warnings),
        "failures": failures(report),
    }


def _fmt(value: Any, digits: int = 3) -> str:
    if isinstance(value, bool):
        return "yes" if value else "no"
    if isinstance(value, float):
        return f"{value:.{digits}f}"
    if value is None:
        return "—"
    return str(value)


def _pct(value: Any) -> str:
    try:
        return f"{float(value) * 100.0:.1f}%"
    except (TypeError, ValueError):
        return "—"


def _table(headers: Sequence[str], rows: Sequence[Sequence[Any]]) -> list[str]:
    lines = [
        "| " + " | ".join(headers) + " |",
        "| " + " | ".join("---" for _ in headers) + " |",
    ]
    for row in rows:
        lines.append("| " + " | ".join(_fmt(cell) for cell in row) + " |")
    return lines


def _group_table(groups: Mapping[str, Any], label: str) -> list[str]:
    if not groups:
        return [f"_No {label} data._"]
    rows = []
    for name in sorted(groups):
        data = groups[name]
        rows.append(
            [
                name,
                data.get("n"),
                _pct(data.get("hit@k")),
                _fmt(data.get("mrr")),
                _fmt(data.get("judge_mean")),
                _pct(data.get("citation_valid_rate")),
                _pct(data.get("refusal_ok_rate")),
                _fmt(data.get("p95_latency_ms"), 1),
            ]
        )
    return _table(
        [
            label,
            "n",
            "hit@k",
            "MRR",
            "judge mean",
            "citations",
            "refusal ok",
            "p95 ms",
        ],
        rows,
    )


def _worst_rows(rows: Sequence[EvalRow], limit: int = 5) -> list[dict[str, Any]]:
    scored = [
        row
        for row in rows
        if not row.error and row.judge and isinstance(row.judge.get("score"), int)
    ]
    scored.sort(key=lambda row: (int(row.judge["score"]), row.item_id))
    return [
        {
            "id": row.item_id,
            "score": int(row.judge["score"]),
            "axis": row.axis,
            "language": row.language,
            "question": row.question,
            "reason": str(row.judge.get("reason") or ""),
        }
        for row in scored[:limit]
    ]


def render_markdown(report: EvalReport) -> str:
    aggregate = report.aggregate
    meta = report.meta
    retrieval = aggregate.get("retrieval", {})
    answering = aggregate.get("answering", {})
    judge = aggregate.get("judge", {})
    latency = aggregate.get("latency", {})
    tokens = aggregate.get("tokens", {})
    cost = aggregate.get("cost", {})

    lines = ["# Evaluation report", ""]
    lines.append(f"- questions: {aggregate.get('evaluated', 0)} evaluated / "
                 f"{aggregate.get('total', 0)} total "
                 f"({aggregate.get('errors', 0)} errors)")
    lines.append(
        f"- answerable: {aggregate.get('answerable', 0)} · "
        f"unanswerable: {aggregate.get('unanswerable', 0)}"
    )
    for key in ("bot_url", "questions", "split", "bundle", "bundle_version", "build_id"):
        if meta.get(key):
            lines.append(f"- {key.replace('_', ' ')}: {meta[key]}")
    if meta.get("judge"):
        lines.append(
            f"- judge: {meta.get('judge_model') or '—'} "
            f"(prompt {meta.get('judge_prompt_version') or '—'}, "
            f"pass >= {meta.get('judge_pass_threshold', '—')})"
        )
    else:
        lines.append("- judge: disabled (deterministic checks only)")
    lines.append(f"- generated: {meta.get('generated_at', '—')}")
    lines.append("")

    lines += ["## Retrieval", ""]
    lines += _table(
        ["n", "k", "hit@1", "hit@k", "recall@k", "MRR"],
        [
            [
                retrieval.get("n", 0),
                retrieval.get("k", "—"),
                _pct(retrieval.get("hit@1")),
                _pct(retrieval.get("hit@k")),
                _pct(retrieval.get("recall@k")),
                _fmt(retrieval.get("mrr")),
            ]
        ],
    )
    lines += ["", "## Answering", ""]
    lines += _table(
        ["check", "value"],
        [
            ["citation valid", _pct(answering.get("citation_valid_rate"))],
            ["citation present (answerable)", _pct(answering.get("citation_present_rate"))],
            ["cited an expected source", _pct(answering.get("cited_expected_rate"))],
            ["language matched", _pct(answering.get("language_ok_rate"))],
            ["refusal correct (unanswerable)", _pct(answering.get("refusal_ok_rate"))],
            ["rows with unsupported numbers", answering.get("unsupported_number_rows", 0)],
            ["degraded replies", answering.get("degraded", 0)],
            ["cached replies", answering.get("cached", 0)],
            ["handoffs", answering.get("handoff", 0)],
            ["rate limited", answering.get("rate_limited", 0)],
        ],
    )

    lines += ["", "## Judge", ""]
    lines += _table(
        ["n", "mean score", "pass rate", "mean correctness", "mean groundedness"],
        [
            [
                judge.get("n", 0),
                _fmt(judge.get("mean_score")),
                _pct(judge.get("pass_rate")),
                _fmt(judge.get("mean_correctness")),
                _fmt(judge.get("mean_groundedness")),
            ]
        ],
    )
    distribution = judge.get("distribution") or {}
    if distribution:
        lines += [""]
        lines += _table(
            ["score", "count"], [[score, count] for score, count in distribution.items()]
        )

    calibration = report.calibration
    if calibration:
        lines += ["", "## Judge calibration", ""]
        lines += _table(
            ["n", "exact", "within 1", "MAE", "bias", "best threshold", "accuracy"],
            [
                [
                    calibration.get("evaluated", 0),
                    _pct(calibration.get("exact_agreement")),
                    _pct(calibration.get("within_one")),
                    _fmt(calibration.get("mean_absolute_error")),
                    _fmt(calibration.get("mean_bias")),
                    calibration.get("best_threshold", "—"),
                    _pct(calibration.get("best_threshold_accuracy")),
                ]
            ],
        )

    lines += ["", "## Latency and cost", ""]
    latency_rows = []
    for name in ("client_ms", "engine_ms", "llm_ms", "ttft_ms"):
        data = latency.get(name) or {}
        latency_rows.append(
            [
                name.replace("_ms", ""),
                data.get("n", 0),
                _fmt(data.get("mean"), 1),
                _fmt(data.get("p50"), 1),
                _fmt(data.get("p95"), 1),
                _fmt(data.get("max"), 1),
            ]
        )
    lines += _table(["clock", "n", "mean ms", "p50 ms", "p95 ms", "max ms"], latency_rows)
    lines += [""]
    lines += _table(
        ["prompt tokens", "completion tokens", "total tokens", "mean/row", "cost usd"],
        [
            [
                tokens.get("prompt_total", 0),
                tokens.get("completion_total", 0),
                tokens.get("total", 0),
                _fmt(tokens.get("mean_total")),
                _fmt(cost.get("total_usd"), 6),
            ]
        ],
    )

    lines += ["", "## By axis", ""]
    lines += _group_table(aggregate.get("by_axis") or {}, "axis")
    lines += ["", "## By language", ""]
    lines += _group_table(aggregate.get("by_language") or {}, "language")

    worst = _worst_rows(report.rows)
    if worst:
        lines += ["", "## Lowest-scoring answers", ""]
        lines += _table(
            ["id", "score", "axis", "language", "question", "judge reason"],
            [
                [
                    row["id"],
                    row["score"],
                    row["axis"],
                    row["language"],
                    row["question"][:120],
                    row["reason"][:160],
                ]
                for row in worst
            ],
        )

    failed = failures(report)
    if failed:
        lines += ["", "## Failures", ""]
        lines += _table(
            ["id", "stage", "error"],
            [[item["id"], item["stage"], item["error"][:240]] for item in failed],
        )

    if report.warnings:
        lines += ["", "## Warnings", ""]
        lines += [f"- {warning}" for warning in report.warnings]

    return "\n".join(lines) + "\n"


def write_report(report: EvalReport, out_dir: str | Path) -> dict[str, str]:
    """Write `rows.jsonl`, `eval.json`, and `eval.md` under `out_dir`."""
    target = Path(out_dir)
    target.mkdir(parents=True, exist_ok=True)
    rows_path = write_rows(target / "rows.jsonl", report.rows)
    json_path = target / "eval.json"
    json_path.write_text(
        json.dumps(report_payload(report), ensure_ascii=False, indent=2, sort_keys=True)
        + "\n",
        encoding="utf-8",
    )
    markdown_path = target / "eval.md"
    markdown_path.write_text(render_markdown(report), encoding="utf-8")
    return {
        "rows": str(rows_path),
        "json": str(json_path),
        "markdown": str(markdown_path),
    }


__all__ = [
    "failures",
    "read_rows",
    "render_markdown",
    "report_payload",
    "write_report",
    "write_rows",
]
