"""Offline M6 tests: HTTP/SSE client, deterministic checks, judge, CLI."""

from __future__ import annotations

import json
import threading
from dataclasses import replace
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any, Callable

import pytest

from qgen import QGenItem, write_jsonl
from studio.bundle import BundleReader
from studio.cli import main
from studio.eval import (
    BotError,
    BotReply,
    EvalOptions,
    EvalRow,
    HTTPBotClient,
    Judge,
    JudgeParseError,
    SourceRef,
    calibrate_judge,
    citation_checks,
    evaluate_items,
    group_summary,
    numbers_check,
    parse_verdict,
    read_human_labels,
    read_rows,
    render_markdown,
    report_payload,
    retrieval_metrics,
    write_report,
)
from studio.providers import ChatClient
from studio.providers.mockserver import MockServer
from studio.testfixture import build_fixture

ReplyFn = Callable[[dict[str, Any]], "dict[str, Any] | tuple[int, dict[str, Any]] | str"]


class _FakeBot:
    """One-thread HTTP server that mimics the bot `/chat` contract."""

    def __init__(self, reply_fn: ReplyFn):
        self.reply_fn = reply_fn
        self.requests: list[dict[str, Any]] = []
        fake = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, fmt: str, *args: Any) -> None:  # silence
                return

            def do_POST(self) -> None:  # noqa: N802
                length = int(self.headers.get("Content-Length", "0") or 0)
                payload = json.loads(self.rfile.read(length) or b"{}")
                fake.requests.append(payload)
                result = fake.reply_fn(payload)
                status, body = result if isinstance(result, tuple) else (200, result)
                if isinstance(body, str):
                    raw = body.encode("utf-8")
                    self.send_response(status)
                    self.send_header("Content-Type", "text/event-stream; charset=utf-8")
                    self.send_header("Connection", "close")
                    self.end_headers()
                    self.wfile.write(raw)
                    self.close_connection = True
                    return
                if payload.get("stream") and status == 200:
                    fake._stream(self, body)
                    return
                raw = json.dumps(body, ensure_ascii=False).encode("utf-8")
                self.send_response(status)
                self.send_header("Content-Type", "application/json; charset=utf-8")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

        self.httpd = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.httpd.daemon_threads = True
        self.host, self.port = self.httpd.server_address[:2]
        self._thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)

    @property
    def url(self) -> str:
        return f"http://{self.host}:{self.port}"

    @staticmethod
    def _stream(handler: BaseHTTPRequestHandler, body: dict[str, Any]) -> None:
        handler.send_response(200)
        handler.send_header("Content-Type", "text/event-stream; charset=utf-8")
        handler.send_header("Cache-Control", "no-cache")
        handler.send_header("Connection", "close")
        handler.end_headers()
        handler.close_connection = True
        full = ""
        try:
            for piece in (str(body.get("text") or "")).split(" "):
                full = f"{full} {piece}".strip()
                data = json.dumps({"text": piece + " ", "full": full}, ensure_ascii=False)
                handler.wfile.write(f"event: delta\ndata: {data}\n\n".encode("utf-8"))
                handler.wfile.flush()
            done = json.dumps(body, ensure_ascii=False)
            handler.wfile.write(f"event: done\ndata: {done}\n\n".encode("utf-8"))
            handler.wfile.flush()
        except (BrokenPipeError, ConnectionResetError):  # pragma: no cover
            pass

    def start(self) -> "_FakeBot":
        self._thread.start()
        return self

    def stop(self) -> None:
        self.httpd.shutdown()
        self.httpd.server_close()


@pytest.fixture()
def bot_server():
    servers: list[_FakeBot] = []

    def start(reply_fn: ReplyFn) -> _FakeBot:
        server = _FakeBot(reply_fn).start()
        servers.append(server)
        return server

    yield start
    for server in servers:
        server.stop()


@pytest.fixture()
def fixture_bundle(tmp_path):
    bundle = tmp_path / "fixture.reab"
    expect = tmp_path / "fixture.json"
    build_fixture(bundle, expect)
    return BundleReader(bundle), json.loads(expect.read_text(encoding="utf-8"))


