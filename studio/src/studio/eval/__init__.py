"""M6 evaluator: ask the bot, measure retrieval/answer quality, judge, calibrate.

Public surface:

- `HTTPBotClient` — `/chat` client with JSON and SSE modes.
- `EvalOptions` / `evaluate_items` — one row per question plus aggregates.
- `Judge` / `calibrate_judge` — separate Studio model, strict-JSON verdicts.
- `write_report` — JSONL rows, JSON report, Markdown summary.

The evaluator has no dependency on the bot's internals: it speaks the public
`/chat` protocol and the `qgen` JSONL ground-truth contract only.
"""

from __future__ import annotations

from studio.eval.client import BotClient, BotError, HTTPBotClient
from studio.eval.judge import (
    JUDGE_SYSTEM_PROMPT,
    CalibrationReport,
    HumanLabel,
    Judge,
    JudgeParseError,
    calibrate_judge,
    parse_verdict,
    read_human_labels,
)
from studio.eval.metrics import (
    aggregate_rows,
    answer_body,
    citation_checks,
    group_summary,
    is_refusal,
    lexical_overlap,
    numbers_check,
    percentile,
    refusal_check,
    retrieval_metrics,
    stats,
)
from studio.eval.models import BotReply, EvalReport, EvalRow, SourceRef
from studio.eval.report import (
    failures,
    read_rows,
    render_markdown,
    report_payload,
    write_report,
    write_rows,
)
from studio.eval.runner import EvalOptions, evaluate_items

__all__ = [
    "BotClient",
    "BotError",
    "BotReply",
    "CalibrationReport",
    "EvalOptions",
    "EvalReport",
    "EvalRow",
    "HTTPBotClient",
    "HumanLabel",
    "JUDGE_SYSTEM_PROMPT",
    "Judge",
    "JudgeParseError",
    "SourceRef",
    "aggregate_rows",
    "answer_body",
    "calibrate_judge",
    "citation_checks",
    "evaluate_items",
    "failures",
    "group_summary",
    "is_refusal",
    "lexical_overlap",
    "numbers_check",
    "parse_verdict",
    "percentile",
    "read_human_labels",
    "read_rows",
    "refusal_check",
    "render_markdown",
    "report_payload",
    "retrieval_metrics",
    "stats",
    "write_report",
    "write_rows",
]
