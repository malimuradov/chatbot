"""Deterministic synthetic knowledge base for retrieval and load benchmarks.

`make bench-data` writes a 10,000-chunk REAB bundle with the mock embedding
provider. The corpus is generated from a fixed seed, so the bundle size, the
BM25 index, and every vector are reproducible on any machine; the benchmark
numbers are the only thing that varies.

The text is deliberately unremarkable support documentation: short sections,
repeated vocabulary, and one unique ``ref-NNNNN`` marker per chunk. That keeps
BM25 postings realistic (common terms have long lists) while giving the
benchmark a checkable expected chunk for hit@1.
"""

from __future__ import annotations

import argparse
import hashlib
import random
from array import array
from pathlib import Path
from typing import Any

from studio.bundle import BundleChunk, BundleDoc, BundleInput, write_bundle
from studio.config import StudioConfig
from studio.ingest.pipeline import runtime_config, ui_strings
from studio.providers.mock import MockEmbedder
from studio.text import tokenize

DEFAULT_DOCS = 10_000
DEFAULT_DIM = 384
DEFAULT_SEED = 7
DEFAULT_LANGUAGES = ("en", "ru")

TOPICS: tuple[dict[str, Any], ...] = (
    {
        "id": "vpn",
        "en": "VPN connection",
        "ru": "Подключение VPN",
        "en_terms": ("tunnel", "gateway", "profile", "certificate", "port"),
        "ru_terms": ("туннель", "шлюз", "профиль", "сертификат", "порт"),
    },
    {
        "id": "billing",
        "en": "Billing and refunds",
        "ru": "Оплата и возвраты",
        "en_terms": ("invoice", "charge", "refund", "card", "receipt"),
        "ru_terms": ("счёт", "платёж", "возврат", "карта", "квитанция"),
    },
    {
        "id": "accounts",
        "en": "Account access",
        "ru": "Доступ к аккаунту",
        "en_terms": ("password", "login", "session", "email", "device"),
        "ru_terms": ("пароль", "вход", "сеанс", "почта", "устройство"),
    },
    {
        "id": "storage",
        "en": "File storage",
        "ru": "Файловое хранилище",
        "en_terms": ("folder", "quota", "sync", "version", "share"),
        "ru_terms": ("папка", "квота", "синхронизация", "версия", "доступ"),
    },
    {
        "id": "mobile",
        "en": "Mobile application",
        "ru": "Мобильное приложение",
        "en_terms": ("notification", "battery", "update", "permission", "network"),
        "ru_terms": ("уведомление", "батарея", "обновление", "разрешение", "сеть"),
    },
    {
        "id": "security",
        "en": "Security policies",
        "ru": "Политики безопасности",
        "en_terms": ("login", "audit", "policy", "recovery", "administrator"),
        "ru_terms": ("вход", "аудит", "политика", "восстановление", "администратор"),
    },
)

EN_SENTENCES: tuple[str, ...] = (
    "Open the {topic} page and check the {term1} status before you change anything.",
    "If the {term1} is missing, restart the application and sign in again.",
    "The support team recommends updating the client to the latest version first.",
    "A diagnostic report can be exported from the same screen when the issue repeats.",
    "Use reference code {code} when you contact the service desk about this case.",
    "Administrators can review the {term2} history for the last thirty days.",
    "Do not share the {term2} details with anyone outside your organization.",
    "This scenario is documented for both desktop and browser clients.",
)

RU_SENTENCES: tuple[str, ...] = (
    "Откройте раздел «{topic}» и проверьте состояние {term1} перед изменением настроек.",
    "Если {term1} не отображается, перезапустите приложение и войдите снова.",
    "Служба поддержки рекомендует сначала обновить клиент до последней версии.",
    "Диагностический отчёт можно выгрузить на том же экране, если проблема повторяется.",
    "Укажите код обращения {code}, когда будете писать в службу поддержки.",
    "Администраторы могут посмотреть историю {term2} за последние тридцать дней.",
    "Не передавайте данные {term2} людям за пределами вашей организации.",
    "Этот сценарий описан для настольных и браузерных клиентов.",
)