@pytest.fixture()
def chunks(fixture_bundle):
    from qgen.source import chunks_from_bundle

    reader, _ = fixture_bundle
    return chunks_from_bundle(reader)


def _item(
    item_id: str,
    question: str,
    *,
    expected: tuple[str, ...] = (),
    language: str = "en",
    axis: str = "direct",
) -> QGenItem:
    return QGenItem(
        id=item_id,
        question=question,
        language=language,
        axis=axis,
        kind="factual",
        difficulty="medium",
        reference_answer="Refunds are available within 14 days.",
        expected_chunk_ids=expected,
        expected_doc_ids=tuple(sorted({chunk.split("::")[0] for chunk in expected})),
        answerable=bool(expected),
        source="seeded",
    )


class FakeBotClient:
    def __init__(self, replies: dict[str, BotReply]):
        self.replies = replies
        self.calls: list[dict[str, Any]] = []

    def ask(
        self,
        text: str,
        *,
        user_id: str,
        lang: str = "",
        stream: bool | None = None,
        channel: str = "eval",
    ) -> BotReply:
        self.calls.append(
            {"text": text, "user_id": user_id, "lang": lang, "channel": channel}
        )
        reply = self.replies.get(text)
        if reply is None:
            raise BotError(f"unexpected question: {text}")
        if isinstance(reply, Exception):
            raise reply
        return replace(reply)


def _reply(
    text: str,
    *,
    sources: tuple[tuple[int, str], ...] = (),
    citations: tuple[int, ...] = (),
    lang: str = "en",
    handoff: bool = False,
    degraded: bool = False,
    prompt_tokens: int = 100,
    completion_tokens: int = 20,
) -> BotReply:
    return BotReply(
        text=text,
        lang=lang,
        sources=[
            SourceRef(index=index, chunk_id=chunk_id) for index, chunk_id in sources
        ],
        citations=list(citations),
        handoff=handoff,
        degraded=degraded,
        model="mock-chat-small",
        prompt_tokens=prompt_tokens,
        completion_tokens=completion_tokens,
        latency_ms=12.0,
        ttft_ms=5.0,
        client_latency_ms=15.0,
        client_ttft_ms=6.0,
    )


# -- retrieval / citation / numbers -----------------------------------------


def test_retrieval_metrics_cover_hit_recall_and_mrr():
    assert retrieval_metrics([], ["a"], 3) == {}
    top = retrieval_metrics(["a", "b"], ["a", "b", "c"], 3)
    assert top["rank"] == 1
    assert top["hit@1"] is True
    assert top["recall@k"] == 1.0
    assert top["mrr"] == 1.0
    second = retrieval_metrics(["b"], ["x", "b"], 3)
    assert second["hit@1"] is False
    assert second["hit@k"] is True
    assert second["mrr"] == 0.5
    miss = retrieval_metrics(["z"], ["a", "b"], 2)
    assert miss["hit@k"] is False
    assert miss["rank"] is None
    assert miss["mrr"] == 0.0
    assert "hit@k" not in retrieval_metrics([], [], 1)


def test_citation_checks_flag_out_of_range_and_match_sources():
    sources = [SourceRef(1, "a"), SourceRef(2, "b")]
    ok = citation_checks([1], sources, ["a"])
    assert ok["citation_valid"] is True
    assert ok["cited_expected_source"] is True
    bad = citation_checks([1, 9], sources, ["a"])
    assert bad["citation_valid"] is False
    assert bad["citation_out_of_range"] == [9]
    unrelated = citation_checks([2], sources, ["a"])
    assert unrelated["cited_expected_source"] is False
    none = citation_checks([], sources, [])
    assert none["citation_present"] is False
    assert none["cited_expected_source"] is None


def test_numbers_check_accepts_supported_values_and_flags_invented_ones():
    clean = numbers_check(
        "Refunds are available within 14 days. [1]",
        ["Refunds are available within 14 days of the first purchase."],
        "",
    )
    assert clean["unsupported_numbers"] == []
    invented = numbers_check(
        "Refunds are available within 30 days for any reason. [1]",
        ["Refunds are available within 14 days of the first purchase."],
        "Refunds are available within 14 days.",
    )
    assert invented["unsupported_numbers"] == ["30"]
    assert invented["number_count"] == 1


