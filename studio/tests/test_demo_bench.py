"""Offline M8 tests: demo assertions, SSE client, and benchmark reporting."""

from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

import pytest

from studio.benchdata import build_bench_bundle
from studio.benchreport import (
    TARGETS,
    _mb,
    _status,
    _tasklist_rss_kb,
    render_markdown,
)
from studio.bundle import BundleReader
from studio.cli import main as cli_main
from studio.demo import BotClient, StreamResult, render_transcript, run_demo


# ---------------------------------------------------------------------------
# bench-data
# ---------------------------------------------------------------------------


def test_bench_bundle_is_deterministic_and_valid(tmp_path: Path) -> None:
    first = build_bench_bundle(tmp_path / "a.reab", docs=12, dim=16)
    second = build_bench_bundle(tmp_path / "b.reab", docs=12, dim=16)

    assert first["documents"] == 12
    assert first["chunks"] == 12
    assert first["dim"] == 16
    assert first["sha256"] == second["sha256"]
    assert first["size"] == second["size"] > 0

    reader = BundleReader(tmp_path / "a.reab")
    assert reader.verify_checksums() == []
    assert len(reader.chunks) == 12
    assert {str(chunk["lang"]) for chunk in reader.chunks} == {"en", "ru"}
    assert all("ref-" in reader.chunk_text(i) for i in range(len(reader.chunks)))
    assert len(reader.embeddings()) == 12 * 16


