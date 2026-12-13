"""Offline M7 tests: optimizer loop, acceptance, reports, and bundle publish."""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any

import pytest

from qgen import QGenItem
from studio.bundle import BundleError, BundleReader, rewrite_bundle
from studio.cli import main
from studio.config import StudioConfig
from studio.eval import EvalReport
from studio.optimize import (
    DEFAULT_SPACE,
    PARAM_KINDS,
    Candidate,
    acceptance,
    apply_params,
    optimize,
    pareto_front,
    quality_components,
    quality_score,
    search_space,
)
from studio.optimize.params import PROMPT_VARIANTS
from studio.publish import publish_bundle
from studio.testfixture import build_fixture

FIXED_CLOCK = "2026-01-02T03:04:05Z"


# ---------------------------------------------------------------------------
# helpers
# ---------------------------------------------------------------------------


def _item(item_id: str, split: str, *, answerable: bool = True) -> QGenItem:
    return QGenItem(
        id=item_id,
        question=f"question {item_id}",
        language="en",
        axis="direct",
        kind="factual",
        difficulty="easy",
        reference_answer="reference",
        expected_chunk_ids=("vpn-guide::0000",) if answerable else (),
        expected_doc_ids=("vpn",) if answerable else (),
        answerable=answerable,
        source="seeded",
        split=split,
    )


def _aggregate(
    *,
    quality: float,
    latency_ms: float = 100.0,
    cost: float = 0.0,
    errors: int = 0,
    total: int = 3,
) -> dict[str, Any]:
    """A realistic aggregate where every quality component equals `quality`."""
    evaluated = total - errors
    answerable = max(1, evaluated - 1)
    unanswerable = max(0, evaluated - answerable)
    return {
        "total": total,
        "evaluated": evaluated,
        "errors": errors,
        "answerable": answerable,
        "unanswerable": unanswerable,
        "retrieval": {"n": answerable, "hit@k": quality},
        "answering": {
            "citation_valid_rate": quality,
            "language_ok_rate": quality,
            "refusal_ok_rate": quality if unanswerable else None,
        },
        "judge": {"n": evaluated, "pass_rate": quality},
        "latency": {"client_ms": {"n": evaluated, "p95": latency_ms}},
        "cost": {"total_usd": cost},
    }


class FakeEvaluator:
    """Deterministic stand-in for `LiveTrialEvaluator`; never starts a bot."""

    def __init__(
        self,
        *,
        quality_by_split: dict[str, float] | None = None,
        cost: float = 0.0,
        latency_ms: float = 100.0,
        errors: int = 0,
    ) -> None:
        self.quality_by_split = quality_by_split or {}
        self.cost = cost
        self.latency_ms = latency_ms
        self.errors = errors
        self.calls: list[dict[str, Any]] = []

    def evaluate(
        self, bundle_path: str | Path, items: Any, *, split: str
    ) -> EvalReport:
        reader = BundleReader(bundle_path)
        version = str(reader.manifest["bundle"]["version"])
        if "+trial." in version:
            trial_index = int(version.rsplit(".", 1)[1])
        else:
            trial_index = 0
        self.calls.append(
            {
                "bundle": Path(bundle_path),
                "split": split,
                "items": list(items),
                "version": version,
            }
        )
        quality = self.quality_by_split.get(
            split, round(0.5 + 0.05 * trial_index, 6)
        )
        return EvalReport(
            rows=[],
            aggregate=_aggregate(
                quality=quality,
                latency_ms=self.latency_ms,
                cost=self.cost,
                errors=self.errors,
                total=len(items),
            ),
            calibration=None,
            meta={"split": split, "bundle_version": version},
            warnings=[],
        )


@pytest.fixture(autouse=True)
def _no_embedding_cache(monkeypatch):
    monkeypatch.setenv("STUDIO_EMBEDDINGS_CACHE", "0")


@pytest.fixture()
def optimize_cfg(studio_config, tmp_path):
    studio_config.optimize.search_space = {"top_k": [4, 6, 8]}
    studio_config.optimize.max_iterations = 3
    studio_config.optimize.prompt_variants = 1
    studio_config.optimize.sampler = "random"
    studio_config.optimize.seed = 7
    studio_config.optimize.max_spend_usd = 0.0
    studio_config.optimize.quality_floor = 0.0
    studio_config.optimize.latency_budget_p95_ms = 1000.0
    studio_config.optimize.train_limit = 2
    studio_config.optimize.dev_limit = 0
    studio_config.optimize.test_limit = 0
    studio_config.optimize.study_name = "test-study"
    studio_config.optimize.out_dir = str(tmp_path / "optimize")
    return studio_config


