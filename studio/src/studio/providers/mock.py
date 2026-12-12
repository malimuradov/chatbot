"""Deterministic mock embedding provider.

The algorithm is part of the offline contract: Studio builds bundle vectors with
it and the Go bot must embed queries identically (`bot/internal/embed/mock.go`,
mirrored by `bot/cmd/mockllm`). It is a signed feature-hashing bag of tokens plus
character 4-grams, so it is lexical and deterministic — good enough to exercise
retrieval, caching, and evaluation without any network, *not* a semantic model.
"""

from __future__ import annotations

import math

from studio.text import tokenize

FNV_OFFSET = 0xCBF29CE484222325
FNV_PRIME = 0x100000001B3
MASK64 = 0xFFFFFFFFFFFFFFFF
NGRAM_WEIGHT = 0.35


def fnv1a64(data: bytes) -> int:
    h = FNV_OFFSET
    for b in data:
        h ^= b
        h = (h * FNV_PRIME) & MASK64
    return h


def embed_text(text: str, dim: int) -> list[float]:
    if dim <= 0:
        raise ValueError("dim must be positive")
    vec = [0.0] * dim
    for token in tokenize(text):
        h = fnv1a64(token.encode("utf-8"))
        vec[h % dim] += -1.0 if (h >> 63) & 1 else 1.0
        if len(token) >= 4:
            for i in range(len(token) - 3):
                gram = token[i : i + 4]
                h2 = fnv1a64(gram.encode("utf-8"))
                sign = -1.0 if (h2 >> 63) & 1 else 1.0
                vec[h2 % dim] += sign * NGRAM_WEIGHT
    norm = math.sqrt(sum(v * v for v in vec))
    if norm > 0:
        inv = 1.0 / norm
        vec = [v * inv for v in vec]
    return [float(f) for f in vec]  # match Go float32 rounding


class MockEmbedder:
    provider = "mock"

    def __init__(self, dim: int = 384, model: str = "mock-hash-v1"):
        self.dim = dim
        self.model = model

    def embed_passages(self, texts: list[str]) -> list[list[float]]:
        return [embed_text(t, self.dim) for t in texts]

    def embed_query(self, text: str) -> list[float]:
        return embed_text(text, self.dim)

    @property
    def name(self) -> str:
        return self.model
