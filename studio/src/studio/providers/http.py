"""Minimal OpenAI-compatible HTTP client (chat + embeddings), stdlib only."""

from __future__ import annotations

import json
import time
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from typing import Any, Callable

RETRIABLE_STATUS = {408, 409, 429, 500, 502, 503, 504}


class ProviderError(RuntimeError):
    def __init__(self, message: str, *, status: int | None = None, retriable: bool = False):
        super().__init__(message)
        self.status = status
        self.retriable = retriable


@dataclass(slots=True)
class Usage:
    prompt_tokens: int = 0
    completion_tokens: int = 0

    @property
    def total(self) -> int:
        return self.prompt_tokens + self.completion_tokens

    def as_dict(self) -> dict[str, int]:
        return {
            "prompt_tokens": self.prompt_tokens,
            "completion_tokens": self.completion_tokens,
            "total_tokens": self.total,
        }


@dataclass(slots=True)
class ChatResult:
    text: str
    model: str
    usage: Usage = field(default_factory=Usage)
    latency_ms: float = 0.0
    ttft_ms: float = 0.0
    finish_reason: str = "stop"


def _join(base_url: str, path: str) -> str:
    return base_url.rstrip("/") + "/" + path.lstrip("/")


def _request(
    url: str,
    payload: dict[str, Any] | None,
    api_key: str,
    timeout_s: float,
    method: str = "POST",
) -> urllib.request.Request:
    data = None
    if payload is not None:
        data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    headers = {"Content-Type": "application/json", "Accept": "application/json"}
    if api_key:
        headers["Authorization"] = f"Bearer {api_key}"
    return urllib.request.Request(url, data=data, headers=headers, method=method)


def _sleep_backoff(attempt: int) -> None:
    time.sleep(min(2.0, 0.15 * (2**attempt)))


def post_json(
    url: str,
    payload: dict[str, Any],
    api_key: str,
    timeout_s: float,
    retries: int = 2,
) -> dict[str, Any]:
    last: Exception | None = None
    for attempt in range(retries + 1):
        try:
            req = _request(url, payload, api_key, timeout_s)
            with urllib.request.urlopen(req, timeout=timeout_s) as resp:
                body = resp.read()
            return json.loads(body.decode("utf-8"))
        except urllib.error.HTTPError as exc:
            detail = ""
            try:
                detail = exc.read().decode("utf-8", "replace")[:500]
            except Exception:  # pragma: no cover - defensive
                pass
            retriable = exc.code in RETRIABLE_STATUS
            last = ProviderError(
                f"HTTP {exc.code} from {url}: {detail}", status=exc.code, retriable=retriable
            )
            if not retriable or attempt == retries:
                raise last from exc
            _sleep_backoff(attempt)
        except (urllib.error.URLError, TimeoutError, OSError) as exc:
            last = ProviderError(f"network error calling {url}: {exc}", retriable=True)
            if attempt == retries:
                raise last from exc
            _sleep_backoff(attempt)
        except json.JSONDecodeError as exc:
            raise ProviderError(f"invalid JSON from {url}: {exc}") from exc
    raise last or ProviderError("unreachable")


