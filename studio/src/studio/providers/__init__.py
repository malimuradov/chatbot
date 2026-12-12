"""Provider selection for Studio side work (embeddings, qgen, judge, drafting)."""

from __future__ import annotations

import os

from studio.config import ConfigError, StudioConfig
from studio.providers.http import ChatClient, OpenAIEmbedder
from studio.providers.mock import MockEmbedder

Embedder = MockEmbedder | OpenAIEmbedder


def make_embedder(
    cfg: StudioConfig,
    env: dict[str, str] | None = None,
    *,
    base_url_override: str | None = None,
    api_key_override: str | None = None,
) -> Embedder:
    e = env if env is not None else dict(os.environ)
    if cfg.embeddings.provider == "mock":
        return MockEmbedder(cfg.embeddings.dim, cfg.embeddings.model)
    if cfg.embeddings.provider == "exec":
        raise ConfigError("embeddings.provider=exec is a bot-side plugin; Studio needs an HTTP embedder")
    base_url = base_url_override or e.get(cfg.embeddings.base_url_env, "")
    api_key = api_key_override if api_key_override is not None else e.get(cfg.embeddings.api_key_env, "")
    return OpenAIEmbedder(
        base_url=base_url,
        api_key=api_key,
        model=cfg.embeddings.model,
        dim=cfg.embeddings.dim,
        batch_size=cfg.embeddings.batch_size,
        timeout_ms=cfg.embeddings.timeout_ms,
        max_retries=cfg.embeddings.max_retries,
        query_prefix=cfg.embeddings.query_prefix,
        passage_prefix=cfg.embeddings.passage_prefix,
    )


def make_studio_client(
    cfg: StudioConfig,
    model: str | None = None,
    env: dict[str, str] | None = None,
    *,
    base_url_override: str | None = None,
    api_key_override: str | None = None,
    pricing: bool = False,
) -> ChatClient:
    e = env if env is not None else dict(os.environ)
    base_url = base_url_override or e.get(cfg.llm.base_url_env, "")
    api_key = api_key_override if api_key_override is not None else e.get(cfg.llm.api_key_env, "")
    return ChatClient(
        base_url=base_url,
        api_key=api_key,
        model=model or cfg.qgen.model,
        timeout_ms=cfg.llm.timeout_ms,
        max_retries=cfg.llm.max_retries,
        pricing_input_per_1m=cfg.models.pricing_input_per_1m_usd if pricing else 0.0,
        pricing_output_per_1m=cfg.models.pricing_output_per_1m_usd if pricing else 0.0,
    )


__all__ = ["ChatClient", "Embedder", "MockEmbedder", "OpenAIEmbedder", "make_embedder", "make_studio_client"]