@pytest.fixture()
def questions():
    return [
        _item("train-1", "train"),
        _item("train-2", "train"),
        _item("train-3", "train"),
        _item("dev-1", "dev"),
        _item("dev-2", "dev"),
        _item("test-1", "test"),
        _item("test-2", "test", answerable=False),
    ]


# ---------------------------------------------------------------------------
# search space + parameter mapping
# ---------------------------------------------------------------------------


def test_search_space_defaults_and_prompt_variants():
    cfg = StudioConfig()
    cfg.optimize.search_space = {}
    cfg.optimize.prompt_variants = 1
    space = search_space(cfg)
    assert set(space) == set(DEFAULT_SPACE)
    assert all(space[name] for name in space)

    cfg.optimize.search_space = {"top_k": [4]}
    cfg.optimize.prompt_variants = 2
    space = search_space(cfg)
    assert space["top_k"] == [4]
    assert space["prompt_variant"] == [0, 1]

    cfg.optimize.prompt_variants = 99
    with pytest.raises(ValueError, match="exceeds"):
        search_space(cfg)


def test_search_space_rejects_unknown_and_empty_values():
    cfg = StudioConfig()
    cfg.optimize.search_space = {"not_a_knob": [1]}
    with pytest.raises(ValueError, match="unknown optimize.search_space"):
        search_space(cfg)

    cfg.optimize.search_space = {"top_k": []}
    with pytest.raises(ValueError, match="must not be empty"):
        search_space(cfg)


def test_apply_params_maps_every_supported_knob():
    cfg = StudioConfig()
    before = {
        "top_k": cfg.retrieval.top_k,
        "strategy": cfg.retrieval.fusion.strategy,
        "temperature": cfg.answer.temperature,
        "primary_model": cfg.models.primary.model,
        "prompt_version": cfg.answer.prompt_version,
    }
    params = {
        "chunk_max_tokens": 128,
        "chunk_overlap_tokens": 16,
        "chunk_min_tokens": 8,
        "top_k": 5,
        "candidate_k": 20,
        "min_score": 0.1,
        "confidence_threshold": 0.3,
        "fusion_weight_bm25": 0.6,
        "reranker_enabled": True,
        "reranker_weight": 0.5,
        "cache_semantic_threshold": 0.9,
        "temperature": 0.1,
        "max_tokens": 300,
        "max_context_chunks": 4,
        "primary_model": "opt-primary",
        "prompt_variant": 1,
    }
    assert set(params) == set(PARAM_KINDS)
    out = apply_params(cfg, params)

    assert out.ingest.chunk.max_tokens == 128
    assert out.ingest.chunk.overlap_tokens == 16
    assert out.ingest.chunk.min_tokens == 8
    assert out.retrieval.top_k == 5
    assert out.retrieval.candidate_k == 20
    assert out.retrieval.min_score == pytest.approx(0.1)
    assert out.retrieval.confidence_threshold == pytest.approx(0.3)
    assert out.retrieval.fusion.strategy == "weighted"
    assert out.retrieval.fusion.weights == pytest.approx((0.6, 0.4))
    assert out.retrieval.reranker.enabled is True
    assert out.retrieval.reranker.weight == pytest.approx(0.5)
    assert out.cache.semantic_threshold == pytest.approx(0.9)
    assert out.answer.temperature == pytest.approx(0.1)
    assert out.answer.max_tokens == 300
    assert out.answer.max_context_chunks == 4
    assert out.models.primary.model == "opt-primary"
    assert out.answer.prompt_version == f"{cfg.answer.prompt_version}-p1"
    for lang in out.languages:
        assert out.answer.system_prompts[lang].endswith(
            PROMPT_VARIANTS[lang][1]
        )

    # Applying a candidate never mutates the base config.
    assert cfg.retrieval.top_k == before["top_k"]
    assert cfg.retrieval.fusion.strategy == before["strategy"]
    assert cfg.answer.temperature == pytest.approx(before["temperature"])
    assert cfg.models.primary.model == before["primary_model"]
    assert cfg.answer.prompt_version == before["prompt_version"]


