"""Rebuild a REAB bundle from a reader, optionally changing its version.

Version bumps cannot be applied in place: the manifest is a length-prefixed
JSON blob and a longer version string shifts every aligned section. Instead we
materialize the same content as a fresh `BundleInput` and let `write_bundle`
re-lay it out. The result is byte-different but semantically identical except
for the requested version/labels and the new build identity.

Used by `studio publish` (bump + provenance) and by the optimizer (accepted
candidate gets the accepted version recorded in `report.md`).
"""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any

from studio.bundle.reader import BundleReader
from studio.bundle.writer import (
    BundleArtifact,
    BundleChunk,
    BundleDoc,
    BundleError,
    BundleInput,
    new_build_id,
    utc_now,
    write_bundle,
)
from studio.versions import bump_patch

_DERIVED_RETRIEVAL = ("vector", "bm25")


def _plain(value: Any) -> Any:
    """Copy manifest JSON data so a rewrite never aliases the reader."""
    return json.loads(json.dumps(value, ensure_ascii=False))


def bundle_input_from_reader(
    reader: BundleReader,
    *,
    version: str | None = None,
    build_id: str | None = None,
    created_at: str | None = None,
    generator: str | None = None,
    labels: dict[str, Any] | None = None,
) -> BundleInput:
    manifest = reader.manifest
    meta = manifest["bundle"]
    retrieval = {
        key: value
        for key, value in manifest.get("retrieval", {}).items()
        if key not in _DERIVED_RETRIEVAL
    }
    runtime = {
        "retrieval": retrieval,
        "answer": manifest.get("answer", {}),
        "models": manifest.get("models", {}),
        "cache": manifest.get("cache", {}),
        "flow_routing": manifest.get("flow_routing", {}),
    }
    docs = [
        BundleDoc(
            id=str(doc["id"]),
            title=str(doc.get("title", "")),
            source=str(doc.get("source", "")),
            lang=str(doc.get("lang", "")),
            content_hash=str(doc.get("content_hash", "")),
            metadata={str(k): str(v) for k, v in (doc.get("metadata") or {}).items()},
        )
        for doc in manifest.get("docs", [])
    ]
    chunks = [
        BundleChunk(
            id=str(chunk["id"]),
            doc_id=str(chunk["doc_id"]),
            section=str(chunk.get("section", "")),
            lang=str(chunk.get("lang", "")),
            ordinal=int(chunk.get("ordinal", index)),
            text=reader.chunk_text(index),
            tokens=int(chunk.get("tokens", 0) or 0),
            labels=[str(label) for label in chunk.get("labels") or []],
        )
        for index, chunk in enumerate(manifest.get("chunks", []))
    ]
    vector = manifest["retrieval"]["vector"]
    merged_labels = dict(meta.get("labels") or {})
    if labels:
        merged_labels.update(labels)
    return BundleInput(
        docs=docs,
        chunks=chunks,
        embeddings=reader.embeddings(),
        dim=int(vector["dim"]),
        languages=tuple(str(lang) for lang in manifest["languages"]),
        default_language=str(manifest["default_language"]),
        version=version or str(meta["version"]),
        build_id=build_id or new_build_id(),
        created_at=created_at or utc_now(),
        studio_version=str(meta.get("studio_version", "")),
        source_digest=str(meta.get("source_digest", "")),
        generator=generator or str(meta.get("generator", "studio rewrite")),
        flows=_plain(manifest.get("flows") or []),
        ui=_plain(manifest.get("ui") or {}),
        runtime=_plain(runtime),
        embedding_model=str(vector.get("model", "")),
        embedding_provider=str(vector.get("provider", "")),
        query_prefix=str(vector.get("query_prefix", "")),
        passage_prefix=str(vector.get("passage_prefix", "")),
        labels=merged_labels,
    )


def rewrite_bundle(
    source: str | Path,
    target: str | Path,
    *,
    version: str | None = None,
    labels_patch: dict[str, Any] | None = None,
    generator: str | None = None,
    build_id: str | None = None,
    created_at: str | None = None,
    write_sidecar: bool = True,
) -> BundleArtifact:
    """Rewrite `source` as a new bundle at `target`.

    When `version` is omitted the current version is bumped. Checksums are
    verified before any bytes are written, so a corrupted source can never be
    republished as a fresh artifact.
    """
    reader = BundleReader(source)
    errors = reader.verify_checksums()
    if errors:
        raise BundleError(
            f"bundle {source} failed checksum verification: {errors[0]}"
        )
    current_version = str(reader.manifest["bundle"]["version"])
    if version is None:
        try:
            version = bump_patch(current_version)
        except ValueError as exc:
            raise BundleError(str(exc)) from exc
    inp = bundle_input_from_reader(
        reader,
        version=version,
        build_id=build_id,
        created_at=created_at,
        generator=generator,
        labels=labels_patch,
    )
    return write_bundle(inp, target, write_sidecar=write_sidecar)


__all__ = ["bundle_input_from_reader", "rewrite_bundle"]
