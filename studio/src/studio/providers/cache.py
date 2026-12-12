"""SQLite-backed embedding cache (stable across optimizer trials)."""

from __future__ import annotations

import hashlib
import os
import sqlite3
import sys
from array import array
from pathlib import Path

from studio.providers.http import OpenAIEmbedder
from studio.providers.mock import MockEmbedder

Embedder = MockEmbedder | OpenAIEmbedder


class CachedEmbedder:
    """Wraps an embedder, caching passage/query vectors by content hash."""

    def __init__(self, inner: Embedder, path: str | Path = ".studio-cache/embeddings.sqlite3"):
        self.inner = inner
        self.dim = inner.dim
        self.model = inner.name
        Path(path).parent.mkdir(parents=True, exist_ok=True)
        self.db = sqlite3.connect(str(path), check_same_thread=False)
        self.db.execute(
            "CREATE TABLE IF NOT EXISTS vectors ("
            " key TEXT PRIMARY KEY, model TEXT NOT NULL, kind TEXT NOT NULL,"
            " dim INTEGER NOT NULL, vec BLOB NOT NULL)"
        )
        self.db.commit()
        self.hits = 0
        self.misses = 0

    def _key(self, kind: str, text: str) -> str:
        payload = f"{self.model}\x00{kind}\x00{text}".encode("utf-8")
        return hashlib.sha256(payload).hexdigest()

    def _get(self, key: str) -> list[float] | None:
        row = self.db.execute("SELECT dim, vec FROM vectors WHERE key = ?", (key,)).fetchone()
        if not row:
            return None
        dim, blob = row
        if dim != self.dim:
            return None
        arr = array("f")
        arr.frombytes(blob)
        if sys.byteorder != "little":  # pragma: no cover
            arr.byteswap()
        self.hits += 1
        return list(arr)

    def _put(self, key: str, kind: str, vec: list[float]) -> list[float]:
        """Persist a vector and return the float32 values a later read yields.

        Embeddings are stored as float32 (the bundle dtype), so the first
        computation must return the same quantised values as a cache hit;
        otherwise build output would depend on cache warmth.
        """
        arr = array("f", vec)
        blob = arr.tobytes()
        if sys.byteorder != "little":  # pragma: no cover
            swapped = array("f")
            swapped.frombytes(blob)
            swapped.byteswap()
            blob = swapped.tobytes()
        self.db.execute(
            "INSERT OR REPLACE INTO vectors (key, model, kind, dim, vec) VALUES (?,?,?,?,?)",
            (key, self.model, kind, self.dim, blob),
        )
        self.misses += 1
        return list(arr)

    def embed_passages(self, texts: list[str]) -> list[list[float]]:
        keys = [self._key("passage", t) for t in texts]
        out: list[list[float] | None] = [self._get(k) for k in keys]
        missing = [i for i, vec in enumerate(out) if vec is None]
        if missing:
            fresh = self.inner.embed_passages([texts[i] for i in missing])
            for idx, vec in zip(missing, fresh):
                out[idx] = self._put(keys[idx], "passage", vec)
        self.db.commit()
        return [vec if vec is not None else [0.0] * self.dim for vec in out]

    def embed_query(self, text: str) -> list[float]:
        key = self._key("query", text)
        cached = self._get(key)
        if cached is not None:
            return cached
        vec = self._put(key, "query", self.inner.embed_query(text))
        self.db.commit()
        return vec

    def close(self) -> None:
        self.db.close()


def wrap_cache(embedder: Embedder) -> Embedder | CachedEmbedder:
    if os.environ.get("STUDIO_EMBEDDINGS_CACHE", "1") == "0":
        return embedder
    try:
        return CachedEmbedder(embedder)
    except Exception:  # pragma: no cover - cache is best effort
        return embedder