def test_apply_params_rejects_bad_values():
    cfg = StudioConfig()
    with pytest.raises(ValueError, match="unknown optimize parameters"):
        apply_params(cfg, {"nope": 1})
    with pytest.raises(ValueError, match="must be an integer"):
        apply_params(cfg, {"top_k": "five"})
    with pytest.raises(ValueError, match="must be a boolean"):
        apply_params(cfg, {"reranker_enabled": "sometimes"})
    with pytest.raises(ValueError, match="within \\[0, 1\\]"):
        apply_params(cfg, {"fusion_weight_bm25": 1.5})
    with pytest.raises(ValueError, match="top_k must be >= 1"):
        apply_params(cfg, {"top_k": 0})
    with pytest.raises(ValueError, match="candidate_k must be >= top_k"):
        apply_params(cfg, {"top_k": 50, "candidate_k": 40})
    with pytest.raises(ValueError, match="prompt_variant must be within"):
        apply_params(cfg, {"prompt_variant": 99})
    with pytest.raises(ValueError, match="temperature"):
        apply_params(cfg, {"temperature": 5.0})
    # The normal config validation still applies: the bot model may not equal
    # the separate judge model.
    with pytest.raises(ValueError, match="judge.model must differ"):
        apply_params(cfg, {"primary_model": cfg.eval.judge.model})


# ---------------------------------------------------------------------------
# quality, acceptance, Pareto
# ---------------------------------------------------------------------------


def test_quality_score_renormalizes_over_present_components():
    full = _aggregate(quality=0.8)
    assert quality_components(full) == {
        "retrieval": 0.8,
        "judge": 0.8,
        "citation": 0.8,
        "refusal": 0.8,
        "language": 0.8,
    }
    assert quality_score(full) == pytest.approx(0.8)

    deterministic = _aggregate(quality=0.75)
    deterministic["judge"] = {"n": 0, "pass_rate": 0.0}
    assert "judge" not in quality_components(deterministic)
    assert quality_score(deterministic) == pytest.approx(0.75)

    assert quality_score({}) == 0.0
    clamped = _aggregate(quality=1.7)
    assert quality_score(clamped) == 1.0


def test_acceptance_rule_checks_quality_latency_and_errors():
    aggregate = _aggregate(quality=0.8, latency_ms=120.0, errors=0)
    ok = acceptance(aggregate, quality_floor=0.7, latency_budget_p95_ms=250.0)
    assert ok["accepted"] is True
    assert ok["quality"] == pytest.approx(0.8)
    assert ok["latency_p95_ms"] == pytest.approx(120.0)
    assert all(check["ok"] for check in ok["checks"].values())

    low_quality = acceptance(
        aggregate, quality_floor=0.9, latency_budget_p95_ms=250.0
    )
    assert low_quality["accepted"] is False
    assert low_quality["checks"]["quality"]["ok"] is False

    slow = acceptance(aggregate, quality_floor=0.7, latency_budget_p95_ms=50.0)
    assert slow["accepted"] is False
    assert slow["checks"]["latency_p95"]["ok"] is False

    broken = acceptance(
        _aggregate(quality=0.9, errors=1),
        quality_floor=0.7,
        latency_budget_p95_ms=250.0,
    )
    assert broken["accepted"] is False
    assert broken["checks"]["errors"]["ok"] is False


def test_pareto_front_keeps_tradeoffs_and_drops_failures():
    def trial(number: int, quality: float, latency: float, cost: float = 0.1):
        return Candidate(
            number=number,
            params={},
            quality=quality,
            latency_p95_ms=latency,
            cost_usd=cost,
        )

    a = trial(1, 0.9, 100.0)
    b = trial(2, 0.8, 200.0)  # dominated by a
    c = trial(3, 0.85, 50.0)  # better latency, worse quality
    d = trial(4, 0.95, 150.0, cost=0.2)  # better quality, worse cost
    failed = trial(5, 0.99, 1.0)
    failed.failed = True

    front = pareto_front([a, b, c, d, failed])
    assert [item.number for item in front] == [4, 1, 3]
    assert all(item is not failed for item in front)


