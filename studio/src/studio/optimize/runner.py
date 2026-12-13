"""Evaluate one candidate bundle against one split.

`LiveTrialEvaluator` is the production path: start the bot on the candidate
bundle, speak the public `/chat` protocol, and return the same `EvalReport` the
`studio eval` command produces. Tests inject their own evaluator, which keeps
the optimizer loop deterministic and offline.
"""

from __future__ import annotations

from dataclasses import dataclass
from pathlib import Path
from typing import Sequence

from qgen.models import QGenItem
from qgen.source import chunks_from_bundle

from studio.bundle import BundleReader
from studio.config import StudioConfig
from studio.eval import EvalOptions, EvalReport, HTTPBotClient, Judge, evaluate_items
from studio.optimize.bot import BotProcess


class TrialEvaluator:
    """Structural protocol: `evaluate(bundle, items, split=...) -> EvalReport`."""

    def evaluate(
        self,
        bundle_path: str | Path,
        items: Sequence[QGenItem],
        *,
        split: str,
    ) -> EvalReport:  # pragma: no cover - protocol
        raise NotImplementedError


@dataclass(slots=True)
class LiveTrialEvaluator:
    cfg: StudioConfig
    judge: Judge | None = None
    stream: bool = False
    user_prefix: str = "optimize"
    startup_timeout_s: float = 20.0

    def evaluate(
        self,
        bundle_path: str | Path,
        items: Sequence[QGenItem],
        *,
        split: str,
    ) -> EvalReport:
        path = Path(bundle_path)
        reader = BundleReader(path)
        errors = reader.verify_checksums()
        if errors:
            raise ValueError(f"candidate bundle {path} is corrupt: {errors[0]}")
        manifest = reader.manifest
        chunks = chunks_from_bundle(reader)
        top_k = int(
            (manifest.get("retrieval") or {}).get("top_k") or self.cfg.eval.top_k
        )
        log_path = path.parent / f"bot-{split}.log"
        with BotProcess(
            binary=self.cfg.bot.binary,
            bundle=path,
            port=self.cfg.bot.port,
            env=self.cfg.bot.env,
            startup_timeout_s=self.startup_timeout_s,
            log_path=log_path,
        ) as base_url:
            client = HTTPBotClient(
                base_url, timeout_s=self.cfg.eval.request_timeout_s, stream=self.stream
            )
            options = EvalOptions(
                top_k=top_k,
                concurrency=self.cfg.eval.concurrency,
                stream=self.stream,
                judge=self.judge is not None,
                user_prefix=f"{self.user_prefix}-{split}",
                pricing_input_per_1m=self.cfg.models.pricing_input_per_1m_usd,
                pricing_output_per_1m=self.cfg.models.pricing_output_per_1m_usd,
            )
            report = evaluate_items(
                items,
                client=client,
                options=options,
                chunks=chunks,
                judge=self.judge,
                meta={
                    "bot_url": base_url,
                    "split": split,
                    "bundle": str(path),
                    "bundle_version": str(manifest["bundle"]["version"]),
                    "build_id": str(manifest["bundle"]["build_id"]),
                },
            )
        return report


__all__ = ["LiveTrialEvaluator", "TrialEvaluator"]