# -- HTTP client ------------------------------------------------------------


def test_http_client_posts_strict_payload_and_parses_sources(bot_server):
    def reply(payload: dict[str, Any]) -> dict[str, Any]:
        assert set(payload) == {"user_id", "text", "lang", "channel", "stream"}
        return {
            "text": "Refunds are available within 14 days. [1]",
            "lang": "en",
            "sources": [
                {
                    "index": 1,
                    "chunk_id": "billing::0003",
                    "doc_id": "billing",
                    "doc_title": "Billing",
                    "section": "Refunds",
                }
            ],
            "citations": [1],
            "model": "mock-chat-small",
            "usage": {"prompt_tokens": 120, "completion_tokens": 18},
            "latency_ms": 11.5,
        }

    server = bot_server(reply)
    reply_obj = HTTPBotClient(server.url).ask("refund window", user_id="u1", lang="en")
    assert reply_obj.text.startswith("Refunds are available")
    assert reply_obj.sources[0].chunk_id == "billing::0003"
    assert reply_obj.citations == [1]
    assert reply_obj.prompt_tokens == 120
    assert reply_obj.latency_ms == 11.5
    assert reply_obj.client_latency_ms >= 0.0
    assert server.requests[0]["channel"] == "eval"


def test_http_client_streams_and_measures_ttft(bot_server):
    server = bot_server(
        lambda payload: {"text": "hello grounded world", "citations": [], "sources": []}
    )
    reply = HTTPBotClient(server.url, stream=True).ask("hi", user_id="u2")
    assert reply.streamed is True
    assert reply.text == "hello grounded world"
    assert reply.client_ttft_ms >= 0.0
    assert reply.client_latency_ms >= reply.client_ttft_ms
    assert server.requests[0]["stream"] is True


def test_http_client_reports_status_and_protocol_errors(bot_server):
    server = bot_server(lambda payload: (503, {"error": "unavailable"}))
    with pytest.raises(BotError) as excinfo:
        HTTPBotClient(server.url).ask("hi", user_id="u3")
    assert excinfo.value.status == 503

    def truncated(payload: dict[str, Any]) -> str:
        return 'event: delta\ndata: {"text": "hi", "full": "hi"}\n\n'

    broken = bot_server(truncated)
    with pytest.raises(BotError):
        # A stream that ends without a `done` event is a protocol failure.
        HTTPBotClient(broken.url, stream=True).ask("hi", user_id="u4")


# -- runner -----------------------------------------------------------------


def test_evaluate_items_scores_retrieval_answering_and_cost():
    items = [
        _item("q1", "refund window", expected=("billing::0003",)),
        _item("q2", "macOS error", expected=("vpn-guide::0001",)),
        _item("q3", "enterprise contract", axis="unanswerable"),
    ]
    client = FakeBotClient(
        {
            "refund window": _reply(
                "Refunds are available within 14 days. [1]",
                sources=((1, "billing::0003"),),
                citations=(1,),
            ),
            "macOS error": _reply(
                "Try restarting. [1]",
                sources=((1, "billing::0003"),),
                citations=(1,),
            ),
            "enterprise contract": _reply(
                "I don't know. I can hand you to a human specialist.",
                handoff=True,
            ),
        }
    )
    options = EvalOptions(
        top_k=3,
        concurrency=1,
        pricing_input_per_1m=1000.0,
        pricing_output_per_1m=2000.0,
    )
    report = evaluate_items(items, client=client, options=options)
    rows = {row.item_id: row for row in report.rows}
    assert rows["q1"].retrieval["hit@1"] is True
    assert rows["q1"].retrieval["mrr"] == 1.0
    assert rows["q1"].checks["cited_expected_source"] is True
    assert rows["q2"].retrieval["hit@k"] is False
    assert rows["q2"].retrieval["mrr"] == 0.0
    assert rows["q3"].retrieval == {}
    assert rows["q3"].checks["refusal_ok"] is True
    assert rows["q1"].checks["refusal_ok"] is True
    assert rows["q2"].checks["refusal_ok"] is True
    assert rows["q1"].reply.cost_usd == pytest.approx(
        100 * 1000.0 / 1_000_000 + 20 * 2000.0 / 1_000_000
    )

    aggregate = report.aggregate
    assert aggregate["total"] == 3
    assert aggregate["errors"] == 0
    assert aggregate["answerable"] == 2
    assert aggregate["unanswerable"] == 1
    assert aggregate["retrieval"]["n"] == 2
    assert aggregate["retrieval"]["hit@1"] == 0.5
    assert aggregate["retrieval"]["hit@k"] == 0.5
    assert aggregate["retrieval"]["mrr"] == 0.5
    assert aggregate["answering"]["citation_valid_rate"] == 1.0
    assert aggregate["answering"]["refusal_ok_rate"] == 1.0
    assert aggregate["judge"]["n"] == 0
    assert aggregate["by_language"]["en"]["n"] == 3
    assert aggregate["by_axis"]["direct"]["n"] == 2
    assert aggregate["tokens"]["prompt_total"] == 300