class ChatClient:
    """One OpenAI-compatible chat endpoint; retries and streaming included."""

    def __init__(
        self,
        base_url: str,
        api_key: str,
        model: str,
        timeout_ms: int = 60_000,
        max_retries: int = 2,
        pricing_input_per_1m: float = 0.0,
        pricing_output_per_1m: float = 0.0,
    ):
        if not base_url:
            raise ProviderError("chat base URL is empty; set the configured env var")
        if not model:
            raise ProviderError("chat model name is empty")
        self.base_url = base_url
        self.api_key = api_key
        self.model = model
        self.timeout_s = timeout_ms / 1000.0
        self.max_retries = max_retries
        self.pricing_input = pricing_input_per_1m
        self.pricing_output = pricing_output_per_1m

    def cost_usd(self, usage: Usage) -> float:
        return (
            usage.prompt_tokens * self.pricing_input / 1_000_000.0
            + usage.completion_tokens * self.pricing_output / 1_000_000.0
        )

    def chat(
        self,
        messages: list[dict[str, Any]],
        *,
        temperature: float = 0.2,
        max_tokens: int = 700,
        stream: bool = False,
        on_token: Callable[[str, str], None] | None = None,
        extra: dict[str, Any] | None = None,
    ) -> ChatResult:
        payload: dict[str, Any] = {
            "model": self.model,
            "messages": messages,
            "temperature": temperature,
            "max_tokens": max_tokens,
            "stream": stream,
        }
        if extra:
            payload.update(extra)
        if stream:
            return self._chat_stream(payload, on_token)
        return self._chat_once(payload)

    def _chat_once(self, payload: dict[str, Any]) -> ChatResult:
        started = time.perf_counter()
        data = post_json(
            _join(self.base_url, "chat/completions"),
            payload,
            self.api_key,
            self.timeout_s,
            self.max_retries,
        )
        elapsed = (time.perf_counter() - started) * 1000.0
        choices = data.get("choices") or []
        if not choices:
            raise ProviderError("chat response has no choices")
        message = choices[0].get("message") or {}
        text = message.get("content") or ""
        usage = _usage_from(data.get("usage"))
        return ChatResult(
            text=text,
            model=str(data.get("model", payload["model"])),
            usage=usage,
            latency_ms=elapsed,
            ttft_ms=elapsed,
            finish_reason=str(choices[0].get("finish_reason", "stop")),
        )

    def _chat_stream(
        self, payload: dict[str, Any], on_token: Callable[[str, str], None] | None
    ) -> ChatResult:
        payload = dict(payload)
        payload["stream"] = True
        payload.setdefault("stream_options", {"include_usage": True})
        started = time.perf_counter()
        ttft = 0.0
        text_parts: list[str] = []
        usage = Usage()
        model = str(payload["model"])
        finish = "stop"
        last_error: Exception | None = None
        for attempt in range(self.max_retries + 1):
            text_parts = []
            ttft = 0.0
            usage = Usage()
            try:
                req = _request(
                    _join(self.base_url, "chat/completions"),
                    payload,
                    self.api_key,
                    self.timeout_s,
                )
                with urllib.request.urlopen(req, timeout=self.timeout_s) as resp:
                    for raw in resp:
                        line = raw.decode("utf-8", "replace").strip()
                        if not line or not line.startswith("data:"):
                            continue
                        data_str = line[5:].strip()
                        if data_str == "[DONE]":
                            break
                        try:
                            chunk = json.loads(data_str)
                        except json.JSONDecodeError:
                            continue
                        if chunk.get("model"):
                            model = str(chunk["model"])
                        if chunk.get("usage"):
                            usage = _usage_from(chunk["usage"])
                        for choice in chunk.get("choices") or []:
                            delta = choice.get("delta") or {}
                            piece = delta.get("content")
                            if piece:
                                if ttft == 0.0:
                                    ttft = (time.perf_counter() - started) * 1000.0
                                text_parts.append(piece)
                                if on_token is not None:
                                    on_token(piece, "".join(text_parts))
                            if choice.get("finish_reason"):
                                finish = str(choice["finish_reason"])
                elapsed = (time.perf_counter() - started) * 1000.0
                return ChatResult(
                    text="".join(text_parts),
                    model=model,
                    usage=usage,
                    latency_ms=elapsed,
                    ttft_ms=ttft or elapsed,
                    finish_reason=finish,
                )
            except urllib.error.HTTPError as exc:
                last_error = ProviderError(
                    f"HTTP {exc.code} on stream",
                    status=exc.code,
                    retriable=exc.code in RETRIABLE_STATUS,
                )
                if exc.code not in RETRIABLE_STATUS or attempt == self.max_retries:
                    raise last_error from exc
            except (urllib.error.URLError, TimeoutError, OSError) as exc:
                last_error = ProviderError(f"stream network error: {exc}", retriable=True)
                if attempt == self.max_retries:
                    raise last_error from exc
            _sleep_backoff(attempt)
        raise last_error or ProviderError("stream failed")


def _usage_from(raw: Any) -> Usage:
    if not isinstance(raw, dict):
        return Usage()
    return Usage(
        prompt_tokens=int(raw.get("prompt_tokens", 0) or 0),
        completion_tokens=int(raw.get("completion_tokens", 0) or 0),
    )


class OpenAIEmbedder:
    provider = "openai_compatible"

    def __init__(
        self,
        base_url: str,
        api_key: str,
        model: str,
        dim: int,
        batch_size: int = 64,
        timeout_ms: int = 30_000,
        max_retries: int = 2,
        query_prefix: str = "",
        passage_prefix: str = "",
    ):
        if not base_url:
            raise ProviderError("embeddings base URL is empty; set the configured env var")
        if not model:
            raise ProviderError("embeddings model name is empty")
        self.base_url = base_url
        self.api_key = api_key
        self.model = model
        self.dim = dim
        self.batch_size = max(1, batch_size)
        self.timeout_s = timeout_ms / 1000.0
        self.max_retries = max_retries
        self.query_prefix = query_prefix
        self.passage_prefix = passage_prefix

    @property
    def name(self) -> str:
        return self.model

    def _embed_batch(self, texts: list[str]) -> list[list[float]]:
        data = post_json(
            _join(self.base_url, "embeddings"),
            {"model": self.model, "input": texts, "encoding_format": "float"},
            self.api_key,
            self.timeout_s,
            self.max_retries,
        )
        rows = data.get("data")
        if not isinstance(rows, list) or len(rows) != len(texts):
            raise ProviderError("embedding response has wrong number of rows")
        rows = sorted(rows, key=lambda r: int(r.get("index", 0)))
        out: list[list[float]] = []
        for row in rows:
            vec = row.get("embedding")
            if not isinstance(vec, list):
                raise ProviderError("embedding row missing 'embedding'")
            if len(vec) != self.dim:
                raise ProviderError(
                    f"embedding dim {len(vec)} != configured dim {self.dim}; "
                    "check embeddings.dim and the model"
                )
            out.append([float(x) for x in vec])
        return out

    def embed_passages(self, texts: list[str]) -> list[list[float]]:
        out: list[list[float]] = []
        for i in range(0, len(texts), self.batch_size):
            batch = [self.passage_prefix + t for t in texts[i : i + self.batch_size]]
            out.extend(self._embed_batch(batch))
        return out

    def embed_query(self, text: str) -> list[float]:
        return self._embed_batch([self.query_prefix + text])[0]
