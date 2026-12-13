"""Translate optimizer parameters into a candidate `StudioConfig`.

The search space is categorical by design: `studio.example.yaml` lists discrete
values for every knob, Optuna suggests one value per trial, and this module is
the *only* place that knows which config field a parameter name maps to. The
bundled search space is therefore auditable: every trial records the exact
parameter dict that produced its bundle.
"""

from __future__ import annotations

import copy
from typing import Any

from studio.config import StudioConfig

# Parameter name -> JSON-ish kind, used for coercion and error messages.
PARAM_KINDS: dict[str, str] = {
    "chunk_max_tokens": "int",
    "chunk_overlap_tokens": "int",
    "chunk_min_tokens": "int",
    "top_k": "int",
    "candidate_k": "int",
    "min_score": "float",
    "confidence_threshold": "float",
    "fusion_weight_bm25": "float",
    "reranker_enabled": "bool",
    "reranker_weight": "float",
    "cache_semantic_threshold": "float",
    "temperature": "float",
    "max_tokens": "int",
    "max_context_chunks": "int",
    "primary_model": "str",
    "prompt_variant": "int",
}

# Used when `optimize.search_space` is empty. Deliberately small: an optimizer
# run without an explicit space should stay cheap and explainable.
DEFAULT_SPACE: dict[str, list[Any]] = {
    "chunk_max_tokens": [180, 220, 280],
    "chunk_overlap_tokens": [20, 40],
    "top_k": [4, 6, 8],
    "fusion_weight_bm25": [0.4, 0.55, 0.7],
    "temperature": [0.0, 0.2],
}

# Prompt variants append one sentence to every localized system prompt. Index 0
# is the untouched prompt, so a search space can include "no change".
PROMPT_VARIANTS: dict[str, tuple[str, ...]] = {
    "en": (
        "",
        "Keep the answer to at most four sentences and cite only the passages you used.",
        "When the passages state a concrete value, start with that value.",
    ),
    "ru": (
        "",
        "Отвечай не длиннее четырёх предложений и ссылайся только на использованные фрагменты.",
        "Если во фрагментах есть конкретное значение, начинай ответ с него.",
    ),
}


def _as_bool(value: Any, name: str) -> bool:
    if isinstance(value, bool):
        return value
    if isinstance(value, int) and value in (0, 1):
        return bool(value)
    if isinstance(value, str):
        lowered = value.strip().lower()
        if lowered in ("true", "yes", "on", "1"):
            return True
        if lowered in ("false", "no", "off", "0"):
            return False
    raise ValueError(f"optimize parameter {name!r} must be a boolean, got {value!r}")


def _coerce(name: str, value: Any) -> Any:
    kind = PARAM_KINDS[name]
    if kind == "bool":
        return _as_bool(value, name)
    if kind == "int":
        if isinstance(value, bool):
            raise ValueError(f"optimize parameter {name!r} must be an integer")
        try:
            return int(value)
        except (TypeError, ValueError) as exc:
            raise ValueError(
                f"optimize parameter {name!r} must be an integer, got {value!r}"
            ) from exc
    if kind == "float":
        if isinstance(value, bool):
            raise ValueError(f"optimize parameter {name!r} must be a number")
        try:
            return float(value)
        except (TypeError, ValueError) as exc:
            raise ValueError(
                f"optimize parameter {name!r} must be a number, got {value!r}"
            ) from exc
    text = str(value).strip()
    if not text:
        raise ValueError(f"optimize parameter {name!r} must not be empty")
    return text


def _check_unit(name: str, value: float) -> None:
    if not 0.0 <= value <= 1.0:
        raise ValueError(f"optimize parameter {name!r} must be within [0, 1]")


def search_space(cfg: StudioConfig) -> dict[str, list[Any]]:
    """Return the configured space, adding prompt variants when requested."""
    space: dict[str, list[Any]] = {}
    for name, values in cfg.optimize.search_space.items():
        if name not in PARAM_KINDS:
            raise ValueError(
                f"unknown optimize.search_space parameter {name!r}; "
                f"known: {', '.join(sorted(PARAM_KINDS))}"
            )
        cleaned = list(values)
        if not cleaned:
            raise ValueError(f"optimize.search_space.{name} must not be empty")
        space[name] = cleaned
    if not space:
        space = {name: list(values) for name, values in DEFAULT_SPACE.items()}
    if cfg.optimize.prompt_variants > 1 and "prompt_variant" not in space:
        available = min(len(PROMPT_VARIANTS["en"]), len(PROMPT_VARIANTS["ru"]))
        if cfg.optimize.prompt_variants > available:
            raise ValueError(
                f"optimize.prompt_variants={cfg.optimize.prompt_variants} exceeds "
                f"the {available} bundled prompt variants"
            )
        space["prompt_variant"] = list(range(cfg.optimize.prompt_variants))
    return space