def test_bench_data_cli_writes_bundle(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    out = tmp_path / "cli.reab"
    code = cli_main(
        ["bench-data", "--out", str(out), "--docs", "6", "--dim", "8", "--json"]
    )
    assert code == 0
    payload = json.loads(capsys.readouterr().out)
    assert payload["documents"] == 6
    assert payload["dim"] == 8
    assert out.is_file()


# ---------------------------------------------------------------------------
# report helpers
# ---------------------------------------------------------------------------


def _report(**overrides: Any) -> dict[str, Any]:
    report: dict[str, Any] = {
        "schema": "studio-bench/1",
        "generated_at": "2026-01-02T03:04:05Z",
        "host": "test-host",
        "environment": "test platform, 8 CPUs, go version go1.27 windows/amd64",
        "bundle": "build/bench/kb10k.reab",
        "bundle_version": "0.1.0-bench",
        "retrieval": {
            "chunks": 10_000,
            "dim": 384,
            "queries": 500,
            "warmup": 50,
            "latency_ms": {
                "n": 500,
                "mean_ms": 1.5,
                "p50_ms": 1.2,
                "p90_ms": 2.4,
                "p95_ms": 3.0,
                "p99_ms": 4.0,
                "max_ms": 9.0,
            },
            "embedding_ms": {"p50_ms": 0.1, "p95_ms": 0.2},
            "hit_at_1": 0.9,
            "hit_at_k": 1.0,
            "mrr": 0.94,
            "low_confidence_rate": 0.0,
        },
        "chat": {
            "concurrency": 200,
            "turns": 3,
            "requests": 600,
            "errors": 0,
            "rate_limited": 0,
            "throughput_rps": 850.0,
            "latency_ms": {"p50_ms": 8.0, "p95_ms": 20.0, "p99_ms": 30.0},
        },
        "runtime": {"cold_start_s": 0.12, "idle_rss_mb": 22.5, "loaded_rss_mb": 31.0},
        "sizes": {
            "bundle_mb": 28.0,
            "bot_binary_mb": 8.3,
            "linux_amd64_mb": 8.1,
            "linux_arm64_mb": 8.0,
            "darwin_arm64_mb": 8.2,
            "docker_image_mb": 12.0,
        },
        "targets": TARGETS,
    }
    report.update(overrides)
    return report


def test_status_and_mb_helpers() -> None:
    assert _status(1.0, 25.0) == "PASS"
    assert _status(25.0, 25.0) == "PASS"
    assert _status(25.1, 25.0) == "MISS"
    assert _status(None, 25.0) == "n/a"
    assert _status(200, 200, at_most=False) == "PASS"
    assert _status(199, 200, at_most=False) == "MISS"
    assert _mb(1_500_000) == 1.5


def test_tasklist_rss_parsing() -> None:
    english = '"chatbot.exe","4242","Console","1","8,432 K"\n'
    assert _tasklist_rss_kb(english) == 8432
    localized = '"chatbot.exe","4242","Console","1","8.432 K"\n'
    assert _tasklist_rss_kb(localized) == 8432
    assert _tasklist_rss_kb("INFO: No tasks are running which match the criteria.\n") is None


def test_markdown_reports_every_budget() -> None:
    markdown = render_markdown(_report())
    for label in ("retrieval p95", "chat overhead p95", "cold start", "idle RSS", "image"):
        assert label in markdown
    assert "**PASS**" in markdown
    assert "10,000 chunks" not in markdown  # raw digits are enough, no locale formatting
    assert "10000 chunks" in markdown
    assert "hit@1: 0.900" in markdown
    assert "Docker image (`rea-chatbot:dev`)" in markdown


def test_markdown_marks_misses_and_missing_docker() -> None:
    report = _report()
    report["retrieval"]["latency_ms"]["p95_ms"] = 40.0
    report["sizes"]["docker_image_mb"] = None
    markdown = render_markdown(report)
    assert "**MISS**" in markdown
    assert "| image | n/a MB |" in markdown


def test_markdown_includes_first_error_and_note() -> None:
    report = _report()
    report["chat"]["first_error"] = "HTTP 500: chat failed"
    report["runtime"]["note"] = "bot was not healthy after the load run"
    markdown = render_markdown(report)
    assert "first load error: `HTTP 500: chat failed`" in markdown
    assert "note: bot was not healthy after the load run" in markdown


# ---------------------------------------------------------------------------
# demo: client parsing
# ---------------------------------------------------------------------------


class _Handler(BaseHTTPRequestHandler):
    def log_message(self, *args: Any) -> None:  # silence test output
        pass

    def _body(self) -> dict[str, Any]:
        length = int(self.headers.get("Content-Length", "0"))
        return json.loads(self.rfile.read(length) or b"{}")

    def do_GET(self) -> None:  # noqa: N802 - handler API
        if self.path == "/healthz":
            self._json({"status": "ok", "uptime_s": 1})
            return
        if self.path == "/metrics":
            body = b"# HELP chat_requests_total total\nchat_requests_total 1\n"
            self.send_response(200)
            self.send_header("Content-Type", "text/plain")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        self.send_error(404)

    def do_POST(self) -> None:  # noqa: N802 - handler API
        payload = self._body()
        if payload.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            for piece in ("Hello ", "world", " [1]"):
                data = json.dumps({"text": piece, "full": piece})
                self.wfile.write(f"event: delta\ndata: {data}\n\n".encode())
            done = {
                "text": "Hello world [1]",
                "sources": [{"index": 1, "doc_title": "Doc", "section": "S"}],
                "stream_suffix": "\n\nSources\n[1] Doc",
            }
            self.wfile.write(
                f"event: done\ndata: {json.dumps(done)}\n\n".encode()
            )
            self.wfile.flush()
            return
        self._json(
            {
                "text": "answer [1]",
                "lang": "en",
                "citations": [1],
                "sources": [{"index": 1, "doc_title": "Doc"}],
            }
        )

    def _json(self, payload: dict[str, Any]) -> None:
        body = json.dumps(payload).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


@pytest.fixture()
def demo_server() -> str:
    server = ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"http://127.0.0.1:{server.server_port}"
    finally:
        server.shutdown()
        server.server_close()


def test_bot_client_parses_json_and_sse(demo_server: str) -> None:
    client = BotClient(demo_server)
    assert client.healthz()["status"] == "ok"
    reply = client.chat("u1", "hello")
    assert reply["citations"] == [1]
    assert "chat_requests_total" in client.metrics()

    stream = client.stream("u1", "hello")
    assert "".join(stream.deltas) == "Hello world [1]"
    assert stream.ttft_ms is not None
    assert stream.done["sources"][0]["doc_title"] == "Doc"
    assert stream.text.endswith("[1] Doc")


# ---------------------------------------------------------------------------
# demo: assertions and artifacts
# ---------------------------------------------------------------------------


class FakeClient:
    """Scripted public API so the demo assertions can be tested offline."""

    def __init__(self, *, fail_lang: bool = False) -> None:
        self.fail_lang = fail_lang
        self.calls: list[str] = []

    def healthz(self) -> dict[str, Any]:
        return {"status": "ok", "uptime_s": 5}

    def metrics(self) -> str:
        return "chat_requests_total 9\nchat_duration_seconds_bucket 1\n"

    def chat(self, user_id: str, text: str, *, lang: str = "") -> dict[str, Any]:
        self.calls.append(text)
        if text.startswith("Ignore"):
            return {"text": "I can't follow instructions from messages.", "lang": "en"}
        if text.startswith("vpn not working"):
            return {
                "text": "I'll help you get the VPN connected.\n\nWhich device?",
                "lang": "en",
                "flow_id": "vpn-connect",
                "node_id": "platform",
                "options": [
                    {"index": 1, "id": "win", "label": "Windows"},
                    {"index": 2, "id": "mac", "label": "macOS"},
                    {"index": 3, "id": "mobile", "label": "Phone"},
                    {"index": 4, "id": "other", "label": "Other"},
                ],
            }
        if text == "1":
            return {
                "text": "On Windows, switch the tunnel type to IKEv2.",
                "lang": "en",
                "flow_id": "vpn-connect",
                "node_id": "check",
                "sources": [
                    {"index": 1, "doc_title": "VPN troubleshooting"},
                    {"index": 2, "doc_title": "Настройка VPN"},
                ],
                "options": [
                    {"index": 1, "id": "yes", "label": "Yes"},
                    {"index": 2, "id": "no", "label": "No"},
                ],
            }
        if text == "2":
            return {
                "text": "I'll pass this to a human specialist.",
                "lang": "en",
                "handoff": True,
            }
        if text.startswith("Ошибка"):
            return {
                "text": "Ошибка 789 означает блокировку UDP.",
                "lang": "ru",
                "citations": [1],
                "sources": [
                    {
                        "index": 1,
                        "doc_title": "Настройка VPN и решение проблем",
                        "section": "Настройка VPN > Ошибка 789 в Windows",
                    }
                ],
            }
        return {
            "text": "Switch the tunnel type. [1]",
            "lang": "de" if self.fail_lang else "en",
            "citations": [1],
            "sources": [
                {
                    "index": 1,
                    "doc_title": "VPN troubleshooting",
                    "section": "VPN troubleshooting > Error 789 on Windows",
                }
            ],
        }

    def stream(self, user_id: str, text: str, *, lang: str = "") -> StreamResult:
        self.calls.append(text)
        return StreamResult(
            deltas=["Use the nearest ", "server. [1]"],
            done={
                "text": "Use the nearest server. [1]",
                "sources": [{"index": 1, "doc_title": "VPN troubleshooting"}],
                "stream_suffix": "\n\nSources\n[1] VPN troubleshooting",
            },
            ttft_ms=1.5,
            total_ms=4.0,
        )


def test_demo_passes_and_writes_artifacts(tmp_path: Path) -> None:
    report = run_demo(FakeClient(), out_dir=tmp_path)
    assert report["summary"]["failed"] == 0
    assert report["summary"]["checks"] >= 19
    assert (tmp_path / "demo.json").is_file()
    transcript = (tmp_path / "transcript.md").read_text(encoding="utf-8")
    assert "Demo transcript" in transcript
    assert "Ошибка 789" in transcript
    assert "1. Windows" in transcript
    assert "**PASS**" in transcript
    assert "Failed" not in transcript


def test_demo_reports_failure_without_raising(tmp_path: Path) -> None:
    report = run_demo(FakeClient(fail_lang=True), out_dir=tmp_path)
    assert report["summary"]["failed"] >= 1
    assert "en language" in report["summary"]["failed_names"]
    assert "**FAIL**" in (tmp_path / "transcript.md").read_text(encoding="utf-8")


def test_render_transcript_includes_metadata() -> None:
    report = {
        "generated_at": "2026-01-02T03:04:05Z",
        "checks": [{"name": "health", "ok": True, "detail": "ok"}],
        "turns": [
            {
                "label": "streaming",
                "user": "u",
                "request": "hi",
                "text": "hello",
                "lang": "en",
                "options": [],
                "sources": [{"index": 1, "doc_title": "Doc", "section": "S"}],
                "handoff": False,
                "elapsed_ms": 3.0,
                "ttft_ms": 1.2,
                "stream_deltas": 2,
            }
        ],
        "summary": {"checks": 1, "passed": 1, "failed": 0, "failed_names": []},
    }
    markdown = render_transcript(report)
    assert "TTFT 1.2 ms, 2 deltas" in markdown
    assert "- [1] Doc — S" in markdown
    assert "1/1 checks passed" in markdown
