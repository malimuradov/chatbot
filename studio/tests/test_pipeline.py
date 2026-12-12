from __future__ import annotations

import json
import struct
import pytest

from studio.bundle import BundleReader
from studio.cli import main
from studio.ingest.pipeline import build_bundle


@pytest.fixture(autouse=True)
def _no_embedding_cache(monkeypatch):
    monkeypatch.setenv("STUDIO_EMBEDDINGS_CACHE", "0")


def _unit_norms(reader: BundleReader) -> list[float]:
    dim = int(reader.manifest["retrieval"]["vector"]["dim"])
    vectors = reader.embeddings()
    return [
        sum(v * v for v in vectors[i * dim : (i + 1) * dim]) ** 0.5
        for i in range(len(reader.chunks))
    ]


def test_build_bundle_from_sample_kb(studio_config, tmp_path):
    out = tmp_path / "bundle.reab"
    result = build_bundle(studio_config, out=out)

    assert out.exists()
    assert result.artifact.size == out.stat().st_size
    assert len(result.ingest.docs) == 5
    assert len(result.ingest.chunks) >= 20
    assert result.ingest.warnings == []

    reader = BundleReader(out)
    assert reader.verify_checksums() == []
    assert reader.manifest["bundle"]["version"] == "0.1.0"
    assert [f["id"] for f in reader.manifest["flows"]] == ["password-reset", "vpn-connect"]
    assert reader.manifest["languages"] == ["en", "ru"]
    assert {"en", "ru"} == {
        chunk["lang"] for chunk in reader.chunks if chunk["lang"] in {"en", "ru"}
    }
    # Overlap counts toward the budget, so no chunk may exceed max_tokens.
    max_tokens = studio_config.ingest.chunk.max_tokens
    assert max(chunk["tokens"] for chunk in reader.chunks) <= max_tokens
    for norm in _unit_norms(reader):
        assert abs(norm - 1.0) < 1e-3


def test_bm25_dictionary_is_sorted_and_postings_bounded(studio_config, tmp_path):
    out = tmp_path / "bundle.reab"
    build_bundle(studio_config, out=out)
    reader = BundleReader(out)
    bm25 = reader.manifest["retrieval"]["bm25"]
    terms = bytes(reader.section_bytes("bm25_terms"))
    dictionary = bytes(reader.section_bytes("bm25_dict"))
    postings = bytes(reader.section_bytes("bm25_postings"))
    previous = None
    for i in range(int(bm25["dict_count"])):
        off, term_len, post_off, df = struct.unpack_from("<IIII", dictionary, i * 16)
        assert off + term_len <= len(terms)
        term = terms[off : off + term_len]
        assert previous is None or previous < term
        previous = term
        assert (post_off + df) * 8 <= len(postings)
        for j in range(df):
            chunk_id = struct.unpack_from("<I", postings, (post_off + j) * 8)[0]
            assert chunk_id < len(reader.chunks)


def test_manifest_carries_env_names_not_secrets(studio_config, tmp_path):
    out = tmp_path / "bundle.reab"
    build_bundle(studio_config, out=out)
    manifest = BundleReader(out).manifest
    primary = manifest["models"]["primary"]
    assert primary["api_key_env"] == "LLM_API_KEY"
    assert "api_key" not in primary

    def walk(value, path=""):
        if isinstance(value, dict):
            for key, inner in value.items():
                lowered = str(key).lower()
                if lowered.endswith(("api_key", "secret", "password")):
                    raise AssertionError(f"secret-like key in bundle manifest: {path}.{key}")
                walk(inner, f"{path}.{key}")
        elif isinstance(value, list):
            for i, inner in enumerate(value):
                walk(inner, f"{path}[{i}]")
        elif isinstance(value, str) and value.startswith(("sk-", "Bearer ")):
            raise AssertionError(f"secret-looking value in bundle manifest at {path}")

    walk(manifest)


def test_cli_build_writes_json_summary(tmp_path, repo_root, monkeypatch, capsys):
    monkeypatch.chdir(repo_root)
    out = tmp_path / "cli.reab"
    code = main(
        [
            "build",
            "--config",
            str(repo_root / "studio.example.yaml"),
            "--out",
            str(out),
            "--json",
        ]
    )
    assert code == 0
    summary = json.loads(capsys.readouterr().out)
    assert summary["documents"] == 5
    assert summary["chunks"] >= 20
    assert summary["flows"] == ["password-reset", "vpn-connect"]
    assert out.exists()


def test_cli_reports_missing_config(capsys, tmp_path):
    code = main(["build", "--config", str(tmp_path / "nope.yaml")])
    assert code == 2
    assert "config file not found" in capsys.readouterr().err


def test_bundle_version_override(studio_config, tmp_path):
    out = tmp_path / "bundle.reab"
    build_bundle(studio_config, out=out, version="9.9.9")
    assert BundleReader(out).manifest["bundle"]["version"] == "9.9.9"
