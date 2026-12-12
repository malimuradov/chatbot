"""Read and inspect REAB schema-1 bundles (studio-side checks and tests)."""

from __future__ import annotations

import hashlib
import json
import struct
from array import array
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from studio.bundle.writer import ALIGN, MAGIC, SCHEMA_VERSION, BundleError

PREAMBLE = struct.Struct("<4sHHI")


@dataclass(slots=True)
class Section:
    name: str
    encoding: str
    offset: int
    length: int
    sha256: str

    @property
    def end(self) -> int:
        return self.offset + self.length


class BundleReader:
    def __init__(self, path: str | Path):
        self.path = Path(path)
        self.data = self.path.read_bytes()
        if len(self.data) < PREAMBLE.size:
            raise BundleError("file too small for a REAB preamble")
        magic, version, flags, header_len = PREAMBLE.unpack_from(self.data, 0)
        if magic != MAGIC:
            raise BundleError(f"bad magic {magic!r}")
        if version != SCHEMA_VERSION:
            raise BundleError(f"unsupported schema version {version} (expected {SCHEMA_VERSION})")
        if not flags & 1:
            raise BundleError("sections are not marked 8-byte aligned")
        if 12 + header_len > len(self.data):
            raise BundleError("manifest length exceeds file size")
        try:
            self.manifest: dict[str, Any] = json.loads(
                self.data[12 : 12 + header_len].decode("utf-8")
            )
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            raise BundleError(f"invalid manifest JSON: {exc}") from exc
        if self.manifest.get("schema_version") != SCHEMA_VERSION:
            raise BundleError("manifest schema_version mismatch")
        self.sections: dict[str, Section] = {}
        spans: list[tuple[int, int]] = []
        for entry in self.manifest.get("sections", []):
            sec = Section(
                name=entry["name"],
                encoding=entry["encoding"],
                offset=int(entry["offset"]),
                length=int(entry["length"]),
                sha256=entry["sha256"],
            )
            if sec.offset % ALIGN != 0:
                raise BundleError(f"section {sec.name} is not 8-byte aligned")
            if sec.offset < 12 + header_len or sec.end > len(self.data):
                raise BundleError(f"section {sec.name} out of bounds")
            if sec.name in self.sections:
                raise BundleError(f"duplicate section {sec.name}")
            self.sections[sec.name] = sec
            spans.append((sec.offset, sec.end))
        spans.sort()
        for (a_start, a_end), (b_start, _) in zip(spans, spans[1:]):
            if b_start < a_end:
                raise BundleError("sections overlap")
        self._validate_manifest()

    # -- accessors -------------------------------------------------------
    @property
    def chunks(self) -> list[dict[str, Any]]:
        return self.manifest["chunks"]

    @property
    def docs(self) -> list[dict[str, Any]]:
        return self.manifest["docs"]

    def section_bytes(self, name: str) -> memoryview:
        sec = self.sections.get(name)
        if sec is None:
            raise BundleError(f"missing section {name!r}")
        return memoryview(self.data)[sec.offset : sec.end]

    def chunk_text(self, index: int) -> str:
        chunk = self.chunks[index]
        off = int(chunk["text"]["off"])
        length = int(chunk["text"]["len"])
        return bytes(self.section_bytes("texts")[off : off + length]).decode("utf-8")

    def embeddings(self) -> array:
        vec = self.manifest["retrieval"]["vector"]
        arr = array("f")
        arr.frombytes(bytes(self.section_bytes("embeddings")))
        import sys

        if sys.byteorder != "little":  # pragma: no cover
            arr.byteswap()
        if len(arr) != vec["count"] * vec["dim"]:
            raise BundleError("embedding section length mismatch")
        return arr

    def doc_title(self, doc_id: str) -> str:
        for doc in self.docs:
            if doc["id"] == doc_id:
                return doc["title"]
        return doc_id

    # -- validation ------------------------------------------------------
    def _validate_manifest(self) -> None:
        m = self.manifest
        for key in ("bundle", "languages", "docs", "chunks", "retrieval", "answer", "ui", "sections"):
            if key not in m:
                raise BundleError(f"manifest missing {key!r}")
        chunk_count = len(m["chunks"])
        vec = m["retrieval"].get("vector")
        if not vec:
            raise BundleError("retrieval.vector missing")
        if vec.get("dtype") != "f32":
            raise BundleError(f"unsupported vector dtype {vec.get('dtype')!r}")
        expected = chunk_count * int(vec["dim"]) * 4
        if self.sections["embeddings"].length != expected:
            raise BundleError("embeddings section size mismatch")
        texts_len = self.sections["texts"].length
        for chunk in m["chunks"]:
            off = int(chunk["text"]["off"])
            length = int(chunk["text"]["len"])
            if off < 0 or length < 0 or off + length > texts_len:
                raise BundleError(f"chunk {chunk['id']} text out of bounds")
        bm = m["retrieval"].get("bm25", {})
        if self.sections["bm25_dict"].length != int(bm.get("dict_count", 0)) * 16:
            raise BundleError("bm25 dictionary size mismatch")
        if self.sections["bm25_postings"].length != int(bm.get("postings_count", 0)) * 8:
            raise BundleError("bm25 postings size mismatch")
        if self.sections["bm25_doc_len"].length != chunk_count * 4:
            raise BundleError("bm25 doc_len size mismatch")

    def verify_checksums(self) -> list[str]:
        errors: list[str] = []
        for sec in self.sections.values():
            digest = hashlib.sha256(self.data[sec.offset : sec.end]).hexdigest()
            if digest != sec.sha256:
                errors.append(f"section {sec.name}: sha256 mismatch")
        return errors

    def summary(self) -> dict[str, Any]:
        m = self.manifest
        return {
            "path": str(self.path),
            "version": m["bundle"]["version"],
            "build_id": m["bundle"]["build_id"],
            "schema_version": m["schema_version"],
            "languages": m["languages"],
            "documents": len(m["docs"]),
            "chunks": len(m["chunks"]),
            "flows": [f["id"] for f in m.get("flows", [])],
            "embedding": {
                "model": m["retrieval"]["vector"]["model"],
                "dim": m["retrieval"]["vector"]["dim"],
            },
            "bm25_terms": m["retrieval"]["bm25"]["dict_count"],
            "sections": [
                {"name": s.name, "length": s.length} for s in self.sections.values()
            ],
            "size": len(self.data),
        }
