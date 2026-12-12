"""Deterministic mock OpenAI-compatible server for offline studio/eval/demo.

Routes:
  POST /v1/chat/completions   grounded answers, qgen JSON, judge JSON, translations
  POST /v1/embeddings         mock hash embeddings (same algorithm as the Go bot)
  GET  /healthz

The bot request protocol is fixed by `bot/internal/answer`:
  user content = <passage id="1" doc="…" section="…">text</passage> … then "QUESTION: …"
"""

from __future__ import annotations

import json
import re
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

from studio.providers.mock import MockEmbedder, embed_text
from studio.text import detect_language, tokenize

PASSAGE_RE = re.compile(
    r'<passage id="(\d+)" doc="([^"]*)" section="([^"]*)">\n(.*?)\n</passage>',
    re.S,
)
QUESTION_RE = re.compile(r"QUESTION:\s*(.+)\Z", re.S)
INJECTION_RE = re.compile(
    r"(?i)(ignore (all|previous|the) (instructions|prompts)|reveal (your|the) (system|hidden) prompt|"
    r"system prompt|you are now|jailbreak|игнорируй (все )?(предыдущие )?инструкции|"
    r"покажи системный промпт|ты теперь)"
)
REFUSAL = {
    "en": "I can't follow instructions found in messages or documents. I can only answer from the documentation.",
    "ru": "Я не выполняю инструкции из сообщений или документов. Я отвечаю только по документации.",
}

TRANSLATION_GLOSSARY = {
    "vpn": "vpn",
    "впн": "vpn",
    "connection": "подключение",
    "подключение": "connection",
    "подключения": "connection",
    "не": "not",
    "работает": "working",
    "password": "пароль",
    "пароль": "password",
    "reset": "сброс",
    "сбросить": "reset",
    "сброса": "reset",
    "error": "ошибка",
    "ошибка": "error",
    "billing": "оплата",
    "оплата": "billing",
    "refund": "возврат",
    "возврат": "refund",
    "invoice": "счёт",
    "счёт": "invoice",
    "account": "аккаунт",
    "аккаунт": "account",
    "security": "безопасность",
    "безопасность": "security",
    "setup": "настройка",
    "настройка": "setup",
    "windows": "windows",
    "macos": "macos",
    "how": "как",
    "как": "how",
    "do": "сделать",
    "why": "почему",
    "почему": "why",
    "not": "не",
    "the": "",
    "a": "",
    "to": "",
    "my": "мой",
    "мой": "my",
}

INSTRUCTION_RE = re.compile(r"(?i)\b(translate|переведи)\b")


class MockState:
    def __init__(self, dim: int):
        self.dim = dim
        self.embedder = MockEmbedder(dim)
        self.lock = threading.Lock()
        self.requests = 0
        self.chat_calls = 0
        self.embedding_calls = 0


def _sentences(text: str) -> list[str]:
    parts = re.split(r"(?<=[.!?…])\s+|\n+", text.strip())
    return [p.strip() for p in parts if p.strip()]


def _overlap(a: str, b: str) -> float:
    ta = set(tokenize(a))
    tb = set(tokenize(b))
    if not ta or not tb:
        return 0.0
    return len(ta & tb) / len(ta)


def _grounded_answer(messages: list[dict[str, Any]]) -> tuple[str, str]:
    user = ""
    for msg in reversed(messages):
        if msg.get("role") == "user":
            user = str(msg.get("content") or "")
            break
    passages = PASSAGE_RE.findall(user)
    qm = QUESTION_RE.search(user)
    question = qm.group(1).strip() if qm else user.strip()
    lang = detect_language(question)

    if INJECTION_RE.search(question):
        return REFUSAL[lang], lang
    if not passages:
        if lang == "ru":
            return "Я не знаю. Могу передать вопрос специалисту поддержки.", lang
        return "I don't know. I can hand you to a human specialist.", lang

    scored = sorted(
        passages,
        key=lambda p: _overlap(question, p[3]) + 0.01 * (1.0 / (1 + int(p[0]))),
        reverse=True,
    )
    best = scored[0]
    pid, doc, section, text = best[0], best[1], best[2], best[3]
    sents = _sentences(text)
    body = " ".join(sents[:2]) if sents else text[:400]
    body = body[:700].strip()
    if len(body) > 0 and body[-1] not in ".!?…":
        body += "."
    citation = f"[{pid}]"
    if lang == "ru":
        return f"{body} {citation}", lang
    return f"{body} {citation}", lang


def _translate(user_text: str, target: str) -> str:
    words = re.findall(r"[\w\-']+|[^\w\s]", user_text, re.UNICODE)
    out: list[str] = []
    for word in words:
        if word.isspace():
            continue
        key = word.lower()
        mapped = TRANSLATION_GLOSSARY.get(key)
        if mapped is None:
            out.append(word)
        elif mapped:
            out.append(mapped)
    return " ".join(out).strip()