def _make_corpus(
    docs: int, seed: int, languages: tuple[str, ...]
) -> tuple[list[BundleDoc], list[BundleChunk]]:
    if docs <= 0:
        raise ValueError("docs must be > 0")
    if not languages:
        raise ValueError("languages must not be empty")
    rng = random.Random(seed)
    bundle_docs: list[BundleDoc] = []
    chunks: list[BundleChunk] = []
    for index in range(docs):
        topic = TOPICS[index % len(TOPICS)]
        lang = languages[index % len(languages)]
        suffix = f"{index:05d}"
        code = f"ref-{index:05d}"
        terms = topic[f"{lang}_terms"]
        # Rotate the sentence window per chunk so neighbouring chunks differ.
        offset = (index * 3 + rng.randrange(len(EN_SENTENCES))) % len(EN_SENTENCES)
        templates = RU_SENTENCES if lang == "ru" else EN_SENTENCES
        chosen = [templates[(offset + i) % len(templates)] for i in range(4)]
        body = " ".join(
            template.format(
                topic=topic[lang],
                term1=terms[index % len(terms)],
                term2=terms[(index + 2) % len(terms)],
                code=code,
            )
            for template in chosen
        )
        # Every chunk carries its reference marker so the benchmark can build a
        # query with a checkable expected chunk even when the sentence window
        # omits the template that mentions the code.
        body += f"\n\nReference code: {code}."
        section = f"{topic[lang]} — {suffix}"
        text = f"{section}\n\n{body}"
        doc_id = f"bench-{suffix}"
        bundle_docs.append(
            BundleDoc(
                id=doc_id,
                title=f"{topic[lang]} {suffix}",
                source=f"bench/{lang}/{topic['id']}-{suffix}.md",
                lang=lang,
                content_hash=f"sha256:bench-{suffix}",
                metadata={"topic": str(topic["id"]), "synthetic": "true"},
            )
        )
        chunks.append(
            BundleChunk(
                id=f"{doc_id}::0000",
                doc_id=doc_id,
                section=section,
                lang=lang,
                ordinal=index,
                text=text,
                tokens=len(tokenize(text)),
                labels=[str(topic["id"])],
            )
        )
    return bundle_docs, chunks


def build_bench_bundle(
    out: str | Path,
    *,
    docs: int = DEFAULT_DOCS,
    seed: int = DEFAULT_SEED,
    dim: int = DEFAULT_DIM,
    languages: tuple[str, ...] = DEFAULT_LANGUAGES,
) -> dict[str, Any]:
    """Write the synthetic bundle and return a small build summary."""
    if dim <= 0:
        raise ValueError("dim must be > 0")
    bundle_docs, chunks = _make_corpus(docs, seed, languages)

    digest = hashlib.sha256()
    for chunk in chunks:
        digest.update(chunk.text.encode("utf-8"))
        digest.update(b"\x00")

    embedder = MockEmbedder(dim)
    flat = array("f")
    batch = 500
    for start in range(0, len(chunks), batch):
        texts = [chunk.text for chunk in chunks[start : start + batch]]
        for row in embedder.embed_passages(texts):
            flat.extend(row)

    cfg = StudioConfig()
    artifact = write_bundle(
        BundleInput(
            docs=bundle_docs,
            chunks=chunks,
            embeddings=flat,
            dim=dim,
            languages=tuple(languages),
            default_language=languages[0],
            version="0.1.0-bench",
            build_id=f"bench-{docs}-{seed}",
            created_at="2026-01-01T00:00:00Z",
            studio_version="0.1.0",
            source_digest="sha256:" + digest.hexdigest(),
            generator="studio bench-data",
            flows=[],
            ui=ui_strings(cfg),
            runtime=runtime_config(cfg),
            embedding_model=embedder.model,
            embedding_provider=embedder.provider,
            labels={"bench": True, "synthetic": True, "documents": docs},
        ),
        out,
        write_sidecar=False,
    )
    return {
        "path": str(artifact.path),
        "size": artifact.size,
        "sha256": artifact.sha256,
        "documents": len(bundle_docs),
        "chunks": len(chunks),
        "dim": dim,
        "seed": seed,
        "languages": list(languages),
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="write a deterministic synthetic bundle for `make bench`"
    )
    parser.add_argument("--out", default="build/bench/kb10k.reab")
    parser.add_argument("--docs", type=int, default=DEFAULT_DOCS)
    parser.add_argument("--seed", type=int, default=DEFAULT_SEED)
    parser.add_argument("--dim", type=int, default=DEFAULT_DIM)
    args = parser.parse_args(argv)
    summary = build_bench_bundle(
        args.out, docs=args.docs, seed=args.seed, dim=args.dim
    )
    print(
        f"wrote {summary['path']}: {summary['documents']} documents, "
        f"{summary['chunks']} chunks, {summary['size']} bytes, "
        f"sha256 {summary['sha256']}"
    )
    return 0


if __name__ == "__main__":  # pragma: no cover
    raise SystemExit(main())
