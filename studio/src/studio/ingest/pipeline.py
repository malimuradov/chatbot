"""Ingest -> chunk -> embed -> bundle pipeline."""

from __future__ import annotations

import hashlib
import math
import os
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from studio.bundle import (
    BundleArtifact,
    BundleChunk,
    BundleDoc,
    BundleInput,
    new_build_id,
    utc_now,
    write_bundle,
)
from studio.config import StudioConfig
from studio.flows.compile import CompiledFlows, load_flows
from studio.ingest.chunker import ChunkData, chunk_documents
from studio.ingest.loaders import LoadedDoc, load_documents
from studio.providers import make_embedder
from studio.providers.cache import wrap_cache

STUDIO_VERSION = "0.1.0"

REFUSAL_MARKERS = {
    "en": ["I don't know", "I do not know", "couldn't find", "could not find"],
    "ru": ["Я не знаю", "Не знаю", "не нашёл", "не нашел", "не удалось найти"],
}


@dataclass(slots=True)
class IngestResult:
    docs: list[LoadedDoc]
    chunks: list[ChunkData]
    source_digest: str
    warnings: list[str] = field(default_factory=list)

    @property
    def stats(self) -> dict[str, Any]:
        by_lang: dict[str, int] = {}
        for chunk in self.chunks:
            by_lang[chunk.lang] = by_lang.get(chunk.lang, 0) + 1
        return {
            "documents": len(self.docs),
            "chunks": len(self.chunks),
            "chunks_by_lang": by_lang,
            "avg_tokens": (
                round(sum(c.tokens for c in self.chunks) / len(self.chunks), 2) if self.chunks else 0
            ),
            "source_digest": self.source_digest,
        }


@dataclass(slots=True)
class BuildResult:
    artifact: BundleArtifact
    ingest: IngestResult
    flows: CompiledFlows
    config: StudioConfig


def _source_digest(docs: list[LoadedDoc]) -> str:
    payload = "\n".join(f"{d.source}:{d.content_hash}" for d in sorted(docs, key=lambda d: d.source))
    return "sha256:" + hashlib.sha256(payload.encode("utf-8")).hexdigest()


def ingest(cfg: StudioConfig, paths: list[str] | None = None) -> IngestResult:
    docs, warnings = load_documents(
        paths or cfg.ingest.paths, cfg.ingest.include, cfg.ingest.exclude
    )
    chunks, chunk_warnings = chunk_documents(docs, cfg.ingest.chunk)
    warnings.extend(chunk_warnings)
    return IngestResult(
        docs=docs,
        chunks=chunks,
        source_digest=_source_digest(docs),
        warnings=warnings,
    )


def _normalized(vec: list[float], dim: int) -> list[float]:
    norm = math.sqrt(sum(v * v for v in vec))
    if norm == 0:
        return [0.0] * dim
    inv = 1.0 / norm
    return [v * inv for v in vec]


def runtime_config(cfg: StudioConfig) -> dict[str, Any]:
    prompts = {}
    for lang in cfg.languages:
        prompts[lang] = cfg.answer.system_prompts.get(lang, "")
    models: dict[str, Any] = {
        "primary": {
            "model": cfg.models.primary.model,
            "base_url_env": cfg.models.primary.base_url_env,
            "api_key_env": cfg.models.primary.api_key_env,
            "timeout_ms": cfg.models.primary.timeout_ms,
            "max_retries": cfg.models.primary.max_retries,
        },
        "fallback": {
            "model": cfg.models.fallback.model,
            "base_url_env": cfg.models.fallback.base_url_env,
            "api_key_env": cfg.models.fallback.api_key_env,
            "timeout_ms": cfg.models.fallback.timeout_ms,
            "max_retries": cfg.models.fallback.max_retries,
        },
        "pricing": {
            "input_per_1m_usd": cfg.models.pricing_input_per_1m_usd,
            "output_per_1m_usd": cfg.models.pricing_output_per_1m_usd,
        },
    }
    if cfg.models.translation is not None:
        models["translation"] = {"model": cfg.models.translation.model}
    return {
        "retrieval": {
            "top_k": cfg.retrieval.top_k,
            "candidate_k": cfg.retrieval.candidate_k,
            "min_score": cfg.retrieval.min_score,
            "confidence_threshold": cfg.retrieval.confidence_threshold,
            "fusion": {
                "strategy": cfg.retrieval.fusion.strategy,
                "rrf_k": cfg.retrieval.fusion.rrf_k,
                "weights": list(cfg.retrieval.fusion.weights),
            },
            "reranker": {
                "enabled": cfg.retrieval.reranker.enabled,
                "weight": cfg.retrieval.reranker.weight,
            },
            "cross_lingual": {
                "translate_query_for_bm25": cfg.retrieval.cross_lingual.translate_query_for_bm25
            },
        },
        "answer": {
            "temperature": cfg.answer.temperature,
            "max_tokens": cfg.answer.max_tokens,
            "max_context_chunks": cfg.answer.max_context_chunks,
            "context_char_budget": cfg.answer.context_char_budget,
            "history_turns": cfg.answer.history_turns,
            "citation_style": cfg.answer.citation_style,
            "prompt_version": cfg.answer.prompt_version,
            "system_prompts": prompts,
            "refusal_markers": {
                lang: REFUSAL_MARKERS.get(lang, REFUSAL_MARKERS["en"]) for lang in cfg.languages
            },
        },
        "models": models,
        "cache": {
            "exact": {
                "enabled": cfg.cache.exact_enabled,
                "ttl_s": cfg.cache.exact_ttl_s,
                "max_entries": cfg.cache.exact_max_entries,
            },
            "semantic": {
                "enabled": cfg.cache.semantic_enabled,
                "threshold": cfg.cache.semantic_threshold,
                "ttl_s": cfg.cache.semantic_ttl_s,
                "max_entries": cfg.cache.semantic_max_entries,
            },
        },
        "flow_routing": {
            "enabled": cfg.flow_routing.enabled,
            "strategy": cfg.flow_routing.strategy,
            "threshold": cfg.flow_routing.threshold,
            "llm_fallback": cfg.flow_routing.llm_fallback,
        },
    }


