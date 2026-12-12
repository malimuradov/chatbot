"""Write REAB schema-1 bundles (normative spec: docs/bundle-spec.md)."""

from __future__ import annotations

import hashlib
import json
import math
import os
import re
import struct
import sys
from array import array
from dataclasses import dataclass, field
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

from studio.retrieval_index import Bm25Index, build_bm25

MAGIC = b"REAB"
SCHEMA_VERSION = 1
FLAGS_ALIGNED = 1
ALIGN = 8

SECRET_KEY_RE = re.compile(
    r"(?i)(api[_-]?key|secret|password|authorization|bearer|token)"
)
SECRET_ALLOWED_SUFFIX = ("_env", "env", "tokens", "max_tokens", "prompt_tokens", "completion_tokens")


class BundleError(ValueError):
    pass


@dataclass(slots=True)
class BundleDoc:
    id: str
    title: str
    source: str
    lang: str
    content_hash: str
    metadata: dict[str, str] = field(default_factory=dict)


@dataclass(slots=True)
class BundleChunk:
    id: str
    doc_id: str
    section: str
    lang: str
    ordinal: int
    text: str
    tokens: int
    labels: list[str] = field(default_factory=list)


@dataclass(slots=True)
class BundleInput:
    docs: list[BundleDoc]
    chunks: list[BundleChunk]
    embeddings: array
    dim: int
    languages: tuple[str, ...]
    default_language: str
    version: str
    build_id: str
    created_at: str
    studio_version: str
    source_digest: str
    generator: str
    flows: list[dict[str, Any]]
    ui: dict[str, dict[str, str]]
    runtime: dict[str, Any]
    embedding_model: str
    embedding_provider: str
    query_prefix: str = ""
    passage_prefix: str = ""
    labels: dict[str, Any] = field(default_factory=dict)


@dataclass(slots=True)
class BundleArtifact:
    path: Path
    size: int
    sha256: str
    manifest: dict[str, Any]


def _align(value: int) -> int:
    return (value + ALIGN - 1) // ALIGN * ALIGN


def _u32_bytes(values: list[int]) -> bytes:
    arr = array("I", values)
    if sys.byteorder != "little":  # pragma: no cover
        arr.byteswap()
    return arr.tobytes()


def _f32_bytes(values: array) -> bytes:
    if values.typecode != "f":
        raise BundleError("embeddings must be array('f')")
    if sys.byteorder != "little":  # pragma: no cover
        copy = array("f", values)
        copy.byteswap()
        return copy.tobytes()
    return values.tobytes()


def _json_bytes(obj: Any) -> bytes:
    return json.dumps(
        obj, ensure_ascii=False, sort_keys=True, separators=(",", ":"), allow_nan=False
    ).encode("utf-8")


def _norm(row: list[float]) -> float:
    return math.sqrt(sum(x * x for x in row))


def validate_input(b: BundleInput) -> None:
    if not b.docs and not b.chunks:
        raise BundleError("bundle has no documents or chunks")
    if b.dim <= 0:
        raise BundleError("embedding dim must be > 0")
    if len(b.embeddings) != len(b.chunks) * b.dim:
        raise BundleError(
            f"embeddings length {len(b.embeddings)} != chunks({len(b.chunks)}) * dim({b.dim})"
        )
    if not b.build_id or not b.version:
        raise BundleError("build_id and version are required")
    if not b.languages:
        raise BundleError("languages must not be empty")
    if b.default_language not in b.languages:
        raise BundleError("default_language must be one of languages")
    seen_chunks: set[str] = set()
    seen_docs: set[str] = set()
    for doc in b.docs:
        if not doc.id or doc.id in seen_docs:
            raise BundleError(f"duplicate or empty doc id: {doc.id!r}")
        seen_docs.add(doc.id)
    for i, chunk in enumerate(b.chunks):
        if not chunk.id or chunk.id in seen_chunks:
            raise BundleError(f"duplicate or empty chunk id: {chunk.id!r}")
        seen_chunks.add(chunk.id)
        if chunk.doc_id not in seen_docs:
            raise BundleError(f"chunk {chunk.id!r} references unknown doc {chunk.doc_id!r}")
        if not chunk.text.strip():
            raise BundleError(f"chunk {chunk.id!r} has empty text")
        if chunk.tokens < 0:
            raise BundleError(f"chunk {chunk.id!r} has negative token count")
        row = b.embeddings[i * b.dim : (i + 1) * b.dim]
        norm = _norm(row)
        if abs(norm - 1.0) > 1e-3:
            raise BundleError(f"chunk {chunk.id!r} embedding is not unit length (norm={norm:.6f})")
    for flow in b.flows:
        if not isinstance(flow, dict) or "id" not in flow or "nodes" not in flow:
            raise BundleError("compiled flow is missing id/nodes")
    for lang in b.languages:
        if lang not in b.ui:
            raise BundleError(f"ui missing language {lang!r}")
    for lang in b.languages:
        if lang not in b.runtime.get("answer", {}).get("system_prompts", {}):
            raise BundleError(f"answer.system_prompts missing language {lang!r}")
    assert_no_secrets(b.runtime, "runtime")


