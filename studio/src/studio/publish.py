"""Publish a verified bundle: bump the version, record provenance, changelog.

Publishing is intentionally separate from building. A build may be a candidate
or a rejected optimizer result; this command only accepts bundles whose
checksums verify, refuses optimizer bundles that were not accepted, rewrites the
manifest with the next version, and leaves a machine-readable provenance record
next to the artifact.

The rewrite keeps every chunk, embedding, flow, and runtime field byte-for-byte
equivalent; only `bundle.version`, `bundle.build_id`, `bundle.created_at`,
`bundle.labels.publish`, and the regenerated BM25 layout differ.
"""

from __future__ import annotations

import hashlib
import json
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from studio.bundle import BundleReader, rewrite_bundle, utc_now
from studio.bundle.writer import BundleError
from studio.versions import bump_patch, check_version

CHANGELOG_HEADER = (
    "# Changelog\n"
    "\n"
    "Published bundles bump `bundle.version` here; each entry points at the\n"
    "artifact digest and the provenance sidecar written by `studio publish`.\n"
)


@dataclass(slots=True)
class PublishResult:
    source: str
    out: str
    previous_version: str
    version: str
    sha256: str
    size: int
    build_id: str
    provenance: str
    changelog: str
    documents: int
    chunks: int
    flows: list[str] = field(default_factory=list)
    warnings: list[str] = field(default_factory=list)

    def to_row(self) -> dict[str, Any]:
        return {
            "schema": "studio-publish/1",
            "source": self.source,
            "out": self.out,
            "previous_version": self.previous_version,
            "version": self.version,
            "sha256": self.sha256,
            "size": self.size,
            "build_id": self.build_id,
            "provenance": self.provenance,
            "changelog": self.changelog,
            "documents": self.documents,
            "chunks": self.chunks,
            "flows": list(self.flows),
            "warnings": list(self.warnings),
        }


def _append_changelog(path: Path, result: PublishResult, notes: str) -> None:
    existing = path.read_text(encoding="utf-8") if path.exists() else CHANGELOG_HEADER
    if not existing.endswith("\n"):
        existing += "\n"
    lines = [
        "",
        f"## {result.version} — {utc_now()[:10]}",
        "",
        f"- previous version: {result.previous_version}",
        f"- source: `{result.source}`",
        f"- bundle: `{result.out}` (sha256 `{result.sha256[:16]}…`)",
        f"- content: {result.documents} documents, {result.chunks} chunks, "
        f"flows {', '.join(result.flows) or '(none)'}",
    ]
    if notes:
        lines.append(f"- notes: {notes}")
    lines.append("")
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(existing + "\n".join(lines), encoding="utf-8")


def publish_bundle(
    source: str | Path,
    *,
    out: str | Path,
    version: str | None = None,
    changelog: str | Path | None = None,
    notes: str = "",
    generated_at: str | None = None,
    generator: str = "studio publish",
) -> PublishResult:
    source_path = Path(source)
    out_path = Path(out)
    if source_path.resolve() == out_path.resolve():
        raise BundleError("publish target must differ from the source bundle")
    reader = BundleReader(source_path)
    errors = reader.verify_checksums()
    if errors:
        raise BundleError(
            f"bundle {source_path} failed checksum verification: {errors[0]}"
        )

    manifest = reader.manifest
    meta = manifest["bundle"]
    previous_version = check_version(str(meta["version"]))
    labels = dict(meta.get("labels") or {})
    optimize = labels.get("optimize")
    if isinstance(optimize, dict) and optimize.get("accepted") is not True:
        raise BundleError(
            "refusing to publish an optimizer bundle that was not accepted "
            "(see the optimizer report.md)"
        )

    if version is None:
        try:
            new_version = bump_patch(previous_version)
        except ValueError as exc:
            raise BundleError(str(exc)) from exc
    else:
        new_version = check_version(version)
    if new_version == previous_version:
        raise BundleError(
            f"version {new_version} is already published; bump it or pass a new --version"
        )

    published_at = generated_at or utc_now()
    source_digest = _source_digest(source_path)
    artifact = rewrite_bundle(
        source_path,
        out_path,
        version=new_version,
        labels_patch={
            "publish": {
                "previous_version": previous_version,
                "source": str(source_path),
                "source_sha256": source_digest,
                "published_at": published_at,
                "notes": notes[:500],
            }
        },
        generator=generator,
    )
    flows = [str(flow.get("id", "")) for flow in manifest.get("flows") or []]
    result = PublishResult(
        source=str(source_path),
        out=str(out_path),
        previous_version=previous_version,
        version=new_version,
        sha256=artifact.sha256,
        size=artifact.size,
        build_id=str(artifact.manifest["bundle"]["build_id"]),
        provenance=str(out_path.with_name(out_path.name + ".publish.json")),
        changelog=str(changelog) if changelog is not None else "",
        documents=len(manifest.get("docs") or []),
        chunks=len(manifest.get("chunks") or []),
        flows=flows,
    )
    provenance = {
        "schema": "studio-publish/1",
        "generated_at": published_at,
        "source": str(source_path),
        "source_sha256": source_digest,
        "source_version": previous_version,
        "source_build_id": str(meta.get("build_id", "")),
        "out": str(out_path),
        "sha256": artifact.sha256,
        "size": artifact.size,
        "version": new_version,
        "build_id": result.build_id,
        "documents": result.documents,
        "chunks": result.chunks,
        "flows": flows,
        "languages": list(manifest.get("languages") or []),
        "labels": _plain_labels(artifact.manifest["bundle"].get("labels") or {}),
        "notes": notes,
    }
    Path(result.provenance).write_text(
        json.dumps(provenance, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
        encoding="utf-8",
    )
    if changelog is not None:
        _append_changelog(Path(changelog), result, notes)
    return result


def _source_digest(path: Path) -> str:
    return "sha256:" + hashlib.sha256(path.read_bytes()).hexdigest()


def _plain_labels(labels: dict[str, Any]) -> dict[str, Any]:
    return json.loads(json.dumps(labels, ensure_ascii=False, sort_keys=True))


__all__ = ["PublishResult", "publish_bundle"]