# ---------------------------------------------------------------------------
# optimizer run
# ---------------------------------------------------------------------------


def test_optimize_accepts_dev_candidate_and_writes_artifacts(
    optimize_cfg, questions, tmp_path
):
    evaluator = FakeEvaluator(
        quality_by_split={"train": 0.7, "dev": 0.8, "test": 0.75}
    )
    result = optimize(
        optimize_cfg,
        questions,
        evaluator=evaluator,
        out_dir=tmp_path / "run",
        clock=lambda: FIXED_CLOCK,
    )

    assert len(result.trials) == optimize_cfg.optimize.max_iterations
    assert all(not trial.failed for trial in result.trials)
    assert result.stopped_reason == "max_iterations"
    assert result.accepted is not None
    assert result.acceptance is not None
    assert result.acceptance["accepted"] is True
    assert result.accepted_version == "0.1.1"
    assert result.test is not None

    # Train evaluations respect train_limit; dev then held-out test follow.
    splits = [call["split"] for call in evaluator.calls]
    assert splits[:3] == ["train", "train", "train"]
    assert splits[3] == "dev"
    assert splits[-1] == "test"
    assert all(call["items"] == questions[:2] for call in evaluator.calls[:3])

    base = Path(result.out_dir)
    for name in ("trials.jsonl", "report.json", "report.md", "changelog.md"):
        assert (base / name).is_file(), name
    assert (base / "trials" / "trial-000" / "bundle.reab").is_file()
    assert (base / "trials" / "trial-000" / "trial.json").is_file()
    assert (base / "trials" / "trial-000" / "eval-train" / "eval.json").is_file()
    assert (base / "eval" / "dev" / "trial-000" / "eval.json").is_file()
    assert (base / "eval" / "test" / "eval.json").is_file()
    assert (base / "accepted" / "acceptance.json").is_file()

    rows = [
        json.loads(line)
        for line in (base / "trials.jsonl").read_text(encoding="utf-8").splitlines()
        if line
    ]
    assert [row["trial"] for row in rows] == [0, 1, 2]
    assert all(row["split"] == "train" for row in rows)

    payload = json.loads((base / "report.json").read_text(encoding="utf-8"))
    assert payload["schema"] == "studio-optimize/1"
    assert payload["accepted"] is not None
    assert len(payload["trials"]) == 3
    assert payload["accepted_version"] == "0.1.1"

    changelog = (base / "changelog.md").read_text(encoding="utf-8")
    assert "0.1.1" in changelog
    assert "test-study" in changelog

    markdown = (base / "report.md").read_text(encoding="utf-8")
    assert "## Artifacts" in markdown
    assert "- trials: " in markdown
    assert "- bundle: " in markdown

    accepted_bundle = Path(result.accepted_bundle)
    assert accepted_bundle == base / "accepted" / "bundle.reab"
    published = BundleReader(accepted_bundle)
    assert published.verify_checksums() == []
    meta = published.manifest["bundle"]
    assert meta["version"] == "0.1.1"
    labels = meta["labels"]["optimize"]
    assert labels["accepted"] is True
    assert labels["study"] == "test-study"
    assert labels["base_version"] == "0.1.0"
    assert labels["trial"] == result.accepted.number
    assert labels["test"]["quality"] == pytest.approx(0.75)
    assert labels["generated_at"] == FIXED_CLOCK

    acceptance_payload = json.loads(
        (base / "accepted" / "acceptance.json").read_text(encoding="utf-8")
    )
    assert acceptance_payload["version"] == "0.1.1"
    assert acceptance_payload["trial"] == result.accepted.number
    assert acceptance_payload["verdict"]["accepted"] is True


def test_optimize_is_deterministic_for_a_seed(optimize_cfg, questions, tmp_path):
    optimize_cfg.optimize.max_iterations = 2
    first = optimize(
        optimize_cfg,
        questions,
        evaluator=FakeEvaluator(quality_by_split={"train": 0.7, "dev": 0.8}),
        out_dir=tmp_path / "first",
        clock=lambda: FIXED_CLOCK,
    )
    second = optimize(
        optimize_cfg,
        questions,
        evaluator=FakeEvaluator(quality_by_split={"train": 0.7, "dev": 0.8}),
        out_dir=tmp_path / "second",
        clock=lambda: FIXED_CLOCK,
    )
    assert [(t.number, t.params) for t in first.trials] == [
        (t.number, t.params) for t in second.trials
    ]


