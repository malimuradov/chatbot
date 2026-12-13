"""Run the runtime budgets and write `docs/bench.md`.

`make bench` first builds the bot and the synthetic 10k-chunk bundle, then this
module:

1. runs the in-process hybrid-retrieval benchmark (`bot/cmd/bench -mode retrieval`),
2. starts the real bot against the small example bundle with the deterministic
   mock model, measures cold start and idle RSS, and drives 200 concurrent
   conversations through `POST /chat` (`-mode chat`),
3. records binary sizes (and the Docker image size when the image exists locally).

Everything is local and offline: no provider credentials are read and no network
calls are made outside loopback.
"""

from __future__ import annotations

import argparse
import json
import os
import platform
import re
import shutil
import subprocess
import sys
import time
import urllib.request
from pathlib import Path
from typing import Any

from studio.bundle import BundleReader
from studio.optimize.bot import BotProcess, resolve_binary

TARGETS = {
    "retrieval_p95_ms": 25.0,
    "chat_p95_ms": 50.0,
    "cold_start_s": 1.0,
    "idle_rss_mb": 80.0,
    "image_mb": 30.0,
    "concurrency": 200,
}


# ---------------------------------------------------------------------------
# small helpers (kept pure for tests)
# ---------------------------------------------------------------------------


def _mb(value: int | float) -> float:
    return round(float(value) / (1000.0 * 1000.0), 2)


def _status(measured: float | None, target: float, *, at_most: bool = True) -> str:
    if measured is None:
        return "n/a"
    ok = measured <= target if at_most else measured >= target
    return "PASS" if ok else "MISS"


def _tasklist_rss_kb(output: str) -> int | None:
    """Parse `tasklist /FO CSV /NH` memory usage; None when the row is absent."""
    for line in output.splitlines():
        fields = [field.strip().strip('"') for field in line.split('","')]
        for field in reversed(fields):
            match = re.fullmatch(r"([\d,\.]+)\s*K", field.strip('" '))
            if match:
                return int(match.group(1).replace(",", "").replace(".", ""))
    return None


def process_rss_mb(pid: int) -> float | None:
    try:
        if os.name == "nt":
            completed = subprocess.run(
                ["tasklist", "/FI", f"PID eq {pid}", "/FO", "CSV", "/NH"],
                check=False,
                capture_output=True,
                text=True,
                timeout=10,
            )
            kb = _tasklist_rss_kb(completed.stdout)
            return None if kb is None else round(kb / 1024.0, 1)
        status = Path(f"/proc/{pid}/status")
        if status.is_file():
            for line in status.read_text(encoding="utf-8").splitlines():
                if line.startswith("VmRSS:"):
                    return round(int(line.split()[1]) / 1024.0, 1)
        completed = subprocess.run(
            ["ps", "-o", "rss=", "-p", str(pid)],
            check=False,
            capture_output=True,
            text=True,
            timeout=10,
        )
        text = completed.stdout.strip()
        return round(int(text) / 1024.0, 1) if text.isdigit() else None
    except (OSError, ValueError, subprocess.SubprocessError):
        return None


def go_version() -> str:
    for candidate in (
        shutil.which("go"),
        str(Path("tools") / "go" / "bin" / "go"),
    ):
        if not candidate:
            continue
        try:
            completed = subprocess.run(
                [candidate, "version"],
                check=False,
                capture_output=True,
                text=True,
                timeout=20,
            )
        except (OSError, subprocess.SubprocessError):
            continue
        if completed.returncode == 0 and completed.stdout.strip():
            return completed.stdout.strip()
    return "go not found"


