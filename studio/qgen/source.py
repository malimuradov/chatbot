"""Load qgen source chunks from a REAB bundle or plain records.

The bundle is the only contract between Studio and the bot, so question
generation and scoring both read passages from it rather than from the ingest
intermediates. This keeps expected chunk ids identical to the ids the runtime
returns in citations.
"""

from __future__ import annotations

from typing import Any, Iterable, Mapping, Protocol

from qgen.models import Chunk


class BundleLike(Protocol):
    chunks: list[dict[str, Any]]
    docs: list[dict[str, Any]]

    def chunk_text(self, index: int) -> str: ...


def _labels(entry: Mapping[str, Any]) -> tuple[str, ...]:
    raw = entry.get("labels") or entry.get("metadata", {}).get("labels") or ()
    if isinstance(raw, str):
        return tuple(part.strip() for part in raw.split(",") if part.strip())
    return tuple(str(item) for item in raw)


def chunks_from_bundle(reader: BundleLike) -> list[Chunk]:
    """Materialize every bundle chunk as an immutable `qgen.Chunk`.

    Manifest `doc_id`, `section`, `lang`, and `ordinal` are preserved verbatim
    so `expected_chunk_ids` in the questions file can be checked directly
    against retrieval results from the Go runtime.
    """
    titles = {str(doc.get("id")): str(doc.get("title") or doc.get("id")) for doc in reader.docs}
    out: list[Chunk] = []
    for index, entry in enumerate(reader.chunks):
        doc_id = str(entry.get("doc_id") or "")
        out.append(
            Chunk(
                id=str(entry.get("id") or ""),
                doc_id=doc_id,
                doc_title=str(entry.get("doc_title") or titles.get(doc_id, doc_id)),
                section=str(entry.get("section") or ""),
                lang=str(entry.get("lang") or ""),
                text=reader.chunk_text(index),
                ordinal=int(entry.get("ordinal") or 0),
                labels=_labels(entry),
            )
        )
    return out


def chunks_from_records(records: Iterable[Mapping[str, Any]]) -> list[Chunk]:
    """Build chunks from test/fixture mappings (same field names as the bundle)."""
    out: list[Chunk] = []
    for record in records:
        doc_id = str(record.get("doc_id") or "")
        out.append(
            Chunk(
                id=str(record.get("id") or ""),
                doc_id=doc_id,
                doc_title=str(record.get("doc_title") or record.get("title") or doc_id),
                section=str(record.get("section") or ""),
                lang=str(record.get("lang") or record.get("language") or "en"),
                text=str(record.get("text") or ""),
                ordinal=int(record.get("ordinal") or 0),
                labels=_labels(record),
            )
        )
    return out


__all__ = ["BundleLike", "chunks_from_bundle", "chunks_from_records"]