def test_optimize_rejects_when_dev_does_not_meet_the_floor(
    optimize_cfg, questions, tmp_path
):
    # A perfect train score must not be able to accept a candidate: only dev
    # decides, and the held-out test is never consulted on rejection.
    evaluator = FakeEvaluator(
        quality_by_split={"train": 0.95, "dev": 0.2, "test": 0.99}
    )
    optimize_cfg.optimize.quality_floor = 0.9
    result = optimize(
        optimize_cfg,
        questions,
        evaluator=evaluator,
        out_dir=tmp_path / "rejected",
        clock=lambda: FIXED_CLOCK,
    )

    assert result.accepted is None
    assert result.acceptance is not None
    assert result.acceptance["accepted"] is False
    assert result.test is None
    assert result.accepted_bundle == ""
    assert "test" not in [call["split"] for call in evaluator.calls]

    base = Path(result.out_dir)
    report = (base / "report.md").read_text(encoding="utf-8")
    assert "REJECTED" in report
    assert "none (no candidate passed)" in report
    assert "0.1.1" not in (base / "changelog.md").read_text(encoding="utf-8")


def test_optimize_stops_at_the_spend_cap(optimize_cfg, questions, tmp_path):
    optimize_cfg.optimize.max_iterations = 5
    optimize_cfg.optimize.max_spend_usd = 0.0015
    evaluator = FakeEvaluator(
        quality_by_split={"train": 0.7, "dev": 0.8}, cost=0.001
    )
    result = optimize(
        optimize_cfg,
        questions,
        evaluator=evaluator,
        out_dir=tmp_path / "capped",
        clock=lambda: FIXED_CLOCK,
    )

    assert len(result.trials) == 2
    assert result.stopped_reason == "max_spend_usd"
    assert result.spent_usd == pytest.approx(0.002)
    assert result.accepted is None


def test_optimize_requires_a_dev_split(optimize_cfg, tmp_path):
    items = [_item("train-1", "train")]
    with pytest.raises(ValueError, match="no dev-split questions"):
        optimize(
            optimize_cfg,
            items,
            evaluator=FakeEvaluator(),
            out_dir=tmp_path / "no-dev",
            clock=lambda: FIXED_CLOCK,
        )


def test_optimize_without_test_split_warns_and_skips_confirmation(
    optimize_cfg, questions, tmp_path
):
    train_only = [_item(f"train-{index}", "train") for index in range(2)]
    dev = [_item("dev-1", "dev")]
    result = optimize(
        optimize_cfg,
        train_only + dev,
        evaluator=FakeEvaluator(quality_by_split={"train": 0.7, "dev": 0.8}),
        out_dir=tmp_path / "no-test",
        clock=lambda: FIXED_CLOCK,
    )
    assert result.accepted is not None
    assert result.test is None
    assert any("no test-split questions" in warning for warning in result.warnings)


# ---------------------------------------------------------------------------
# publish + rewrite
# ---------------------------------------------------------------------------


@pytest.fixture()
def fixture_source(tmp_path):
    bundle = tmp_path / "fixture.reab"
    expect = tmp_path / "fixture.json"
    build_fixture(bundle, expect)
    return bundle


