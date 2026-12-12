"""Write the cross-language round-trip fixture used by Go tests.

`make test` runs this before `go test`; the Go reader must reproduce every
value in `roundtrip.json` exactly (embedding parity within 2e-6).
"""

from __future__ import annotations

import argparse
import json
from array import array
from pathlib import Path
from typing import Any

from studio.bundle import BundleChunk, BundleDoc, BundleInput, write_bundle
from studio.config import StudioConfig
from studio.flows.compile import compile_flow
from studio.ingest.pipeline import runtime_config, ui_strings
from studio.providers.mock import MockEmbedder

FIXTURE_DIM = 384


def _flow() -> dict[str, Any]:
    raw = {
        "id": "fixture-flow",
        "version": 1,
        "status": "approved",
        "reviewed": True,
        "title": {"en": "Fixture flow", "ru": "Тестовый сценарий"},
        "description": {"en": "Fixture", "ru": "Тест"},
        "start": "step",
        "triggers": {
            "keywords": {"en": ["fixture", "tunnel"], "ru": ["тест", "туннель"]},
            "embedding_query": {"en": "fixture tunnel", "ru": "тестовый туннель"},
        },
        "nodes": [
            {
                "id": "step",
                "type": "question",
                "text": {"en": "Which path?", "ru": "Какой путь?"},
                "free_text": "kb",
                "options": [
                    {"id": "a", "label": {"en": "Path A", "ru": "Путь A"}, "next": "done"},
                    {"id": "b", "label": {"en": "Path B", "ru": "Путь B"}, "next": "handoff"},
                ],
            },
            {
                "id": "done",
                "type": "end",
                "text": {"en": "Done.", "ru": "Готово."},
            },
            {
                "id": "handoff",
                "type": "handoff",
                "text": {"en": "Handing off.", "ru": "Передаю."},
                "reason": "fixture",
            },
        ],
    }
    return compile_flow(raw, ("en", "ru"), "en", "fixture")