def apply_params(cfg: StudioConfig, params: dict[str, Any]) -> StudioConfig:
    """Deep-copy `cfg` and apply one candidate parameter dict.

    Raises `ValueError` for unknown names, bad types, out-of-range values, or a
    candidate that no longer validates (for example a primary model that equals
    the qgen/judge model).
    """
    unknown = sorted(set(params) - set(PARAM_KINDS))
    if unknown:
        raise ValueError(
            f"unknown optimize parameters: {', '.join(unknown)}; "
            f"known: {', '.join(sorted(PARAM_KINDS))}"
        )
    candidate = copy.deepcopy(cfg)
    values = {name: _coerce(name, value) for name, value in params.items()}

    chunk = candidate.ingest.chunk
    if "chunk_max_tokens" in values:
        chunk.max_tokens = values["chunk_max_tokens"]
    if "chunk_overlap_tokens" in values:
        chunk.overlap_tokens = values["chunk_overlap_tokens"]
    if "chunk_min_tokens" in values:
        chunk.min_tokens = values["chunk_min_tokens"]
    if chunk.max_tokens < 1:
        raise ValueError("chunk_max_tokens must be >= 1")
    if chunk.overlap_tokens < 0 or chunk.overlap_tokens >= chunk.max_tokens:
        raise ValueError("chunk_overlap_tokens must be >= 0 and < chunk_max_tokens")
    if chunk.min_tokens < 0 or chunk.min_tokens > chunk.max_tokens:
        raise ValueError("chunk_min_tokens must be within [0, chunk_max_tokens]")

    retrieval = candidate.retrieval
    if "top_k" in values:
        retrieval.top_k = values["top_k"]
    if "candidate_k" in values:
        retrieval.candidate_k = values["candidate_k"]
    if "min_score" in values:
        retrieval.min_score = values["min_score"]
        _check_unit("min_score", retrieval.min_score)
    if "confidence_threshold" in values:
        retrieval.confidence_threshold = values["confidence_threshold"]
        _check_unit("confidence_threshold", retrieval.confidence_threshold)
    if "fusion_weight_bm25" in values:
        weight = values["fusion_weight_bm25"]
        _check_unit("fusion_weight_bm25", weight)
        retrieval.fusion.strategy = "weighted"
        retrieval.fusion.weights = (weight, round(1.0 - weight, 6))
    if "reranker_enabled" in values:
        retrieval.reranker.enabled = values["reranker_enabled"]
    if "reranker_weight" in values:
        retrieval.reranker.weight = values["reranker_weight"]
        _check_unit("reranker_weight", retrieval.reranker.weight)
    if retrieval.top_k < 1:
        raise ValueError("top_k must be >= 1")
    if retrieval.candidate_k < retrieval.top_k:
        raise ValueError("candidate_k must be >= top_k")

    answer = candidate.answer
    if "temperature" in values:
        answer.temperature = values["temperature"]
    if "max_tokens" in values:
        answer.max_tokens = values["max_tokens"]
    if "max_context_chunks" in values:
        answer.max_context_chunks = values["max_context_chunks"]
    if not 0.0 <= answer.temperature <= 2.0:
        raise ValueError("temperature must be within [0, 2]")
    if answer.max_tokens < 32:
        raise ValueError("max_tokens must be >= 32")
    if answer.max_context_chunks < 1:
        raise ValueError("max_context_chunks must be >= 1")

    if "cache_semantic_threshold" in values:
        candidate.cache.semantic_threshold = values["cache_semantic_threshold"]
        _check_unit(
            "cache_semantic_threshold", candidate.cache.semantic_threshold
        )

    if "primary_model" in values:
        candidate.models.primary.model = values["primary_model"]

    if "prompt_variant" in values:
        index = values["prompt_variant"]
        available = min(len(PROMPT_VARIANTS["en"]), len(PROMPT_VARIANTS["ru"]))
        if index < 0 or index >= available:
            raise ValueError(
                f"prompt_variant must be within [0, {available - 1}], got {index}"
            )
        if index:
            for lang in candidate.languages:
                suffix = PROMPT_VARIANTS.get(lang, PROMPT_VARIANTS["en"])[index]
                base = candidate.answer.system_prompts.get(lang, "").rstrip()
                candidate.answer.system_prompts[lang] = f"{base} {suffix}".strip()
            candidate.answer.prompt_version = (
                f"{cfg.answer.prompt_version}-p{index}"
            )

    # Reuse the normal config validation, then keep the eval/model invariants
    # that `validate` enforces (qgen/judge models must stay distinct).
    candidate.validate()
    return candidate


__all__ = [
    "DEFAULT_SPACE",
    "PARAM_KINDS",
    "PROMPT_VARIANTS",
    "apply_params",
    "search_space",
]
