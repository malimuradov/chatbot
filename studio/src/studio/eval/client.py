"""HTTP client for the bot `/chat` endpoint, including SSE streaming.

The evaluator only needs one operation, so the protocol stays deliberately
small: send a user turn, return the complete `engine.Response`. Streaming is
used to measure real client-side time-to-first-token; the bot's final `done`
event still carries the complete response, so the rest of the evaluator never
has to stitch deltas together.
"""

from __future__ import annotations

import json
import time
import urllib.error
import urllib.request
from typing import Any, Iterator, Mapping, Protocol

from studio.eval.models import BotReply


class BotError(RuntimeError):
    """Transport or protocol failure while talking to the bot under test."""

    def __init__(self, message: str, *, status: int | None = None):
        super().__init__(message)
        self.status = status


class BotClient(Protocol):
    def ask(
        self,
        text: str,
        *,
        user_id: str,
        lang: str = "",
        stream: bool | None = None,
        channel: str = "eval",
    ) -> BotReply: ...


def _join(base_url: str, path: str) -> str:
    return base_url.rstrip("/") + "/" + path.lstrip("/")


def _iter_sse(resp: Any) -> Iterator[tuple[str, str]]:
    """Yield `(event, data)` pairs from an SSE response, ignoring comments."""
    event = ""
    data: list[str] = []
    for raw in resp:
        line = raw.decode("utf-8", "replace").rstrip("\r\n")
        if not line:
            if data:
                yield event or "message", "\n".join(data)
            event, data = "", []
            continue
        if line.startswith(":"):
            continue
        field, _, value = line.partition(":")
        value = value.lstrip(" ")
        if field == "event":
            event = value
        elif field == "data":
            data.append(value)
    if data:
        yield event or "message", "\n".join(data)


class HTTPBotClient:
    """Concurrent-safe client for one bot base URL."""

    def __init__(
        self,
        base_url: str,
        *,
        timeout_s: float = 60.0,
        stream: bool = False,
        channel: str = "eval",
    ):
        if not base_url:
            raise BotError("bot base URL is empty")
        self.base_url = base_url.rstrip("/")
        self.timeout_s = timeout_s
        self.stream = stream
        self.channel = channel

    @property
    def chat_url(self) -> str:
        return _join(self.base_url, "chat")

    def ask(
        self,
        text: str,
        *,
        user_id: str,
        lang: str = "",
        stream: bool | None = None,
        channel: str | None = None,
    ) -> BotReply:
        if not user_id:
            raise BotError("user_id is required")
        if not text.strip():
            raise BotError("text is required")
        want_stream = self.stream if stream is None else stream
        payload = {
            "user_id": user_id,
            "text": text,
            "lang": lang,
            "channel": channel or self.channel,
            "stream": bool(want_stream),
        }
        data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        headers = {
            "Content-Type": "application/json",
            "Accept": "text/event-stream" if want_stream else "application/json",
        }
        request = urllib.request.Request(
            self.chat_url, data=data, headers=headers, method="POST"
        )
        started = time.perf_counter()
        try:
            resp = urllib.request.urlopen(request, timeout=self.timeout_s)
        except urllib.error.HTTPError as exc:
            detail = ""
            try:
                detail = exc.read().decode("utf-8", "replace")[:500]
            except Exception:  # pragma: no cover - defensive
                pass
            raise BotError(
                f"HTTP {exc.code} from {self.chat_url}: {detail}", status=exc.code
            ) from exc
        except (urllib.error.URLError, TimeoutError, OSError) as exc:
            raise BotError(f"network error calling {self.chat_url}: {exc}") from exc

        with resp:
            content_type = (resp.headers.get("Content-Type") or "").lower()
            if "text/event-stream" in content_type:
                return self._read_stream(resp, started)
            body = resp.read()
            latency_ms = (time.perf_counter() - started) * 1000.0
        try:
            payload = json.loads(body.decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            raise BotError(f"invalid JSON from {self.chat_url}: {exc}") from exc
        if not isinstance(payload, Mapping):
            raise BotError(f"expected a JSON object from {self.chat_url}")
        return BotReply.from_payload(payload, client_latency_ms=latency_ms)

    def _read_stream(self, resp: Any, started: float) -> BotReply:
        ttft_ms = 0.0
        done: Mapping[str, Any] | None = None
        for event, data in _iter_sse(resp):
            if event == "delta":
                if ttft_ms == 0.0:
                    ttft_ms = (time.perf_counter() - started) * 1000.0
                continue
            if event == "error":
                raise BotError(f"bot stream error: {data[:500]}")
            if event == "done":
                try:
                    parsed = json.loads(data)
                except json.JSONDecodeError as exc:
                    raise BotError(f"invalid done event from {self.chat_url}: {exc}") from exc
                if isinstance(parsed, Mapping):
                    done = parsed
                break
        latency_ms = (time.perf_counter() - started) * 1000.0
        if done is None:
            raise BotError(f"stream from {self.chat_url} ended without a done event")
        return BotReply.from_payload(
            done,
            client_latency_ms=latency_ms,
            client_ttft_ms=ttft_ms,
            streamed=True,
        )


__all__ = ["BotClient", "BotError", "HTTPBotClient"]