def assert_no_secrets(obj: Any, where: str) -> None:
    """Defensive check: the bundle must never carry credential values."""
    if isinstance(obj, dict):
        for key, value in obj.items():
            k = str(key)
            if SECRET_KEY_RE.search(k) and not k.lower().endswith(SECRET_ALLOWED_SUFFIX):
                if isinstance(value, str) and value.strip():
                    raise BundleError(
                        f"refusing to embed secret-like config key {where}.{k}; "
                        "credentials come from env vars only"
                    )
            assert_no_secrets(value, f"{where}.{k}")
    elif isinstance(obj, list):
        for i, value in enumerate(obj):
            assert_no_secrets(value, f"{where}[{i}]")


def _chunk_meta(chunk: BundleChunk, off: int, length: int) -> dict[str, Any]:
    meta: dict[str, Any] = {
        "id": chunk.id,
        "doc_id": chunk.doc_id,
        "section": chunk.section,
        "lang": chunk.lang,
        "ordinal": chunk.ordinal,
        "text": {"off": off, "len": length},
        "tokens": chunk.tokens,
    }
    if chunk.labels:
        meta["labels"] = list(chunk.labels)
    return meta


def _doc_meta(doc: BundleDoc) -> dict[str, Any]:
    meta: dict[str, Any] = {
        "id": doc.id,
        "title": doc.title,
        "source": doc.source,
        "lang": doc.lang,
        "content_hash": doc.content_hash,
    }
    if doc.metadata:
        meta["metadata"] = dict(doc.metadata)
    return meta


def build_manifest(b: BundleInput) -> tuple[dict[str, Any], list[tuple[str, str, bytes]]]:
    texts = bytearray()
    chunk_entries: list[dict[str, Any]] = []
    for chunk in b.chunks:
        encoded = chunk.text.encode("utf-8")
        chunk_entries.append(_chunk_meta(chunk, len(texts), len(encoded)))
        texts += encoded

    bm25: Bm25Index = build_bm25([c.text for c in b.chunks])

    runtime = json.loads(json.dumps(b.runtime, ensure_ascii=False))
    retrieval = runtime.setdefault("retrieval", {})
    retrieval["vector"] = {
        "section": "embeddings",
        "dtype": "f32",
        "dim": b.dim,
        "count": len(b.chunks),
        "metric": "cosine",
        "normalized": True,
        "model": b.embedding_model,
        "provider": b.embedding_provider,
        "query_prefix": b.query_prefix,
        "passage_prefix": b.passage_prefix,
    }
    retrieval["bm25"] = {
        "k1": 1.2,
        "b": 0.75,
        "avgdl": round(bm25.avgdl, 6),
        "doc_count": bm25.doc_count,
        "dict_count": bm25.dict_count,
        "postings_count": bm25.postings_count,
        "sections": {
            "terms": "bm25_terms",
            "dict": "bm25_dict",
            "postings": "bm25_postings",
            "doc_len": "bm25_doc_len",
        },
    }

    manifest: dict[str, Any] = {
        "schema_version": SCHEMA_VERSION,
        "format": "reab",
        "bundle": {
            "version": b.version,
            "build_id": b.build_id,
            "created_at": b.created_at,
            "studio_version": b.studio_version,
            "source_digest": b.source_digest,
            "generator": b.generator,
            "labels": b.labels,
        },
        "languages": list(b.languages),
        "default_language": b.default_language,
        "docs": [_doc_meta(d) for d in b.docs],
        "chunks": chunk_entries,
        "retrieval": retrieval,
        "answer": runtime.get("answer", {}),
        "models": runtime.get("models", {}),
        "cache": runtime.get("cache", {}),
        "flow_routing": runtime.get("flow_routing", {}),
        "ui": b.ui,
        "flows": b.flows,
        "sections": [],
    }

    blobs: list[tuple[str, str, bytes]] = [
        ("texts", "utf8", bytes(texts)),
        ("embeddings", "f32", _f32_bytes(b.embeddings)),
        ("bm25_terms", "utf8", bm25.terms),
        ("bm25_dict", "bm25_dict", bm25.dictionary),
        ("bm25_postings", "bm25_postings", bm25.postings),
        ("bm25_doc_len", "u32", bm25.doc_len),
    ]
    return manifest, blobs