def test_runner_isolates_transport_errors_and_reports_warnings():
    items = [_item("ok", "refund window", expected=("billing::0003",)), _item("bad", "boom")]
    client = FakeBotClient(
        {
            "refund window": _reply("Refunds. [1]", sources=((1, "billing::0003"),), citations=(1,)),
            "boom": BotError("connection refused"),
        }
    )
    report = evaluate_items(items, client=client, options=EvalOptions(concurrency=1))
    assert [row.error for row in report.rows] == ["", "connection refused"]
    assert report.aggregate["errors"] == 1
    assert report.aggregate["evaluated"] == 1


def test_context_replay_asks_prior_user_turns_first():
    item = _item("follow", "and the limit?", expected=("billing::0003",))
    item = replace(
        item,
        context=(
            {"role": "user", "content": "refund window"},
            {"role": "assistant", "content": "14 days"},
        ),
    )
    client = FakeBotClient(
        {
            "refund window": _reply("14 days. [1]", sources=((1, "billing::0003"),), citations=(1,)),
            "and the limit?": _reply("Under 2 GB. [1]", sources=((1, "billing::0003"),), citations=(1,)),
        }
    )
    report = evaluate_items(
        [item], client=client, options=EvalOptions(concurrency=1, context_replay=True)
    )
    assert [call["text"] for call in client.calls] == ["refund window", "and the limit?"]
    assert report.rows[0].context_turns == 1
    assert report.rows[0].context_errors == 0


# -- judge ------------------------------------------------------------------


def test_parse_verdict_accepts_fenced_json_and_clamps_scores():
    verdict = parse_verdict(
        '```json\n{"score": 3, "correctness": 1.2, "groundedness": -1,'
        ' "citation_ok": "true", "reason": "ok"}\n```'
    )
    assert verdict == {
        "score": 3,
        "correctness": 1.0,
        "groundedness": 0.0,
        "citation_ok": True,
        "reason": "ok",
    }


@pytest.mark.parametrize(
    "text",
    [
        "",
        "no json here",
        '{"score": 5}',
        '{"score": -1}',
        '{"score": 2.5}',
        '{"score": true}',
        '{"reason": "missing score"}',
    ],
)
def test_parse_verdict_rejects_invalid_scores(text):
    with pytest.raises(JudgeParseError):
        parse_verdict(text)


def test_calibration_against_the_mock_judge_is_offline_and_stable(repo_root):
    labels = read_human_labels(repo_root / "examples" / "fixtures" / "judge_calibration.jsonl")
    assert len(labels) == 6
    with MockServer() as mock:
        client = ChatClient(mock.base_url, "", "mock-judge-large")
        judge = Judge(client, prompt_version="judge-v1")
        report = calibrate_judge(judge, labels)
    assert report.n == 6
    assert report.errors == 0, report.cases
    assert report.evaluated == 6
    assert 0.0 <= report.exact_agreement <= 1.0
    assert report.within_one >= 0.5
    assert report.mean_absolute_error <= 1.5
    assert 0 <= report.best_threshold <= 4
    assert report.confusion
    assert all(case["predicted_score"] in range(5) for case in report.cases)
    payload = report.to_dict()
    assert payload["n"] == 6
    assert json.dumps(payload)  # serializable