def test_publish_bumps_version_preserves_content_and_records_provenance(
    fixture_source, tmp_path
):
    source = BundleReader(fixture_source)
    out = tmp_path / "dist" / "bundle.reab"
    changelog = tmp_path / "CHANGELOG.md"

    result = publish_bundle(
        fixture_source,
        out=out,
        changelog=changelog,
        notes="release candidate",
        generated_at=FIXED_CLOCK,
    )

    assert result.previous_version == "0.0.1-fixture"
    assert result.version == "0.0.2-fixture"
    assert result.documents == 4
    assert result.chunks == 5
    assert result.flows == ["fixture-flow"]
    assert out.is_file()

    published = BundleReader(out)
    assert published.verify_checksums() == []
    meta = published.manifest["bundle"]
    assert meta["version"] == "0.0.2-fixture"
    assert meta["build_id"] != source.manifest["bundle"]["build_id"]
    labels = meta["labels"]["publish"]
    assert labels["previous_version"] == "0.0.1-fixture"
    assert labels["published_at"] == FIXED_CLOCK
    assert labels["notes"] == "release candidate"
    assert labels["source_sha256"].startswith("sha256:")

    # The source bundle is untouched; content and embeddings are identical.
    assert BundleReader(fixture_source).manifest["bundle"]["version"] == "0.0.1-fixture"
    assert published.manifest["docs"] == source.manifest["docs"]
    assert [published.chunk_text(i) for i in range(5)] == [
        source.chunk_text(i) for i in range(5)
    ]
    assert list(published.embeddings()) == list(source.embeddings())
    assert published.manifest["flows"][0]["id"] == "fixture-flow"

    provenance = json.loads(Path(result.provenance).read_text(encoding="utf-8"))
    assert provenance["schema"] == "studio-publish/1"
    assert provenance["version"] == "0.0.2-fixture"
    assert provenance["source_version"] == "0.0.1-fixture"
    assert provenance["sha256"] == result.sha256
    assert provenance["notes"] == "release candidate"

    text = changelog.read_text(encoding="utf-8")
    assert "0.0.2-fixture" in text
    assert "release candidate" in text


def test_publish_explicit_version_and_same_version_refused(fixture_source, tmp_path):
    out = tmp_path / "bundle.reab"
    first = publish_bundle(fixture_source, out=out, version="2.0.0")
    assert first.version == "2.0.0"
    with pytest.raises(BundleError, match="already published"):
        publish_bundle(out, out=tmp_path / "again.reab", version="2.0.0")


def test_publish_refuses_unaccepted_optimizer_bundle(fixture_source, tmp_path):
    unaccepted = rewrite_bundle(
        fixture_source,
        tmp_path / "unaccepted.reab",
        version="0.0.2-unaccepted",
        labels_patch={"optimize": {"accepted": False, "study": "demo"}},
    )
    with pytest.raises(BundleError, match="not accepted"):
        publish_bundle(unaccepted.path, out=tmp_path / "out.reab")


def test_publish_target_must_differ_from_source(fixture_source):
    with pytest.raises(BundleError, match="must differ"):
        publish_bundle(fixture_source, out=fixture_source)


def test_rewrite_keeps_flows_and_runtime_but_changes_version(fixture_source, tmp_path):
    artifact = rewrite_bundle(
        fixture_source,
        tmp_path / "rewritten.reab",
        version="3.4.5",
        generator="pytest rewrite",
    )
    reader = BundleReader(artifact.path)
    assert reader.verify_checksums() == []
    meta = reader.manifest["bundle"]
    assert meta["version"] == "3.4.5"
    assert meta["generator"] == "pytest rewrite"
    assert reader.manifest["flows"][0]["id"] == "fixture-flow"
    assert reader.manifest["retrieval"]["top_k"] == (
        BundleReader(fixture_source).manifest["retrieval"]["top_k"]
    )
    assert reader.manifest["answer"] == BundleReader(fixture_source).manifest["answer"]


def test_publish_cli_writes_json_summary(fixture_source, tmp_path, capsys, repo_root):
    out = tmp_path / "dist" / "bundle.reab"
    changelog = tmp_path / "CHANGELOG.md"
    code = main(
        [
            "publish",
            "--config",
            str(repo_root / "studio.example.yaml"),
            "--bundle",
            str(fixture_source),
            "--out",
            str(out),
            "--changelog",
            str(changelog),
            "--notes",
            "cli note",
            "--json",
        ]
    )
    assert code == 0
    payload = json.loads(capsys.readouterr().out)
    assert payload["schema"] == "studio-publish/1"
    assert payload["version"] == "0.0.2-fixture"
    assert out.is_file()
    assert "cli note" in changelog.read_text(encoding="utf-8")


def test_publish_cli_reports_missing_bundle(tmp_path, capsys, repo_root):
    code = main(
        [
            "publish",
            "--config",
            str(repo_root / "studio.example.yaml"),
            "--bundle",
            str(tmp_path / "missing.reab"),
            "--out",
            str(tmp_path / "out.reab"),
        ]
    )
    assert code == 2
    assert "bundle not found" in capsys.readouterr().err
