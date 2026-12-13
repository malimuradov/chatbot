"""Evaluation runner: ask the bot, apply deterministic checks, optionally judge.

The runner is deliberately transport-agnostic: it takes any `BotClient` and any
`Judge`, so tests can use fakes and the CLI uses HTTP. Rows are returned in the
same order as the questions, which keeps reports and optimizer comparisons
stable even when requests run concurrently.
"""

from __future__ import annotations

import time
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass, field
from datetime import datetime, timezone
from typing import Any, Iterable, Mapping, Sequence

from qgen.models import Chunk, QGenItem

from studio.eval.client import BotClient, BotError
from studio.eval.judge import CalibrationReport, Judge, calibrate_judge
from studio.eval.metrics import (
    aggregate_rows,
    citation_checks,
    group_summary,
    lexical_overlap,
    numbers_check,
    refusal_check,
    retrieval_metrics,
)
from studio.eval.models import BotReply, EvalReport, EvalRow


@dataclass(slots=True)
class EvalOptions:
    top_k: int = 6
    concurrency: int = 4
    stream: bool = False
    judge: bool = True
    judge_pass_threshold: int = 3
    context_replay: bool = True
    context_limit: int = 8
    user_prefix: str = "eval-run"
    rate_limit_retries: int = 2
    pricing_input_per_1m: float = 0.0
    pricing_output_per_1m: float = 0.0


def _cost(
    prompt_tokens: int,
    completion_tokens: int,
    input_per_1m: float,
    output_per_1m: float,
) -> float:
    return (
        prompt_tokens * input_per_1m / 1_000_000.0
        + completion_tokens * output_per_1m / 1_000_000.0
    )


def _ask_with_retry(
    client: BotClient,
    text: str,
    *,
    user_id: str,
    lang: str,
    stream: bool,
    retries: int,
) -> BotReply:
    reply = client.ask(text, user_id=user_id, lang=lang, stream=stream)
    attempt = 0
    while reply.rate_limited and attempt < retries:
        time.sleep(min(1.0, 0.1 * (2**attempt)))
        reply = client.ask(text, user_id=user_id, lang=lang, stream=stream)
        attempt += 1
    return reply


def _source_texts(
    reply: BotReply, chunks_by_id: Mapping[str, Chunk] | None
) -> list[str]:
    if not chunks_by_id:
        return ["" for _ in reply.sources]
    return [
        chunks_by_id[source.chunk_id].text if source.chunk_id in chunks_by_id else ""
        for source in reply.sources
    ]


def _judge_sources(
    reply: BotReply, chunks_by_id: Mapping[str, Chunk] | None
) -> list[dict[str, Any]]:
    sources: list[dict[str, Any]] = []
    for source in reply.sources:
        chunk = chunks_by_id.get(source.chunk_id) if chunks_by_id else None
        sources.append(
            {
                "index": source.index,
                "chunk_id": source.chunk_id,
                "doc_title": source.doc_title or (chunk.doc_title if chunk else ""),
                "section": source.section or (chunk.section if chunk else ""),
                "text": chunk.text if chunk else "",
            }
        )
    return sources