# -- reports ----------------------------------------------------------------


def test_group_summary_counts_refusals_only_for_unanswerable_rows():
    answerable = EvalRow(
        item_id="a",
        question="q",
        language="en",
        axis="direct",
        split="",
        answerable=True,
        expected_chunk_ids=("x",),
        expected_doc_ids=("d",),
        reference_answer="r",
        reply=_reply("answered", sources=((1, "x"),), citations=(1,)),
    )
    answerable.checks = {"refusal_ok": False}
    unanswerable = EvalRow(
        item_id="u",
        question="q",
        language="en",
        axis="unanswerable",
        split="",
        answerable=False,
        expected_chunk_ids=(),
        expected_doc_ids=(),
        reference_answer="",
        reply=_reply("I don't know.", handoff=True),
    )
    unanswerable.checks = {"refusal_ok": True}
    summary = group_summary([answerable, unanswerable], "language")["en"]
    assert summary["refusal_ok_rate"] == 1.0


def test_report_round_trip_writes_rows_json_and_markdown(tmp_path):
    report = evaluate_items(
        [_item("q1", "refund window", expected=("billing::0003",))],
        client=FakeBotClient(
            {"refund window": _reply("Refunds. [1]", sources=((1, "billing::0003"),), citations=(1,))}
        ),
        options=EvalOptions(concurrency=1),
        meta={"bot_url": "http://bot.test"},
    )
    paths = write_report(report, tmp_path / "out")
    assert Path(paths["rows"]).exists()
    payload = json.loads(Path(paths["json"]).read_text(encoding="utf-8"))
    assert payload["schema"] == "studio-eval/1"
    assert payload["aggregate"]["total"] == 1
    assert payload["meta"]["bot_url"] == "http://bot.test"
    markdown = Path(paths["markdown"]).read_text(encoding="utf-8")
    assert "## Retrieval" in markdown
    assert "## Answering" in markdown
    assert "## By language" in markdown
    rows = read_rows(paths["rows"])
    assert rows[0].item_id == "q1"
    assert rows[0].checks["citation_valid"] is True
    assert render_markdown(report) == markdown
    assert report_payload(report)["failures"] == []


# -- CLI --------------------------------------------------------------------


def _write_questions(path: Path) -> list[QGenItem]:
    items = [
        _item("cli-answerable", "refund window", expected=("billing::0003",)),
        _item("cli-refusal", "enterprise contract", axis="unanswerable"),
    ]
    write_jsonl(path, items)
    return items


def _bot_reply(payload: dict[str, Any]) -> dict[str, Any]:
    if "enterprise" in payload["text"]:
        return {
            "text": "I don't know. I can hand you to a human specialist.",
            "lang": "en",
            "handoff": True,
            "sources": [],
            "citations": [],
        }
    return {
        "text": "Refunds are available within 14 days. [1]",
        "lang": "en",
        "sources": [
            {
                "index": 1,
                "chunk_id": "billing::0003",
                "doc_id": "billing",
                "doc_title": "Billing",
                "section": "Refunds",
            }
        ],
        "citations": [1],
        "usage": {"prompt_tokens": 50, "completion_tokens": 10},
    }


