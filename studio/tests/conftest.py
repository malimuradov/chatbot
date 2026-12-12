"""Shared pytest fixtures. Everything here is offline and deterministic."""

from __future__ import annotations

import sys
from pathlib import Path

import pytest

REPO_ROOT = Path(__file__).resolve().parents[2]
if str(REPO_ROOT) not in sys.path:  # pragma: no cover - editable install covers it
    sys.path.insert(0, str(REPO_ROOT / "studio" / "src"))


@pytest.fixture(scope="session")
def repo_root() -> Path:
    return REPO_ROOT


@pytest.fixture()
def studio_config(repo_root: Path):
    from studio.config import load_config

    cfg = load_config(repo_root / "studio.example.yaml")
    cfg.ingest.paths = [str(repo_root / "examples" / "kb")]
    cfg.bundle.flows_dir = str(repo_root / "examples" / "flows")
    cfg.embeddings.provider = "mock"
    return cfg


@pytest.fixture()
def sample_docs():
    from studio.bundle import BundleDoc

    return [
        BundleDoc(
            id="vpn",
            title="VPN guide",
            source="kb/en/vpn.md",
            lang="en",
            content_hash="sha256:vpn",
        ),
        BundleDoc(
            id="vpn-ru",
            title="Инструкция VPN",
            source="kb/ru/vpn.md",
            lang="ru",
            content_hash="sha256:vpn-ru",
        ),
    ]


@pytest.fixture()
def minimal_bundle_input(sample_docs):
    from array import array

    from studio.bundle import BundleChunk, BundleInput
    from studio.config import StudioConfig
    from studio.ingest.pipeline import runtime_config, ui_strings

    cfg = StudioConfig()
    chunks = [
        BundleChunk(
            id="vpn::0000",
            doc_id="vpn",
            section="Error 789",
            lang="en",
            ordinal=0,
            text="Error 789\n\nSwitch the tunnel type to IKEv2.",
            tokens=9,
        ),
        BundleChunk(
            id="vpn-ru::0001",
            doc_id="vpn-ru",
            section="Ошибка 789",
            lang="ru",
            ordinal=1,
            text="Ошибка 789\n\nСмените тип туннеля на IKEv2.",
            tokens=8,
            labels=["vpn"],
        ),
    ]
    dim = 4
    embeddings = array("f", [1.0, 0.0, 0.0, 0.0, 0.0, 1.0, 0.0, 0.0])
    return BundleInput(
        docs=sample_docs,
        chunks=chunks,
        embeddings=embeddings,
        dim=dim,
        languages=("en", "ru"),
        default_language="en",
        version="0.0.1-test",
        build_id="test-build",
        created_at="2026-01-01T00:00:00Z",
        studio_version="0.1.0",
        source_digest="sha256:test",
        generator="pytest",
        flows=[],
        ui=ui_strings(cfg),
        runtime=runtime_config(cfg),
        embedding_model="mock-hash-v1",
        embedding_provider="mock",
    )
