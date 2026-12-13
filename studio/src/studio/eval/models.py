"""Typed records for the M6 evaluator.

The evaluator consumes `qgen` JSONL items, asks the running bot `/chat`, and
writes one row per question. Rows are the durable artifact: the optimizer (M7)
reads them to compare candidates, and `report.json` is only a projection of the
same data plus calibration.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any, Iterable, Mapping


def _tuple(value: Any) -> tuple[str, ...]:
    if value is None:
        return ()
    if isinstance(value, str):
        return (value,)
    return tuple(str(item) for item in value)


@dataclass(frozen=True, slots=True)
class SourceRef:
    """A citation target returned by the bot; text is looked up in the bundle."""

    index: int
    chunk_id: str = ""
    doc_id: str = ""
    doc_title: str = ""
    section: str = ""

    @classmethod
    def from_payload(cls, payload: Mapping[str, Any]) -> "SourceRef":
        return cls(
            index=int(payload.get("index", 0) or 0),
            chunk_id=str(payload.get("chunk_id") or ""),
            doc_id=str(payload.get("doc_id") or ""),
            doc_title=str(payload.get("doc_title") or ""),
            section=str(payload.get("section") or ""),
        )

    def to_row(self) -> dict[str, Any]:
        return {
            "index": self.index,
            "chunk_id": self.chunk_id,
            "doc_id": self.doc_id,
            "doc_title": self.doc_title,
            "section": self.section,
        }


@dataclass(slots=True)
class BotReply:
    """One `/chat` response: model text plus usage and timing facts."""

    text: str = ""
    lang: str = ""
    sources: list[SourceRef] = field(default_factory=list)
    citations: list[int] = field(default_factory=list)
    handoff: bool = False
    ended: bool = False
    degraded: bool = False
    cached: bool = False
    rate_limited: bool = False
    streamed: bool = False
    model: str = ""
    prompt_tokens: int = 0
    completion_tokens: int = 0
    latency_ms: float = 0.0
    llm_latency_ms: float = 0.0
    ttft_ms: float = 0.0
    client_latency_ms: float = 0.0
    client_ttft_ms: float = 0.0
    cost_usd: float = 0.0

    @classmethod
    def from_payload(
        cls,
        payload: Mapping[str, Any],
        *,
        client_latency_ms: float = 0.0,
        client_ttft_ms: float = 0.0,
        streamed: bool = False,
    ) -> "BotReply":
        usage = payload.get("usage") or {}
        return cls(
            text=str(payload.get("text") or ""),
            lang=str(payload.get("lang") or ""),
            sources=[
                SourceRef.from_payload(item)
                for item in payload.get("sources") or []
                if isinstance(item, Mapping)
            ],
            citations=[int(item) for item in payload.get("citations") or []],
            handoff=bool(payload.get("handoff", False)),
            ended=bool(payload.get("ended", False)),
            degraded=bool(payload.get("degraded", False)),
            cached=bool(payload.get("cached", False)),
            rate_limited=bool(payload.get("rate_limited", False)),
            streamed=streamed or bool(payload.get("streamed", False)),
            model=str(payload.get("model") or ""),
            prompt_tokens=int(usage.get("prompt_tokens", 0) or 0),
            completion_tokens=int(usage.get("completion_tokens", 0) or 0),
            latency_ms=float(payload.get("latency_ms") or 0.0),
            llm_latency_ms=float(payload.get("llm_latency_ms") or 0.0),
            ttft_ms=float(payload.get("ttft_ms") or 0.0),
            client_latency_ms=client_latency_ms,
            client_ttft_ms=client_ttft_ms,
        )

    def to_row(self) -> dict[str, Any]:
        return {
            "text": self.text,
            "lang": self.lang,
            "sources": [source.to_row() for source in self.sources],
            "citations": list(self.citations),
            "handoff": self.handoff,
            "ended": self.ended,
            "degraded": self.degraded,
            "cached": self.cached,
            "rate_limited": self.rate_limited,
            "streamed": self.streamed,
            "model": self.model,
            "prompt_tokens": self.prompt_tokens,
            "completion_tokens": self.completion_tokens,
            "latency_ms": round(self.latency_ms, 3),
            "llm_latency_ms": round(self.llm_latency_ms, 3),
            "ttft_ms": round(self.ttft_ms, 3),
            "client_latency_ms": round(self.client_latency_ms, 3),
            "client_ttft_ms": round(self.client_ttft_ms, 3),
            "cost_usd": round(self.cost_usd, 9),
        }


@dataclass(slots=True)
class EvalRow:
    """One question, one bot reply, and the deterministic/judged checks."""

    item_id: str
    question: str
    language: str
    axis: str
    split: str
    answerable: bool
    expected_chunk_ids: tuple[str, ...]
    expected_doc_ids: tuple[str, ...]
    reference_answer: str
    reply: BotReply = field(default_factory=BotReply)
    retrieval: dict[str, Any] = field(default_factory=dict)
    checks: dict[str, Any] = field(default_factory=dict)
    judge: dict[str, Any] | None = None
    context_turns: int = 0
    context_errors: int = 0
    error: str = ""

    def to_row(self) -> dict[str, Any]:
        return {
            "id": self.item_id,
            "question": self.question,
            "language": self.language,
            "axis": self.axis,
            "split": self.split,
            "answerable": self.answerable,
            "expected_chunk_ids": list(self.expected_chunk_ids),
            "expected_doc_ids": list(self.expected_doc_ids),
            "reference_answer": self.reference_answer,
            "context_turns": self.context_turns,
            "context_errors": self.context_errors,
            "reply": self.reply.to_row(),
            "retrieval": dict(self.retrieval),
            "checks": dict(self.checks),
            "judge": dict(self.judge) if self.judge is not None else None,
            "error": self.error,
        }

    @classmethod
    def from_row(cls, row: Mapping[str, Any]) -> "EvalRow":
        reply_row = row.get("reply") or {}
        reply = BotReply(
            text=str(reply_row.get("text") or ""),
            lang=str(reply_row.get("lang") or ""),
            sources=[
                SourceRef.from_payload(item)
                for item in reply_row.get("sources") or []
                if isinstance(item, Mapping)
            ],
            citations=[int(item) for item in reply_row.get("citations") or []],
            handoff=bool(reply_row.get("handoff")),
            ended=bool(reply_row.get("ended")),
            degraded=bool(reply_row.get("degraded")),
            cached=bool(reply_row.get("cached")),
            rate_limited=bool(reply_row.get("rate_limited")),
            streamed=bool(reply_row.get("streamed")),
            model=str(reply_row.get("model") or ""),
            prompt_tokens=int(reply_row.get("prompt_tokens") or 0),
            completion_tokens=int(reply_row.get("completion_tokens") or 0),
            latency_ms=float(reply_row.get("latency_ms") or 0.0),
            llm_latency_ms=float(reply_row.get("llm_latency_ms") or 0.0),
            ttft_ms=float(reply_row.get("ttft_ms") or 0.0),
            client_latency_ms=float(reply_row.get("client_latency_ms") or 0.0),
            client_ttft_ms=float(reply_row.get("client_ttft_ms") or 0.0),
            cost_usd=float(reply_row.get("cost_usd") or 0.0),
        )
        return cls(
            item_id=str(row.get("id") or ""),
            question=str(row.get("question") or ""),
            language=str(row.get("language") or "en"),
            axis=str(row.get("axis") or "direct"),
            split=str(row.get("split") or ""),
            answerable=bool(row.get("answerable")),
            expected_chunk_ids=_tuple(row.get("expected_chunk_ids")),
            expected_doc_ids=_tuple(row.get("expected_doc_ids")),
            reference_answer=str(row.get("reference_answer") or ""),
            reply=reply,
            retrieval=dict(row.get("retrieval") or {}),
            checks=dict(row.get("checks") or {}),
            judge=dict(row["judge"]) if isinstance(row.get("judge"), Mapping) else None,
            context_turns=int(row.get("context_turns") or 0),
            context_errors=int(row.get("context_errors") or 0),
            error=str(row.get("error") or ""),
        )


@dataclass(slots=True)
class EvalReport:
    """Rows plus aggregates, judge calibration, provenance, and warnings."""

    rows: list[EvalRow]
    aggregate: dict[str, Any]
    calibration: dict[str, Any] | None
    meta: dict[str, Any]
    warnings: list[str] = field(default_factory=list)

    def summary(self) -> dict[str, Any]:
        out = dict(self.aggregate)
        out["meta"] = dict(self.meta)
        out["calibration"] = self.calibration
        out["warnings"] = list(self.warnings)
        return out


def answered(rows: Iterable[EvalRow]) -> list[EvalRow]:
    return [row for row in rows if not row.error]