def _evaluate_one(
    index: int,
    item: QGenItem,
    client: BotClient,
    options: EvalOptions,
    chunks_by_id: Mapping[str, Chunk] | None,
    judge: Judge | None,
) -> tuple[EvalRow, list[str]]:
    warnings: list[str] = []
    user_id = f"{options.user_prefix}:{index}:{item.id}"
    row = EvalRow(
        item_id=item.id,
        question=item.question,
        language=item.language,
        axis=item.axis,
        split=item.split,
        answerable=item.answerable,
        expected_chunk_ids=tuple(item.expected_chunk_ids),
        expected_doc_ids=tuple(item.expected_doc_ids),
        reference_answer=item.reference_answer,
    )

    if options.context_replay and item.context:
        for message in item.context[: options.context_limit]:
            if message.get("role") != "user":
                continue
            try:
                _ask_with_retry(
                    client,
                    message.get("content", ""),
                    user_id=user_id,
                    lang=item.language,
                    stream=False,
                    retries=options.rate_limit_retries,
                )
                row.context_turns += 1
            except BotError as exc:
                row.context_errors += 1
                warnings.append(f"{item.id}: context replay failed: {exc}")
                break

    try:
        reply = _ask_with_retry(
            client,
            item.question,
            user_id=user_id,
            lang=item.language,
            stream=options.stream,
            retries=options.rate_limit_retries,
        )
    except Exception as exc:  # one bad turn must not abort a whole evaluation
        row.error = str(exc)
        return row, warnings

    reply.cost_usd = _cost(
        reply.prompt_tokens,
        reply.completion_tokens,
        options.pricing_input_per_1m,
        options.pricing_output_per_1m,
    )
    row.reply = reply

    texts = _source_texts(reply, chunks_by_id)
    citation = citation_checks(reply.citations, reply.sources, item.expected_chunk_ids)
    numbers = numbers_check(reply.text, texts, item.reference_answer)
    refusal = refusal_check(row)
    row.checks = {
        **citation,
        **numbers,
        "language_ok": (not reply.lang) or (reply.lang == item.language),
        **refusal,
        "lexical_overlap": lexical_overlap(reply.text, texts),
        "degraded": reply.degraded,
        "cached": reply.cached,
        "rate_limited": reply.rate_limited,
    }

    if item.answerable:
        ranked = [source.chunk_id for source in reply.sources]
        row.retrieval = retrieval_metrics(
            item.expected_chunk_ids, ranked, options.top_k
        )

    if judge is not None and options.judge and item.answerable and not reply.degraded:
        try:
            row.judge = judge.score(
                question=item.question,
                answer=reply.text,
                reference=item.reference_answer,
                sources=_judge_sources(reply, chunks_by_id),
                citation_valid=bool(citation.get("citation_valid", False)),
                language=item.language,
            )
        except Exception as exc:
            row.judge = {"error": str(exc)}
            warnings.append(f"{item.id}: judge failed: {exc}")

    return row, warnings


def evaluate_items(
    items: Sequence[QGenItem],
    *,
    client: BotClient,
    options: EvalOptions | None = None,
    chunks: Iterable[Chunk] | None = None,
    judge: Judge | None = None,
    calibration_labels: Sequence[Any] | None = None,
    meta: Mapping[str, Any] | None = None,
) -> EvalReport:
    options = options or EvalOptions()
    if options.concurrency < 1:
        raise ValueError("concurrency must be >= 1")
    if options.top_k < 1:
        raise ValueError("top_k must be >= 1")
    chunks_by_id = {chunk.id: chunk for chunk in (chunks or [])}
    items = list(items)

    def work(index: int) -> tuple[EvalRow, list[str]]:
        return _evaluate_one(
            index,
            items[index],
            client,
            options,
            chunks_by_id,
            judge if options.judge else None,
        )

    if options.concurrency == 1 or len(items) <= 1:
        results = [work(index) for index in range(len(items))]
    else:
        with ThreadPoolExecutor(max_workers=options.concurrency) as pool:
            results = list(pool.map(work, range(len(items))))
    rows = [row for row, _ in results]
    warnings = [warning for _, row_warnings in results for warning in row_warnings]

    aggregate = aggregate_rows(
        rows,
        top_k=options.top_k,
        judge_pass_threshold=options.judge_pass_threshold,
    )
    aggregate["by_axis"] = group_summary(rows, "axis")
    aggregate["by_language"] = group_summary(rows, "language")

    calibration: dict[str, Any] | None = None
    if calibration_labels is not None and judge is not None and options.judge:
        report: CalibrationReport = calibrate_judge(
            judge, calibration_labels, pass_threshold=options.judge_pass_threshold
        )
        calibration = report.to_dict()

    report_meta = {
        "generated_at": datetime.now(timezone.utc).isoformat(),
        "top_k": options.top_k,
        "stream": options.stream,
        "context_replay": options.context_replay,
        "judge": options.judge,
        "judge_model": getattr(judge, "model", "") if judge else "",
        "judge_prompt_version": getattr(judge, "prompt_version", "") if judge else "",
        "judge_pass_threshold": options.judge_pass_threshold,
    }
    if meta:
        report_meta.update(dict(meta))

    return EvalReport(
        rows=rows,
        aggregate=aggregate,
        calibration=calibration,
        meta=report_meta,
        warnings=warnings,
    )


__all__ = ["EvalOptions", "evaluate_items"]