def docker_image_size_mb(tag: str = "rea-chatbot:dev") -> float | None:
    if not shutil.which("docker"):
        return None
    try:
        completed = subprocess.run(
            ["docker", "image", "inspect", tag, "--format", "{{.Size}}"],
            check=False,
            capture_output=True,
            text=True,
            timeout=30,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    if completed.returncode != 0:
        return None
    try:
        return _mb(int(completed.stdout.strip()))
    except ValueError:
        return None


def _run_json(command: list[str]) -> dict[str, Any]:
    completed = subprocess.run(
        command,
        check=False,
        capture_output=True,
        text=True,
        timeout=900,
    )
    if completed.returncode != 0:
        detail = (completed.stderr or completed.stdout).strip().splitlines()
        raise RuntimeError(
            f"bench command failed ({completed.returncode}): {' '.join(command)}"
            + (f"\n{detail[-1]}" if detail else "")
        )
    try:
        payload = json.loads(completed.stdout)
    except json.JSONDecodeError as exc:
        raise RuntimeError(f"bench command returned invalid JSON: {exc}") from exc
    if not isinstance(payload, dict):
        raise RuntimeError("bench command returned a non-object payload")
    return payload


def _bot_binary_size_mb(path: Path) -> float | None:
    return _mb(path.stat().st_size) if path.is_file() else None


def _health(url: str, timeout: float = 1.0) -> bool:
    try:
        with urllib.request.urlopen(url, timeout=timeout) as response:
            return 200 <= int(response.status) < 300
    except OSError:
        return False


# ---------------------------------------------------------------------------
# markdown
# ---------------------------------------------------------------------------


def _fmt(value: float | None, digits: int = 2) -> str:
    return "n/a" if value is None else f"{value:.{digits}f}"


def render_markdown(report: dict[str, Any]) -> str:
    retrieval = report.get("retrieval") or {}
    chat = report.get("chat") or {}
    runtime = report.get("runtime") or {}
    sizes = report.get("sizes") or {}
    rlat = retrieval.get("latency_ms") or {}
    clat = chat.get("latency_ms") or {}
    emb = retrieval.get("embedding_ms") or {}

    rows = [
        (
            "retrieval p95",
            f"{_fmt(rlat.get('p95_ms'))} ms",
            f"< {TARGETS['retrieval_p95_ms']:.0f} ms",
            _status(rlat.get("p95_ms"), TARGETS["retrieval_p95_ms"]),
        ),
        (
            "chat overhead p95",
            f"{_fmt(clat.get('p95_ms'))} ms",
            f"< {TARGETS['chat_p95_ms']:.0f} ms",
            _status(clat.get("p95_ms"), TARGETS["chat_p95_ms"]),
        ),
        (
            "cold start",
            f"{_fmt(runtime.get('cold_start_s'))} s",
            f"< {TARGETS['cold_start_s']:.0f} s",
            _status(runtime.get("cold_start_s"), TARGETS["cold_start_s"]),
        ),
        (
            "idle RSS",
            f"{_fmt(runtime.get('idle_rss_mb'), 1)} MB",
            f"< {TARGETS['idle_rss_mb']:.0f} MB",
            _status(runtime.get("idle_rss_mb"), TARGETS["idle_rss_mb"]),
        ),
        (
            "image",
            f"{_fmt(sizes.get('docker_image_mb'))} MB",
            f"< {TARGETS['image_mb']:.0f} MB",
            _status(sizes.get("docker_image_mb"), TARGETS["image_mb"]),
        ),
    ]

    lines = [
        "# Benchmarks",
        "",
        f"Generated by `make bench` on {report.get('generated_at', 'unknown')} "
        f"({report.get('host', 'unknown host')}).",
        "",
        "| Budget | Measured | Target | Status |",
        "| --- | --- | --- | --- |",
    ]
    lines += [f"| {name} | {value} | {target} | **{status}** |" for name, value, target, status in rows]
    lines += [
        "",
        f"- bundle: `{report.get('bundle', '')}` — "
        f"{retrieval.get('chunks', 0)} chunks, dim {retrieval.get('dim', 0)}",
        f"- queries: {retrieval.get('queries', 0)} "
        f"(+{retrieval.get('warmup', 0)} warm-up), mock embeddings",
        f"- conversations: {chat.get('concurrency', 0)} x {chat.get('turns', 0)} turns, "
        f"cache disabled, mock chat model, "
        f"{report.get('chat_bundle_chunks', 0)}-chunk example bundle",
        f"- environment: {report.get('environment', 'unknown')}",
        "",
        "## Retrieval",
        "",
        "In-process hybrid BM25 + vector search with RRF fusion and the configured "
        "candidate cut-off. Embedding time is measured separately and is not part "
        "of the retrieval budget.",
        "",
        "| n | mean | p50 | p90 | p95 | p99 | max |",
        "| --- | --- | --- | --- | --- | --- | --- |",
        f"| {rlat.get('n', 0)} | {_fmt(rlat.get('mean_ms'))} ms | "
        f"{_fmt(rlat.get('p50_ms'))} ms | {_fmt(rlat.get('p90_ms'))} ms | "
        f"{_fmt(rlat.get('p95_ms'))} ms | {_fmt(rlat.get('p99_ms'))} ms | "
        f"{_fmt(rlat.get('max_ms'))} ms |",
        "",
        f"- hit@1: {_fmt(retrieval.get('hit_at_1'), 3)}",
        f"- hit@k: {_fmt(retrieval.get('hit_at_k'), 3)}",
        f"- MRR: {_fmt(retrieval.get('mrr'), 3)}",
        f"- low-confidence rate: {_fmt(retrieval.get('low_confidence_rate'), 3)}",
        f"- query embedding p50/p95: {_fmt(emb.get('p50_ms'))} / "
        f"{_fmt(emb.get('p95_ms'))} ms",
        "",
        "## Answer overhead",
        "",
        "`POST /chat` over loopback against the real bot with the deterministic "
        "mock chat model and the small example bundle, so retrieval is a "
        "negligible part of the turn. This isolates transport, routing, "
        "session, and rendering overhead; it excludes model network time. The "
        "10k-chunk retrieval budget is measured separately above.",
        "",
        "| requests | errors | rate limited | throughput | p50 | p95 | p99 |",
        "| --- | --- | --- | --- | --- | --- | --- |",
        f"| {chat.get('requests', 0)} | {chat.get('errors', 0)} | "
        f"{chat.get('rate_limited', 0)} | {_fmt(chat.get('throughput_rps'), 1)} req/s | "
        f"{_fmt(clat.get('p50_ms'))} ms | {_fmt(clat.get('p95_ms'))} ms | "
        f"{_fmt(clat.get('p99_ms'))} ms |",
        "",
        f"- cold start: {_fmt(runtime.get('cold_start_s'))} s "
        f"(spawn to `/healthz`)",
        f"- idle RSS: {_fmt(runtime.get('idle_rss_mb'), 1)} MB",
        f"- RSS after load: {_fmt(runtime.get('loaded_rss_mb'), 1)} MB",
        "",
        "## Sizes",
        "",
        "| Artifact | Size |",
        "| --- | --- |",
        f"| bundle | {_fmt(sizes.get('bundle_mb'))} MB |",
        f"| bot binary (host) | {_fmt(sizes.get('bot_binary_mb'))} MB |",
        f"| bot binary (linux/amd64) | {_fmt(sizes.get('linux_amd64_mb'))} MB |",
        f"| bot binary (linux/arm64) | {_fmt(sizes.get('linux_arm64_mb'))} MB |",
        f"| bot binary (darwin/arm64) | {_fmt(sizes.get('darwin_arm64_mb'))} MB |",
        f"| Docker image (`rea-chatbot:dev`) | {_fmt(sizes.get('docker_image_mb'))} MB |",
        "",
        "## Method",
        "",
        "- The corpus is synthetic and deterministic (`studio bench-data`, seed 7); "
        "only timings vary between machines.",
        "- Queries are derived from each chunk's section and its unique `ref-NNNNN` "
        "marker, so hit@1 has a checkable expected chunk.",
        "- The bot runs with `BOT_LLM_PROVIDER=mock`, cache disabled, rate limiting "
        "disabled, and in-process mock query embeddings; nothing leaves loopback.",
        "- Numbers are client-side wall clock. Rerun on idle hardware for a stable "
        "comparison; the committed file is one representative run.",
        "",
    ]
    if chat.get("first_error"):
        lines += [f"- first load error: `{chat['first_error']}`", ""]
    if runtime.get("note"):
        lines += [f"- note: {runtime['note']}", ""]
    return "\n".join(lines).rstrip() + "\n"


# ---------------------------------------------------------------------------
# orchestration
# ---------------------------------------------------------------------------


def collect_report(
    *,
    bundle: Path,
    chat_bundle: Path,
    bot: Path,
    bench: Path,
    out_dir: Path,
    queries: int,
    warmup: int,
    concurrency: int,
    turns: int,
    clock: Any | None = None,
) -> dict[str, Any]:
    reader = BundleReader(bundle)
    errors = reader.verify_checksums()
    if errors:
        raise RuntimeError(f"bundle failed checksum verification: {errors[0]}")
    manifest = reader.manifest

    chat_reader = BundleReader(chat_bundle)
    chat_errors = chat_reader.verify_checksums()
    if chat_errors:
        raise RuntimeError(f"chat bundle failed checksum verification: {chat_errors[0]}")

    retrieval = _run_json(
        [
            str(bench),
            "-mode",
            "retrieval",
            "-bundle",
            str(bundle),
            "-queries",
            str(queries),
            "-warmup",
            str(warmup),
        ]
    )

    env = {
        "BOT_LLM_PROVIDER": "mock",
        "BOT_LOG_LEVEL": "error",
        "BOT_RATE_LIMIT_ENABLED": "false",
        "BOT_CACHE_ENABLED": "false",
    }
    runtime: dict[str, Any] = {}
    process = BotProcess(
        binary=bot,
        bundle=chat_bundle,
        env=env,
        startup_timeout_s=30.0,
        log_path=out_dir / "bot.log",
    )
    with process as base_url:
        runtime["cold_start_s"] = round(process.ready_seconds, 3)
        time.sleep(0.5)
        runtime["idle_rss_mb"] = process_rss_mb(process.pid)
        chat = _run_json(
            [
                str(bench),
                "-mode",
                "chat",
                "-url",
                base_url,
                "-concurrency",
                str(concurrency),
                "-turns",
                str(turns),
            ]
        )
        runtime["loaded_rss_mb"] = process_rss_mb(process.pid)
        if not _health(base_url + "/healthz"):
            runtime["note"] = "bot was not healthy after the load run"

    sizes = {
        "bundle_mb": _mb(bundle.stat().st_size),
        "bot_binary_mb": _bot_binary_size_mb(bot),
        "linux_amd64_mb": _bot_binary_size_mb(
            bot.with_name("chatbot-linux-amd64")
        ),
        "linux_arm64_mb": _bot_binary_size_mb(
            bot.with_name("chatbot-linux-arm64")
        ),
        "darwin_arm64_mb": _bot_binary_size_mb(
            bot.with_name("chatbot-darwin-arm64")
        ),
        "docker_image_mb": docker_image_size_mb(),
    }
    generated = (clock or _utc_now)()
    return {
        "schema": "studio-bench/1",
        "generated_at": generated,
        "host": platform.node() or "localhost",
        "environment": f"{platform.platform()}, {os.cpu_count() or '?'} CPUs, {go_version()}",
        "bundle": str(bundle),
        "bundle_version": str(manifest["bundle"]["version"]),
        "chat_bundle": str(chat_bundle),
        "chat_bundle_chunks": len(chat_reader.chunks),
        "retrieval": retrieval,
        "chat": chat,
        "runtime": runtime,
        "sizes": sizes,
        "targets": TARGETS,
        "checks": {
            "retrieval_p95_ms": _status(
                (retrieval.get("latency_ms") or {}).get("p95_ms"),
                TARGETS["retrieval_p95_ms"],
            ),
            "chat_p95_ms": _status(
                (chat.get("latency_ms") or {}).get("p95_ms"),
                TARGETS["chat_p95_ms"],
            ),
            "cold_start_s": _status(
                runtime.get("cold_start_s"), TARGETS["cold_start_s"]
            ),
            "idle_rss_mb": _status(
                runtime.get("idle_rss_mb"), TARGETS["idle_rss_mb"]
            ),
            "image_mb": _status(
                sizes.get("docker_image_mb"), TARGETS["image_mb"]
            ),
            "concurrency": _status(
                chat.get("concurrency"), TARGETS["concurrency"], at_most=False
            ),
            "errors": _status(chat.get("errors"), 0),
        },
    }


def _utc_now() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="run runtime budgets and write docs/bench.md"
    )
    parser.add_argument("--bundle", default="build/bench/kb10k.reab")
    parser.add_argument(
        "--chat-bundle",
        default="build/bundle.reab",
        help="small bundle used for the concurrency run (overhead, not retrieval)",
    )
    parser.add_argument("--bot", default="build/chatbot")
    parser.add_argument("--bench", default="build/bench/benchbot")
    parser.add_argument("--out", default="docs/bench.md")
    parser.add_argument("--json-out", default="build/bench/report.json")
    parser.add_argument("--queries", type=int, default=500)
    parser.add_argument("--warmup", type=int, default=50)
    parser.add_argument("--concurrency", type=int, default=200)
    parser.add_argument("--turns", type=int, default=3)
    parser.add_argument(
        "--strict",
        action="store_true",
        help="exit 1 when a runtime budget is missed",
    )
    args = parser.parse_args(argv)

    bundle = Path(args.bundle)
    chat_bundle = Path(args.chat_bundle)
    bot = resolve_binary(args.bot)
    bench = resolve_binary(args.bench)
    if not bundle.is_file():
        print(
            f"bench bundle not found: {bundle} (run `make bench-data` first)",
            file=sys.stderr,
        )
        return 2
    if not chat_bundle.is_file():
        print(
            f"chat bundle not found: {chat_bundle} (run `make bundle` first)",
            file=sys.stderr,
        )
        return 2
    out_dir = Path(args.json_out).parent
    out_dir.mkdir(parents=True, exist_ok=True)

    try:
        report = collect_report(
            bundle=bundle,
            chat_bundle=chat_bundle,
            bot=bot,
            bench=bench,
            out_dir=out_dir,
            queries=args.queries,
            warmup=args.warmup,
            concurrency=args.concurrency,
            turns=args.turns,
        )
    except (RuntimeError, FileNotFoundError, ValueError, OSError) as exc:
        print(f"bench: {exc}", file=sys.stderr)
        return 2

    Path(args.json_out).write_text(
        json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
        encoding="utf-8",
    )
    out = Path(args.out)
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(render_markdown(report), encoding="utf-8")

    retrieval = report["retrieval"]["latency_ms"]
    chat = report["chat"]
    runtime = report["runtime"]
    print(
        f"retrieval p95 {retrieval['p95_ms']:.2f} ms  "
        f"chat p95 {chat['latency_ms']['p95_ms']:.2f} ms  "
        f"cold start {runtime.get('cold_start_s')} s  "
        f"idle RSS {runtime.get('idle_rss_mb')} MB  "
        f"errors {chat['errors']}"
    )
    print(f"wrote {out} and {args.json_out}")
    missed = [name for name, status in report["checks"].items() if status == "MISS"]
    if missed:
        print(f"budget missed: {', '.join(missed)}", file=sys.stderr)
        if args.strict:
            return 1
    return 0


if __name__ == "__main__":  # pragma: no cover
    raise SystemExit(main())