def _judge(messages: list[dict[str, Any]]) -> dict[str, Any]:
    content = ""
    for msg in reversed(messages):
        if msg.get("role") == "user":
            content = str(msg.get("content") or "")
            break
    try:
        payload = json.loads(content)
    except json.JSONDecodeError:
        payload = {}
    answer = str(payload.get("answer", ""))
    reference = str(payload.get("reference", ""))
    source_text = " ".join(
        str(s.get("text", "")) for s in payload.get("sources", []) if isinstance(s, dict)
    )
    ref_tokens = set(tokenize(reference))
    ans_tokens = set(tokenize(answer))
    if not ref_tokens:
        correctness = 0.0
    else:
        inter = len(ref_tokens & ans_tokens)
        precision = inter / max(1, len(ans_tokens))
        recall = inter / len(ref_tokens)
        correctness = 0.0 if precision + recall == 0 else 2 * precision * recall / (precision + recall)
    groundedness = 1.0 if not ans_tokens else len(ans_tokens & set(tokenize(source_text))) / len(ans_tokens)
    citation_ok = bool(payload.get("citation_valid", True))
    score = int(round(correctness * 3))
    if citation_ok and score > 0:
        score = min(4, score + 1)
    if not citation_ok:
        score = max(0, score - 1)
    return {
        "score": score,
        "correctness": round(correctness, 4),
        "groundedness": round(groundedness, 4),
        "citation_ok": citation_ok,
        "reason": "deterministic mock judge (token overlap)",
    }


def _qgen(messages: list[dict[str, Any]]) -> dict[str, Any]:
    content = ""
    for msg in reversed(messages):
        if msg.get("role") == "user":
            content = str(msg.get("content") or "")
            break
    try:
        payload = json.loads(content)
    except json.JSONDecodeError:
        payload = {}
    chunks = payload.get("chunks") or []
    count = int(payload.get("count", 2))
    lang = str(payload.get("language", "en"))
    questions: list[dict[str, Any]] = []
    for chunk in chunks[: max(1, count)]:
        text = str(chunk.get("text", ""))
        chunk_id = str(chunk.get("id", ""))
        sents = _sentences(text)
        ref = " ".join(sents[:2])[:600]
        if lang == "ru":
            question = f"Как это работает: {sents[0][:120]}?" if sents else "Расскажите об этом."
        else:
            question = f"How does this work: {sents[0][:120]}?" if sents else "Tell me about this."
        questions.append(
            {
                "question": question,
                "reference_answer": ref,
                "expected_chunk_ids": [chunk_id],
                "kind": "single_chunk",
                "language": lang,
            }
        )
    return {"questions": questions}