def test_eval_cli_end_to_end_with_judge_and_calibration(
    repo_root, fixture_bundle, bot_server, tmp_path, monkeypatch
):
    reader, _ = fixture_bundle
    questions = tmp_path / "questions.jsonl"
    _write_questions(questions)
    server = bot_server(_bot_reply)
    out = tmp_path / "eval"
    with MockServer() as mock:
        monkeypatch.setenv("STUDIO_LLM_BASE_URL", mock.base_url)
        code = main(
            [
                "eval",
                "--config",
                str(repo_root / "studio.example.yaml"),
                "--questions",
                str(questions),
                "--bundle",
                str(reader.path),
                "--bot-url",
                server.url,
                "--out",
                str(out),
                "--labels",
                str(repo_root / "examples" / "fixtures" / "judge_calibration.jsonl"),
                "--concurrency",
                "1",
            ]
        )
    assert code == 0
    payload = json.loads((out / "eval.json").read_text(encoding="utf-8"))
    assert payload["aggregate"]["total"] == 2
    assert payload["aggregate"]["errors"] == 0
    assert payload["aggregate"]["retrieval"]["hit@1"] == 1.0
    assert payload["aggregate"]["judge"]["n"] == 1
    assert payload["calibration"]["evaluated"] == 6
    assert len(read_rows(out / "rows.jsonl")) == 2
    assert "Evaluation report" in (out / "eval.md").read_text(encoding="utf-8")
    assert {request["user_id"].split(":")[-1] for request in server.requests} == {
        "cli-answerable",
        "cli-refusal",
    }


def test_eval_cli_calibrate_only_writes_calibration(
    repo_root, tmp_path, monkeypatch, capsys
):
    out = tmp_path / "calibration"
    with MockServer() as mock:
        monkeypatch.setenv("STUDIO_LLM_BASE_URL", mock.base_url)
        code = main(
            [
                "eval",
                "--config",
                str(repo_root / "studio.example.yaml"),
                "--calibrate",
                "--labels",
                str(repo_root / "examples" / "fixtures" / "judge_calibration.jsonl"),
                "--out",
                str(out),
                "--json",
            ]
        )
    assert code == 0
    printed = json.loads(capsys.readouterr().out)
    payload = json.loads((out / "calibration.json").read_text(encoding="utf-8"))
    assert printed == payload
    assert payload["evaluated"] == 6
    assert payload["model"] == "mock-judge-large"
    assert payload["prompt_version"] == "judge-v1"


def test_eval_cli_fail_on_error_returns_one(
    repo_root, fixture_bundle, bot_server, tmp_path
):
    reader, _ = fixture_bundle
    questions = tmp_path / "questions.jsonl"
    _write_questions(questions)
    server = bot_server(lambda payload: (503, {"error": "down"}))
    out = tmp_path / "failed"
    code = main(
        [
            "eval",
            "--config",
            str(repo_root / "studio.example.yaml"),
            "--questions",
            str(questions),
            "--bundle",
            str(reader.path),
            "--bot-url",
            server.url,
            "--out",
            str(out),
            "--no-judge",
            "--concurrency",
            "1",
            "--fail-on-error",
        ]
    )
    assert code == 1
    payload = json.loads((out / "eval.json").read_text(encoding="utf-8"))
    assert payload["aggregate"]["errors"] == 2
    assert len(payload["failures"]) == 2
    assert all("503" in failure["error"] for failure in payload["failures"])


def test_eval_cli_requires_judge_env_unless_disabled(
    repo_root, fixture_bundle, bot_server, tmp_path, monkeypatch
):
    reader, _ = fixture_bundle
    questions = tmp_path / "questions.jsonl"
    _write_questions(questions)
    server = bot_server(_bot_reply)
    monkeypatch.delenv("STUDIO_LLM_BASE_URL", raising=False)
    failed = main(
        [
            "eval",
            "--config",
            str(repo_root / "studio.example.yaml"),
            "--questions",
            str(questions),
            "--bundle",
            str(reader.path),
            "--bot-url",
            server.url,
            "--out",
            str(tmp_path / "nojudge"),
        ]
    )
    assert failed == 2
    code = main(
        [
            "eval",
            "--config",
            str(repo_root / "studio.example.yaml"),
            "--questions",
            str(questions),
            "--bundle",
            str(reader.path),
            "--bot-url",
            server.url,
            "--out",
            str(tmp_path / "plain"),
            "--no-judge",
            "--concurrency",
            "1",
        ]
    )
    assert code == 0
    payload = json.loads((tmp_path / "plain" / "eval.json").read_text(encoding="utf-8"))
    assert payload["aggregate"]["judge"]["n"] == 0
    assert payload["meta"]["judge"] is False
