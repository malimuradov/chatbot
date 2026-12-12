from __future__ import annotations

import json

from studio.text import (
    cache_key,
    detect_language,
    script_language,
    stem,
    token_count,
    tokenize,
)


def test_tokenizer_matches_shared_fixture(repo_root):
    path = repo_root / "examples" / "fixtures" / "tokenizer_cases.jsonl"
    cases = [json.loads(line) for line in path.read_text(encoding="utf-8").splitlines() if line]
    assert len(cases) >= 20, "tokenizer fixture looks truncated"
    for case in cases:
        assert tokenize(case["text"]) == case["tokens"], case["text"]
        assert detect_language(case["text"]) == case["lang"], case["text"]


def test_stem_trims_one_suffix_per_script():
    assert stem("vpn") == "vpn"
    assert stem("connections") == "connection"
    assert stem("подключение") == "подключен"
    assert stem("ошибка") == "ошибк"
    assert stem("сбросить") == "сбросит"


def test_tokenize_lowercases_and_drops_single_letters():
    assert tokenize("VPN — Error 789, OK?") == ["vpn", "error", "789", "ok"]
    assert tokenize("") == []
    assert tokenize("!!!") == []


def test_language_detection_rule():
    assert detect_language("How do I connect to the VPN?") == "en"
    assert detect_language("Как подключиться к VPN?") == "ru"
    assert detect_language("VPN 789", default="ru") == "en"
    assert detect_language("", default="ru") == "ru"
    assert detect_language("ok ВПН") == "ru"


def test_script_language_tags_documents():
    assert script_language("plain english") == "en"
    assert script_language("русский текст") == "ru"
    assert script_language("12345") == "und"


def test_cache_key_is_unstemmed_and_collapsed():
    assert cache_key("  How   do I RESET? ") == "how do i reset?"
    assert token_count("one two three") == 3