def write_bundle(b: BundleInput, out_path: str | Path, *, write_sidecar: bool = True) -> BundleArtifact:
    validate_input(b)
    manifest, blobs = build_manifest(b)

    sections = [
        {
            "name": name,
            "encoding": encoding,
            "offset": 0,
            "length": len(blob),
            "sha256": hashlib.sha256(blob).hexdigest(),
        }
        for name, encoding, blob in blobs
    ]
    manifest["sections"] = sections

    header = _json_bytes(manifest)
    end = 0
    for _ in range(64):
        pos = _align(12 + len(header))
        for sec, (_, _, blob) in zip(sections, blobs):
            sec["offset"] = pos
            sec["length"] = len(blob)
            pos = _align(pos + len(blob))
        end = pos
        new_header = _json_bytes(manifest)
        if len(new_header) == len(header):
            header = new_header
            break
        header = new_header
    else:  # pragma: no cover
        raise BundleError("manifest layout did not converge")
    if sections and sections[0]["offset"] < 12 + len(header):
        raise BundleError("manifest overflows first section")

    buf = bytearray(end)
    struct.pack_into("<4sHH I", buf, 0, MAGIC, SCHEMA_VERSION, FLAGS_ALIGNED, len(header))
    buf[12 : 12 + len(header)] = header
    for sec, (_, _, blob) in zip(sections, blobs):
        buf[sec["offset"] : sec["offset"] + len(blob)] = blob

    out = Path(out_path)
    out.parent.mkdir(parents=True, exist_ok=True)
    tmp = out.with_name(out.name + ".tmp")
    tmp.write_bytes(buf)
    os.replace(tmp, out)

    digest = hashlib.sha256(bytes(buf)).hexdigest()
    if write_sidecar:
        sidecar = out.with_name(out.name + ".meta.json")
        sidecar.write_text(
            json.dumps(
                {
                    "path": str(out),
                    "sha256": digest,
                    "size": len(buf),
                    "schema_version": SCHEMA_VERSION,
                    "bundle_version": b.version,
                    "build_id": b.build_id,
                    "created_at": b.created_at,
                    "documents": len(b.docs),
                    "chunks": len(b.chunks),
                    "embeddings_model": b.embedding_model,
                    "dim": b.dim,
                    "sections": [
                        {"name": s["name"], "length": s["length"], "sha256": s["sha256"]}
                        for s in sections
                    ],
                },
                ensure_ascii=False,
                indent=2,
                sort_keys=True,
            )
            + "\n",
            encoding="utf-8",
        )
    return BundleArtifact(path=out, size=len(buf), sha256=digest, manifest=manifest)


def utc_now() -> str:
    return datetime.now(tz=timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def new_build_id() -> str:
    import secrets

    return datetime.now(tz=timezone.utc).strftime("%Y%m%dT%H%M%SZ") + "-" + secrets.token_hex(3)
