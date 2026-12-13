"""Launch the Go bot against a candidate bundle for one optimizer trial.

The optimizer never talks to a shared long-running bot: each candidate is a
different bundle (and sometimes a different runtime config), so it starts a
short-lived process with `BOT_BUNDLE_PATH`/`BOT_HTTP_ADDR` in its environment
and waits for `/healthz`. The bot binary is built by `make build`; this module
does not build it and never downloads anything.
"""

from __future__ import annotations

import os
import socket
import subprocess
import time
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from pathlib import Path


def resolve_binary(path: str | Path) -> Path:
    """Accept `build/chatbot` and `build/chatbot.exe` interchangeably."""
    candidate = Path(path)
    if candidate.is_file():
        return candidate
    alternatives = (
        [candidate.with_suffix("")]
        if candidate.suffix.lower() == ".exe"
        else [candidate.with_name(candidate.name + ".exe")]
    )
    for alternative in alternatives:
        if alternative.is_file():
            return alternative
    raise FileNotFoundError(
        f"bot binary not found: {candidate} (run `make build` first)"
    )


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


def _healthz(url: str, timeout_s: float = 0.5) -> bool:
    try:
        with urllib.request.urlopen(url, timeout=timeout_s) as response:
            return 200 <= int(response.status) < 300
    except (urllib.error.URLError, OSError):
        return False


def _tail(path: Path, limit: int = 40) -> str:
    try:
        lines = path.read_text(encoding="utf-8", errors="replace").splitlines()
    except OSError:
        return ""
    return "\n".join(lines[-limit:])


@dataclass(slots=True)
class BotProcess:
    binary: str | Path
    bundle: str | Path
    port: int = 0
    env: dict[str, str] = field(default_factory=dict)
    startup_timeout_s: float = 20.0
    log_path: Path | None = None
    # Time from spawning the child until /healthz answered (set on success).
    ready_seconds: float = field(default=0.0, init=False)
    _process: subprocess.Popen[bytes] | None = field(default=None, init=False)
    _port: int = field(default=0, init=False)

    @property
    def base_url(self) -> str:
        if not self._port:
            raise RuntimeError("BotProcess is not running")
        return f"http://127.0.0.1:{self._port}"

    @property
    def pid(self) -> int:
        if self._process is None or self._process.poll() is not None:
            raise RuntimeError("BotProcess is not running")
        return int(self._process.pid)

    def __enter__(self) -> str:
        binary = resolve_binary(self.binary)
        bundle = Path(self.bundle).resolve()
        if not bundle.is_file():
            raise FileNotFoundError(f"candidate bundle not found: {bundle}")
        self._port = self.port or free_port()
        child_env = dict(os.environ)
        child_env.update(
            {
                "BOT_BUNDLE_PATH": str(bundle),
                "BOT_HTTP_ADDR": f"127.0.0.1:{self._port}",
                "BOT_LOG_LEVEL": "warn",
            }
        )
        child_env.update({str(k): str(v) for k, v in self.env.items()})
        log = self.log_path or bundle.with_name(f"bot-{self._port}.log")
        log.parent.mkdir(parents=True, exist_ok=True)
        stream = log.open("wb")
        try:
            self._process = subprocess.Popen(
                [str(binary)],
                env=child_env,
                cwd=str(bundle.parent),
                stdin=subprocess.DEVNULL,
                stdout=stream,
                stderr=subprocess.STDOUT,
            )
        finally:
            stream.close()
        started = time.monotonic()
        deadline = started + self.startup_timeout_s
        healthz = self.base_url + "/healthz"
        while time.monotonic() < deadline:
            if self._process.poll() is not None:
                raise RuntimeError(
                    f"bot exited with code {self._process.returncode} before becoming "
                    f"ready; log: {log}\n{_tail(log)}"
                )
            if _healthz(healthz):
                self.ready_seconds = time.monotonic() - started
                return self.base_url
            time.sleep(0.1)
        self._stop()
        raise RuntimeError(
            f"bot did not become healthy within {self.startup_timeout_s:.0f}s; "
            f"log: {log}\n{_tail(log)}"
        )

    def __exit__(self, exc_type, exc, tb) -> None:
        self._stop()

    def _stop(self) -> None:
        process = self._process
        self._process = None
        if process is None or process.poll() is not None:
            return
        process.terminate()
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:  # pragma: no cover - slow shutdown
            process.kill()
            process.wait(timeout=5)


__all__ = ["BotProcess", "free_port", "resolve_binary"]