def build_fixture(out: str | Path, expect: str | Path) -> None:
    docs = [
        BundleDoc(
            id="vpn-guide",
            title="VPN guide",
            source="fixture/en/vpn.md",
            lang="en",
            content_hash="sha256:fixture-vpn",
            metadata={"product": "vpn"},
        ),
        BundleDoc(
            id="vpn-ru",
            title="Инструкция VPN",
            source="fixture/ru/vpn.md",
            lang="ru",
            content_hash="sha256:fixture-vpn-ru",
        ),
        BundleDoc(
            id="billing",
            title="Billing",
            source="fixture/en/billing.md",
            lang="en",
            content_hash="sha256:fixture-billing",
        ),
        BundleDoc(
            id="billing-ru",
            title="Оплата",
            source="fixture/ru/billing.md",
            lang="ru",
            content_hash="sha256:fixture-billing-ru",
        ),
    ]
    chunk_specs = [
        (
            "vpn-guide",
            "Windows error 789",
            "en",
            "Windows error 789 means the L2TP tunnel could not be established. "
            "Switch the tunnel type to IKEv2 or enable TCP mode on port 443.",
        ),
        (
            "vpn-guide",
            "macOS error 868",
            "en",
            "macOS error 868 means the gateway DNS name could not be resolved. "
            "Flush the DNS cache and add the VPN profile again.",
        ),
        (
            "vpn-ru",
            "Ошибка 789 в Windows",
            "ru",
            "Ошибка 789 в Windows означает, что туннель L2TP не установлен. "
            "Смените тип туннеля на IKEv2 или включите режим TCP на порту 443.",
        ),
        (
            "billing",
            "Refunds",
            "en",
            "Refunds are available within 14 days of the first purchase if you "
            "used less than 2 GB of traffic. The money returns to the original card.",
        ),
        (
            "billing-ru",
            "Возврат средств",
            "ru",
            "Вернуть деньги можно в течение 14 дней после первой покупки, если "
            "использовано менее 2 ГБ трафика. Деньги возвращаются на исходную карту.",
        ),
    ]
    embedder = MockEmbedder(FIXTURE_DIM)
    chunks: list[BundleChunk] = []
    for ordinal, (doc_id, section, lang, body) in enumerate(chunk_specs):
        text = f"{section}\n\n{body}"
        chunks.append(
            BundleChunk(
                id=f"{doc_id}::{ordinal:04d}",
                doc_id=doc_id,
                section=section,
                lang=lang,
                ordinal=ordinal,
                text=text,
                tokens=len(text.split()),
            )
        )
    vectors = embedder.embed_passages([c.text for c in chunks])
    flat = array("f")
    for row in vectors:
        flat.extend(row)

    cfg = StudioConfig()
    flow = _flow()
    runtime = runtime_config(cfg)
    inp = BundleInput(
        docs=docs,
        chunks=chunks,
        embeddings=flat,
        dim=FIXTURE_DIM,
        languages=("en", "ru"),
        default_language="en",
        version="0.0.1-fixture",
        build_id="fixture-build-1",
        created_at="2026-01-01T00:00:00Z",
        studio_version="0.1.0",
        source_digest="sha256:fixture",
        generator="studio testfixture",
        flows=[flow],
        ui=ui_strings(cfg),
        runtime=runtime,
        embedding_model="mock-hash-v1",
        embedding_provider="mock",
        labels={"fixture": True},
    )
    artifact = write_bundle(inp, out, write_sidecar=False)

    queries = [
        {
            "text": "Windows error 789 L2TP tunnel",
            "lang": "en",
            "expected_ids": ["vpn-guide::0000"],
        },
        {
            "text": "Ошибка 789 в Windows туннель L2TP",
            "lang": "ru",
            "expected_ids": ["vpn-ru::0002"],
        },
        {
            "text": "macOS error 868 DNS gateway",
            "lang": "en",
            "expected_ids": ["vpn-guide::0001"],
        },
        {
            "text": "how do I get a refund after purchase",
            "lang": "en",
            "expected_ids": ["billing::0003"],
        },
        {
            "text": "вернуть деньги после покупки",
            "lang": "ru",
            "expected_ids": ["billing-ru::0004"],
        },
    ]
    embedding_checks = [
        {
            "text": "Windows error 789 tunnel",
            "vector": MockEmbedder(FIXTURE_DIM).embed_query("Windows error 789 tunnel"),
        }
    ]
    expectation = {
        "bundle_version": "0.0.1-fixture",
        "build_id": "fixture-build-1",
        "schema_version": 1,
        "dim": FIXTURE_DIM,
        "embedding_model": "mock-hash-v1",
        "languages": ["en", "ru"],
        "docs": [
            {"id": d.id, "title": d.title, "lang": d.lang, "source": d.source} for d in docs
        ],
        "chunks": [
            {
                "id": c.id,
                "doc_id": c.doc_id,
                "doc_title": next(d.title for d in docs if d.id == c.doc_id),
                "section": c.section,
                "lang": c.lang,
                "text": c.text,
                "tokens": c.tokens,
                "embedding": vectors[i],
            }
            for i, c in enumerate(chunks)
        ],
        "queries": queries,
        "embedding_checks": embedding_checks,
        "flow": {
            "id": flow["id"],
            "start": flow["start"],
            "nodes": [n["id"] for n in flow["nodes"]],
        },
        "ui": {
            "en": {"dont_know": ui_strings(cfg)["en"]["dont_know"]},
            "ru": {"dont_know": ui_strings(cfg)["ru"]["dont_know"]},
        },
        "sha256": artifact.sha256,
        "size": artifact.size,
    }
    Path(expect).parent.mkdir(parents=True, exist_ok=True)
    Path(expect).write_text(
        json.dumps(expectation, ensure_ascii=False, indent=1) + "\n", encoding="utf-8"
    )


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description="write the cross-language bundle fixture")
    ap.add_argument("--out", default="build/fixtures/roundtrip.reab")
    ap.add_argument("--expect", default="build/fixtures/roundtrip.json")
    args = ap.parse_args(argv)
    build_fixture(args.out, args.expect)
    print(f"wrote {args.out} and {args.expect}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
