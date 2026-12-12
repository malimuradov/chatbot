from __future__ import annotations

import dataclasses
import hashlib
import json

import pytest

from studio.bundle import (
    BundleError,
    BundleReader,
    write_bundle,
)
# The on-disk contract is locked at M2. If a field is added or renamed, update
# docs/bundle-spec.md, the Go reader, and this test together.
MANIFEST_KEYS = {
    "schema_version",
    "format",
    "bundle",
    "languages",
    "default_language",
    "docs",
    "chunks",
    "retrieval",
    "answer",
    "models",
    "cache",
    "flow_routing",
    "ui",
    "flows",
    "sections",
}
SECTION_NAMES = [
    "texts",
    "embeddings",
    "bm25_terms",
    "bm25_dict",
    "bm25_postings",
    "bm25_doc_len",
]
CHUNK_KEYS = {"id", "doc_id", "section", "lang", "ordinal", "text", "tokens"}
RETRIEVAL_KEYS = {
    "top_k",
    "candidate_k",
    "min_score",
    "confidence_threshold",
    "fusion",
    "reranker",
    "cross_lingual",
    "vector",
    "bm25",
}


def test_writer_reader_round_trip(minimal_bundle_input, tmp_path):
    out = tmp_path / "bundle.reab"
    artifact = write_bundle(minimal_bundle_input, out)
    assert out.exists()
    assert artifact.size == out.stat().st_size
    assert artifact.sha256 == hashlib.sha256(out.read_bytes()).hexdigest()
    assert not out.with_name(out.name + ".tmp").exists()

    reader = BundleReader(out)
    m = reader.manifest
    assert m["schema_version"] == 1
    assert m["format"] == "reab"
    assert m["bundle"]["version"] == "0.0.1-test"
    assert m["bundle"]["build_id"] == "test-build"
    assert m["languages"] == ["en", "ru"]
    assert m["default_language"] == "en"

    assert len(reader.docs) == 2
    assert reader.doc_title("vpn-ru") == "Инструкция VPN"
    assert reader.chunk_text(0) == "Error 789\n\nSwitch the tunnel type to IKEv2."
    assert reader.chunk_text(1) == "Ошибка 789\n\nСмените тип туннеля на IKEv2."
    assert reader.chunks[1]["labels"] == ["vpn"]

    vectors = reader.embeddings()
    assert list(vectors) == [1.0, 0.0, 0.0, 0.0, 0.0, 1.0, 0.0, 0.0]

    assert reader.verify_checksums() == []


def test_manifest_schema_is_locked(minimal_bundle_input, tmp_path):
    out = tmp_path / "bundle.reab"
    write_bundle(minimal_bundle_input, out)
    m = BundleReader(out).manifest
    assert set(m) == MANIFEST_KEYS
    assert [s["name"] for s in m["sections"]] == SECTION_NAMES
    assert set(m["chunks"][0]) == CHUNK_KEYS
    assert set(m["retrieval"]) == RETRIEVAL_KEYS
    assert set(m["retrieval"]["vector"]) == {
        "section",
        "dtype",
        "dim",
        "count",
        "metric",
        "normalized",
        "model",
        "provider",
        "query_prefix",
        "passage_prefix",
    }
    assert set(m["retrieval"]["bm25"]) == {
        "k1",
        "b",
        "avgdl",
        "doc_count",
        "dict_count",
        "postings_count",
        "sections",
    }
    assert set(m["bundle"]) == {
        "version",
        "build_id",
        "created_at",
        "studio_version",
        "source_digest",
        "generator",
        "labels",
    }


def test_sections_are_aligned_and_within_file(minimal_bundle_input, tmp_path):
    out = tmp_path / "bundle.reab"
    write_bundle(minimal_bundle_input, out)
    data = out.read_bytes()
    reader = BundleReader(out)
    previous_end = 0
    for section in reader.sections.values():
        assert section.offset % 8 == 0
        assert section.offset >= previous_end
        assert section.end <= len(data)
        digest = hashlib.sha256(data[section.offset : section.end]).hexdigest()
        assert digest == section.sha256
        previous_end = section.end


def test_sidecar_records_digest(minimal_bundle_input, tmp_path):
    out = tmp_path / "bundle.reab"
    artifact = write_bundle(minimal_bundle_input, out)
    sidecar = json.loads(out.with_name(out.name + ".meta.json").read_text(encoding="utf-8"))
    assert sidecar["sha256"] == artifact.sha256
    assert sidecar["chunks"] == 2
    assert sidecar["documents"] == 2
    assert [s["name"] for s in sidecar["sections"]] == SECTION_NAMES


def test_non_unit_embeddings_rejected(minimal_bundle_input, tmp_path):
    bad = dataclasses.replace(
        minimal_bundle_input,
        embeddings=type(minimal_bundle_input.embeddings)("f", [2.0, 0.0, 0.0, 0.0] * 2),
    )
    with pytest.raises(BundleError, match="unit length"):
        write_bundle(bad, tmp_path / "bad.reab")


def test_secret_values_are_rejected(minimal_bundle_input, tmp_path):
    runtime = json.loads(json.dumps(minimal_bundle_input.runtime))
    runtime["models"]["primary"]["api_key"] = "sk-live-should-never-ship"
    bad = dataclasses.replace(minimal_bundle_input, runtime=runtime)
    with pytest.raises(BundleError, match="secret-like config key"):
        write_bundle(bad, tmp_path / "bad.reab")


def test_env_var_names_are_allowed(minimal_bundle_input, tmp_path):
    runtime = json.loads(json.dumps(minimal_bundle_input.runtime))
    runtime["models"]["primary"]["api_key_env"] = "LLM_API_KEY"
    ok = dataclasses.replace(minimal_bundle_input, runtime=runtime)
    write_bundle(ok, tmp_path / "ok.reab")
    assert (tmp_path / "ok.reab").exists()


def test_duplicate_chunk_ids_rejected(minimal_bundle_input, tmp_path):
    chunks = list(minimal_bundle_input.chunks)
    chunks[1] = dataclasses.replace(chunks[1], id=chunks[0].id)
    bad = dataclasses.replace(minimal_bundle_input, chunks=chunks)
    with pytest.raises(BundleError, match="duplicate"):
        write_bundle(bad, tmp_path / "bad.reab")


def test_bad_magic_rejected(tmp_path):
    path = tmp_path / "junk.reab"
    path.write_bytes(b"XXXX" + b"\x00" * 64)
    with pytest.raises(BundleError, match="magic"):
        BundleReader(path)


def test_truncated_file_rejected(tmp_path):
    path = tmp_path / "short.reab"
    path.write_bytes(b"REAB")
    with pytest.raises(BundleError, match="too small"):
        BundleReader(path)


def test_checksum_detects_tampering(minimal_bundle_input, tmp_path):
    out = tmp_path / "bundle.reab"
    artifact = write_bundle(minimal_bundle_input, out)
    data = bytearray(out.read_bytes())
    # Flip a byte inside the embeddings section.
    section = next(s for s in BundleReader(out).sections.values() if s.name == "embeddings")
    data[section.offset + 1] ^= 0xFF
    out.write_bytes(bytes(data))
    errors = BundleReader(out).verify_checksums()
    assert errors and "embeddings" in errors[0]
    assert artifact.sha256 != hashlib.sha256(bytes(data)).hexdigest()