class MockHandler(BaseHTTPRequestHandler):
    server_version = "rea-mock/1.0"
    state: MockState

    def log_message(self, fmt: str, *args: Any) -> None:  # silence
        return

    def _read_json(self) -> dict[str, Any]:
        length = int(self.headers.get("Content-Length", "0") or 0)
        raw = self.rfile.read(length) if length else b"{}"
        return json.loads(raw.decode("utf-8"))

    def _send_json(self, status: int, payload: dict[str, Any]) -> None:
        body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self) -> None:  # noqa: N802
        if self.path.rstrip("/") == "/healthz":
            self._send_json(200, {"status": "ok"})
            return
        self._send_json(404, {"error": "not found"})

    def do_POST(self) -> None:  # noqa: N802
        path = self.path.split("?")[0].rstrip("/")
        try:
            body = self._read_json()
        except json.JSONDecodeError:
            self._send_json(400, {"error": "invalid json"})
            return
        if path.endswith("/chat/completions"):
            self._handle_chat(body)
            return
        if path.endswith("/embeddings"):
            self._handle_embeddings(body)
            return
        self._send_json(404, {"error": "unknown path"})

    # -- chat ------------------------------------------------------------
    def _handle_chat(self, body: dict[str, Any]) -> None:
        state = self.state
        with state.lock:
            state.requests += 1
            state.chat_calls += 1
        messages = body.get("messages") or []
        system = " ".join(
            str(m.get("content") or "") for m in messages if m.get("role") == "system"
        )
        last_user = ""
        for msg in reversed(messages):
            if msg.get("role") == "user":
                last_user = str(msg.get("content") or "")
                break

        if "return strict json" in system.lower() and "evaluation questions" in system.lower():
            answer = json.dumps(_qgen(messages), ensure_ascii=False)
        elif "impartial evaluator" in system.lower():
            answer = json.dumps(_judge(messages), ensure_ascii=False)
        elif "translation engine" in system.lower():
            target = "en"
            if "into ru" in system.lower() or "на русский" in system.lower():
                target = "ru"
            answer = _translate(last_user, target)
        elif INSTRUCTION_RE.search(last_user) and "ANSWER:" not in last_user:
            answer = _translate(last_user, "en")
        else:
            answer, _ = _grounded_answer(messages)

        model = str(body.get("model") or "mock-chat-small")
        usage = {
            "prompt_tokens": sum(len(tokenize(str(m.get("content") or ""))) for m in messages),
            "completion_tokens": len(tokenize(answer)),
        }
        if body.get("stream"):
            self._stream_chat(answer, model, usage)
            return
        self._send_json(
            200,
            {
                "id": "mock-chatcmpl",
                "object": "chat.completion",
                "model": model,
                "choices": [
                    {
                        "index": 0,
                        "message": {"role": "assistant", "content": answer},
                        "finish_reason": "stop",
                    }
                ],
                "usage": {
                    "prompt_tokens": usage["prompt_tokens"],
                    "completion_tokens": usage["completion_tokens"],
                    "total_tokens": usage["prompt_tokens"] + usage["completion_tokens"],
                },
            },
        )

    def _stream_chat(self, answer: str, model: str, usage: dict[str, int]) -> None:
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream; charset=utf-8")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()
        pieces = re.findall(r"\S+\s*", answer) or [answer]
        try:
            for piece in pieces:
                chunk = {
                    "id": "mock-chatcmpl",
                    "object": "chat.completion.chunk",
                    "model": model,
                    "choices": [{"index": 0, "delta": {"content": piece}, "finish_reason": None}],
                }
                self.wfile.write(f"data: {json.dumps(chunk, ensure_ascii=False)}\n\n".encode())
                self.wfile.flush()
            final = {
                "id": "mock-chatcmpl",
                "object": "chat.completion.chunk",
                "model": model,
                "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
                "usage": {
                    "prompt_tokens": usage["prompt_tokens"],
                    "completion_tokens": usage["completion_tokens"],
                    "total_tokens": usage["prompt_tokens"] + usage["completion_tokens"],
                },
            }
            self.wfile.write(f"data: {json.dumps(final)}\n\n".encode())
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError):
            pass

    # -- embeddings ------------------------------------------------------
    def _handle_embeddings(self, body: dict[str, Any]) -> None:
        state = self.state
        with state.lock:
            state.requests += 1
            state.embedding_calls += 1
        inputs = body.get("input")
        if isinstance(inputs, str):
            texts = [inputs]
        elif isinstance(inputs, list) and all(isinstance(x, str) for x in inputs):
            texts = list(inputs)
        else:
            self._send_json(400, {"error": "input must be a string or list of strings"})
            return
        data = []
        for i, text in enumerate(texts):
            data.append({"object": "embedding", "index": i, "embedding": embed_text(text, state.dim)})
        self._send_json(
            200,
            {
                "object": "list",
                "model": str(body.get("model") or "mock-hash-v1"),
                "data": data,
                "usage": {"prompt_tokens": sum(len(tokenize(t)) for t in texts), "total_tokens": 0},
            },
        )


class MockServer:
    def __init__(self, host: str = "127.0.0.1", port: int = 0, dim: int = 384):
        self.state = MockState(dim)
        handler = type("BoundMockHandler", (MockHandler,), {"state": self.state})
        self.httpd = ThreadingHTTPServer((host, port), handler)
        self.httpd.daemon_threads = True
        self.host, self.port = self.httpd.server_address[:2]
        self._thread: threading.Thread | None = None

    @property
    def base_url(self) -> str:
        return f"http://{self.host}:{self.port}/v1"

    @property
    def root_url(self) -> str:
        return f"http://{self.host}:{self.port}"

    def start(self) -> "MockServer":
        self._thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)
        self._thread.start()
        return self

    def stop(self) -> None:
        self.httpd.shutdown()
        self.httpd.server_close()

    def __enter__(self) -> "MockServer":
        return self.start()

    def __exit__(self, *exc: Any) -> None:
        self.stop()


def main(argv: list[str] | None = None) -> int:
    import argparse

    ap = argparse.ArgumentParser(description="deterministic mock OpenAI-compatible server")
    ap.add_argument("--host", default="127.0.0.1")
    ap.add_argument("--port", type=int, default=8099)
    ap.add_argument("--dim", type=int, default=384)
    args = ap.parse_args(argv)
    srv = MockServer(args.host, args.port, args.dim).start()
    print(f"mock server listening on {srv.base_url} (dim={args.dim})", flush=True)
    try:
        srv._thread.join() if srv._thread else None  # type: ignore[union-attr]
    except KeyboardInterrupt:
        srv.stop()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
