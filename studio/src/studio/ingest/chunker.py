"""Structure-aware chunking with section paths, overlap, and token budgets."""

from __future__ import annotations

import re
from dataclasses import dataclass

from studio.config import ChunkConfig
from studio.ingest.loaders import Block, LoadedDoc
from studio.text import detect_language, token_count, tokenize

SENTENCE_RE = re.compile(r"(?<=[.!?…])\s+")


@dataclass(slots=True)
class ChunkData:
    doc_id: str
    section: str
    lang: str
    ordinal: int
    text: str
    tokens: int
    labels: list[str]


def split_sentences(text: str) -> list[str]:
    parts = [p.strip() for p in SENTENCE_RE.split(text) if p.strip()]
    return parts or ([text.strip()] if text.strip() else [])


def _hard_split(text: str, max_tokens: int) -> list[str]:
    words = text.split()
    pieces: list[str] = []
    buf: list[str] = []
    count = 0
    for word in words:
        wc = max(1, token_count(word))
        if buf and count + wc > max_tokens:
            pieces.append(" ".join(buf))
            buf = [word]
            count = wc
        else:
            buf.append(word)
            count += wc
    if buf:
        pieces.append(" ".join(buf))
    return pieces


def _pack_paragraph(text: str, budget: int) -> list[str]:
    if token_count(text) <= budget:
        return [text]
    out: list[str] = []
    buf: list[str] = []
    count = 0
    for sentence in split_sentences(text):
        sc = token_count(sentence)
        if sc > budget:
            if buf:
                out.append(" ".join(buf))
                buf, count = [], 0
            out.extend(_hard_split(sentence, budget))
            continue
        if buf and count + sc > budget:
            out.append(" ".join(buf))
            buf, count = [], 0
        buf.append(sentence)
        count += sc
    if buf:
        out.append(" ".join(buf))
    return [p for p in out if p.strip()]


def chunk_document(doc: LoadedDoc, cfg: ChunkConfig) -> list[ChunkData]:
    labels = [
        x.strip()
        for x in (doc.metadata.get("labels", "") or "").split(",")
        if x.strip()
    ]
    stack: list[tuple[int, str]] = []
    chunks: list[tuple[str, str]] = []  # (section, body)
    body_parts: list[str] = []
    body_tokens = 0
    carry: list[str] = []
    section = ""

    def prefix() -> str:
        return " > ".join(text for _, text in stack)

    def overlap_cap() -> int:
        """Overlap counts toward the chunk budget, capped at half of it."""
        room = max(cfg.max_tokens - token_count(prefix()), 32)
        return max(0, min(cfg.overlap_tokens, room // 2))

    def available() -> int:
        """Body budget for the next chunk: room left after prefix and overlap."""
        room = max(cfg.max_tokens - token_count(prefix()), 32)
        return max(1, room - overlap_cap())

    def flush(keep_overlap: bool) -> None:
        nonlocal body_parts, body_tokens, carry
        if not body_parts:
            return
        body = "\n\n".join(body_parts).strip()
        if body:
            chunks.append((section, body))
        cap = overlap_cap()
        if keep_overlap and cap > 0:
            tail: list[str] = []
            used = 0
            for part in reversed(body_parts):
                for sentence in reversed(split_sentences(part)):
                    sc = token_count(sentence)
                    if used + sc > cap:
                        break
                    tail.insert(0, sentence)
                    used += sc
                if used >= cap:
                    break
            carry = tail
        else:
            carry = []
        body_parts = []
        body_tokens = 0

    def start_with_carry() -> None:
        nonlocal body_parts, body_tokens
        if carry:
            text = " ".join(carry)
            body_parts = [text]
            body_tokens = token_count(text)
            carry.clear()

    for block in doc.blocks:
        if block.level > 0:
            flush(keep_overlap=False)
            while stack and stack[-1][0] >= block.level:
                stack.pop()
            stack.append((block.level, block.text))
            section = prefix()
            continue
        if not block.text.strip():
            continue
        section = prefix()
        budget = available()
        pieces = _pack_paragraph(block.text, budget)
        for piece in pieces:
            ptokens = token_count(piece)
            if body_parts and body_tokens + ptokens > budget:
                flush(keep_overlap=True)
                start_with_carry()
            if not body_parts:
                start_with_carry()
            body_parts.append(piece)
            body_tokens += ptokens
    flush(keep_overlap=False)

    # Merge tiny trailing fragments into the previous chunk of the same section.
    merged: list[tuple[str, str]] = []
    for sec, body in chunks:
        tokens = token_count((sec + "\n\n" + body) if sec else body)
        if (
            merged
            and tokens < cfg.min_tokens
            and merged[-1][0] == sec
            and token_count((sec + "\n\n" + merged[-1][1] + "\n\n" + body) if sec else merged[-1][1] + "\n\n" + body)
            <= cfg.max_tokens
        ):
            merged[-1] = (sec, merged[-1][1] + "\n\n" + body)
            continue
        merged.append((sec, body))

    out: list[ChunkData] = []
    for ordinal, (sec, body) in enumerate(merged):
        text = f"{sec}\n\n{body}".strip() if sec else body.strip()
        if not text:
            continue
        tokens = len(tokenize(text))
        lang = doc.lang if doc.lang in ("ru", "en") else detect_language(text)
        out.append(
            ChunkData(
                doc_id=doc.doc_id,
                section=sec or doc.title,
                lang=lang,
                ordinal=ordinal,
                text=text,
                tokens=tokens,
                labels=list(labels),
            )
        )
    return out


def chunk_documents(
    docs: list[LoadedDoc], cfg: ChunkConfig
) -> tuple[list[ChunkData], list[str]]:
    warnings: list[str] = []
    chunks: list[ChunkData] = []
    for doc in docs:
        doc_chunks = chunk_document(doc, cfg)
        if not doc_chunks:
            warnings.append(f"{doc.source}: no extractable text, skipped")
            continue
        chunks.extend(doc_chunks)
    return chunks, warnings
