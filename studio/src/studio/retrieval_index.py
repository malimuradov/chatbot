"""Build the BM25 sections of a REAB bundle (see docs/bundle-spec.md §3.3).

The Go runtime reads these sections directly; token ids are never stored, only
term bytes, so the reader needs no vocabulary mapping.
"""

from __future__ import annotations

import sys
from array import array
from dataclasses import dataclass

from studio.text import tokenize

BM25_DICT_RECORD = 16
BM25_POSTING_RECORD = 8


@dataclass(slots=True)
class Bm25Index:
    terms: bytes
    dictionary: bytes
    postings: bytes
    doc_len: bytes
    dict_count: int
    postings_count: int
    doc_count: int
    avgdl: float


def _u32_array(values: list[int]) -> bytes:
    arr = array("I", values)
    if sys.byteorder != "little":  # pragma: no cover - big-endian hosts
        arr.byteswap()
    return arr.tobytes()


def build_bm25(texts: list[str]) -> Bm25Index:
    term_postings: dict[str, list[tuple[int, int]]] = {}
    doc_lengths: list[int] = []
    postings_count = 0

    for chunk_id, text in enumerate(texts):
        tokens = tokenize(text)
        doc_lengths.append(len(tokens))
        tf: dict[str, int] = {}
        for tok in tokens:
            tf[tok] = tf.get(tok, 0) + 1
        for term, count in tf.items():
            term_postings.setdefault(term, []).append((chunk_id, count))
            postings_count += 1

    terms = bytearray()
    dict_buf = bytearray()
    postings_buf = bytearray()
    running_postings = 0
    for term in sorted(term_postings, key=lambda s: s.encode("utf-8")):
        encoded = term.encode("utf-8")
        term_off = len(terms)
        terms += encoded
        entries = sorted(term_postings[term], key=lambda p: p[0])
        dict_buf += _u32_array([term_off, len(encoded), running_postings, len(entries)])
        for chunk_id, count in entries:
            postings_buf += _u32_array([chunk_id, count])
        running_postings += len(entries)

    total = sum(doc_lengths)
    avgdl = (total / len(doc_lengths)) if doc_lengths else 0.0
    return Bm25Index(
        terms=bytes(terms),
        dictionary=bytes(dict_buf),
        postings=bytes(postings_buf),
        doc_len=_u32_array(doc_lengths),
        dict_count=len(term_postings),
        postings_count=postings_count,
        doc_count=len(texts),
        avgdl=avgdl,
    )
