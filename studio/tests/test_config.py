from __future__ import annotations

import pytest

from studio.config import ConfigError, StudioConfig, load_config


def test_example_config_loads_and_validates(repo_root):
    cfg = load_config(repo_root / "studio.example.yaml")
    assert cfg.languages == ("en", "ru")
    assert cfg.embeddings.provider == "mock"
    assert cfg.qgen.model != cfg.models.primary.model
    assert cfg.eval.judge.model != cfg.models.primary.model
    assert cfg.qgen.prompt_version != cfg.answer.prompt_version
    assert cfg.source_path == repo_root / "studio.example.yaml"


def test_example_config_has_no_secret_values(repo_root):
    text = (repo_root / "studio.example.yaml").read_text(encoding="utf-8")
    assert "sk-" not in text
    assert "Bearer " not in text
    cfg = load_config(repo_root / "studio.example.yaml")
    assert not hasattr(cfg.models.primary, "api_key")
    assert cfg.models.primary.api_key_env == "LLM_API_KEY"


def test_qgen_model_must_differ_from_bot(studio_config):
    studio_config.qgen.model = studio_config.models.primary.model
    with pytest.raises(ConfigError, match="qgen.model must differ"):
        studio_config.validate()


def test_judge_model_must_differ_from_bot(studio_config):
    studio_config.eval.judge.model = studio_config.models.fallback.model
    with pytest.raises(ConfigError, match="eval.judge.model must differ"):
        studio_config.validate()


def test_judge_prompt_version_must_differ_from_bot(studio_config):
    studio_config.eval.judge.prompt_version = studio_config.answer.prompt_version
    with pytest.raises(ConfigError, match="eval.judge.prompt_version must differ"):
        studio_config.validate()


def test_eval_limits_must_be_positive(studio_config):
    studio_config.eval.concurrency = 0
    with pytest.raises(ConfigError, match="eval.concurrency"):
        studio_config.validate()
    studio_config.eval.concurrency = 4
    studio_config.eval.top_k = 0
    with pytest.raises(ConfigError, match="eval.top_k"):
        studio_config.validate()
    studio_config.eval.top_k = 6
    studio_config.eval.request_timeout_s = 0
    with pytest.raises(ConfigError, match="eval.request_timeout_s"):
        studio_config.validate()


def test_qgen_prompt_version_must_differ(studio_config):
    studio_config.qgen.prompt_version = studio_config.answer.prompt_version
    with pytest.raises(ConfigError, match="qgen.prompt_version must differ"):
        studio_config.validate()


def test_splits_must_sum_to_one(studio_config):
    studio_config.qgen.splits = {"train": 0.5, "dev": 0.2, "test": 0.2}
    with pytest.raises(ConfigError, match="sum to 1.0"):
        studio_config.validate()


def test_unsupported_language_rejected(studio_config):
    studio_config.languages = ("en", "de")
    with pytest.raises(ConfigError, match="unsupported language"):
        studio_config.validate()


def test_candidate_k_must_cover_top_k(studio_config):
    studio_config.retrieval.top_k = 10
    studio_config.retrieval.candidate_k = 5
    with pytest.raises(ConfigError, match="candidate_k"):
        studio_config.validate()


def test_env_overrides_are_applied(repo_root):
    cfg = load_config(
        repo_root / "studio.example.yaml",
        env={
            "STUDIO_QGEN_MODEL": "env-qgen",
            "STUDIO_JUDGE_MODEL": "env-judge",
            "STUDIO_MAX_SPEND_USD": "1.25",
            "BOT_HTTP_ADDR": ":19090",
        },
    )
    assert cfg.qgen.model == "env-qgen"
    assert cfg.eval.judge.model == "env-judge"
    assert cfg.optimize.max_spend_usd == 1.25
    assert cfg.bot.port == 19090


def test_bad_spend_override_is_a_config_error(repo_root):
    with pytest.raises(ConfigError, match="STUDIO_MAX_SPEND_USD"):
        load_config(repo_root / "studio.example.yaml", env={"STUDIO_MAX_SPEND_USD": "lots"})


def test_defaults_are_offline_and_non_secret():
    cfg = StudioConfig()
    assert cfg.embeddings.provider == "mock"
    assert cfg.bundle.out == "build/bundle.reab"
    assert cfg.optimize.max_spend_usd >= 0