def ui_strings(cfg: StudioConfig) -> dict[str, dict[str, str]]:
    from studio.config import DEFAULT_UI

    out: dict[str, dict[str, str]] = {}
    for lang in cfg.languages:
        merged = dict(DEFAULT_UI[lang])
        merged.update(cfg.bundle.ui.get(lang, {}))
        out[lang] = merged
    return out


def bundle_input(
    cfg: StudioConfig,
    result: IngestResult,
    flows: CompiledFlows,
    embeddings: list[list[float]],
    *,
    version: str | None = None,
    labels: dict[str, Any] | None = None,
) -> BundleInput:
    docs = [
        BundleDoc(
            id=d.doc_id,
            title=d.title,
            source=d.source,
            lang=d.lang,
            content_hash="sha256:" + d.content_hash,
            metadata=d.metadata,
        )
        for d in result.docs
    ]
    chunks = [
        BundleChunk(
            id=f"{c.doc_id}::{c.ordinal:04d}",
            doc_id=c.doc_id,
            section=c.section,
            lang=c.lang,
            ordinal=c.ordinal,
            text=c.text,
            tokens=c.tokens,
            labels=c.labels,
        )
        for c in result.chunks
    ]
    flat = []
    for row in embeddings:
        flat.extend(row)
    from array import array

    return BundleInput(
        docs=docs,
        chunks=chunks,
        embeddings=array("f", flat),
        dim=cfg.embeddings.dim,
        languages=cfg.languages,
        default_language=cfg.default_language,
        version=version or cfg.bundle.version,
        build_id=new_build_id(),
        created_at=utc_now(),
        studio_version=STUDIO_VERSION,
        source_digest=result.source_digest,
        generator="studio ingest",
        flows=flows.flows,
        ui=ui_strings(cfg),
        runtime=runtime_config(cfg),
        embedding_model=cfg.embeddings.model,
        embedding_provider=cfg.embeddings.provider,
        query_prefix=cfg.embeddings.query_prefix,
        passage_prefix=cfg.embeddings.passage_prefix,
        labels=labels or {},
    )


def build_bundle(
    cfg: StudioConfig,
    *,
    out: str | Path | None = None,
    version: str | None = None,
    labels: dict[str, Any] | None = None,
    env: dict[str, str] | None = None,
    embedding_base_url: str | None = None,
    embedder: Any | None = None,
    ingest_result: IngestResult | None = None,
) -> BuildResult:
    result = ingest_result or ingest(cfg)
    if not result.chunks:
        raise ValueError("ingest produced no chunks; check ingest.paths and document formats")
    flows = load_flows(
        cfg.bundle.flows_dir, cfg.languages, cfg.default_language, cfg.bundle.require_reviewed_flows
    )
    if embedder is None:
        embedder = wrap_cache(
            make_embedder(cfg, env, base_url_override=embedding_base_url)
        )
    texts = [c.text for c in result.chunks]
    raw_vectors = embedder.embed_passages(texts)
    vectors = [_normalized(vec, cfg.embeddings.dim) for vec in raw_vectors]
    for chunk, vec in zip(result.chunks, vectors):
        if len(vec) != cfg.embeddings.dim:
            raise ValueError(
                f"embedder returned dim {len(vec)} for chunk {chunk.doc_id}; expected {cfg.embeddings.dim}"
            )
    inp = bundle_input(cfg, result, flows, vectors, version=version, labels=labels)
    target = Path(out or cfg.bundle.out)
    artifact = write_bundle(inp, target)
    result.warnings.extend(flows.warnings)
    return BuildResult(artifact=artifact, ingest=result, flows=flows, config=cfg)
