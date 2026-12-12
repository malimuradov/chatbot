from __future__ import annotations

import yaml

import pytest

from studio.flows import FlowError, compile_flow, load_flows

BASE_FLOW = {
    "id": "vpn-connect",
    "version": 1,
    "status": "approved",
    "reviewed": True,
    "title": {"en": "VPN connection", "ru": "Подключение VPN"},
    "description": {"en": "Help with VPN", "ru": "Помощь с VPN"},
    "start": "intro",
    "triggers": {
        "keywords": {"en": ["vpn"], "ru": ["впн"]},
        "phrases": {"en": ["vpn not working"], "ru": ["не работает vpn"]},
        "embedding_query": {"en": "fix vpn", "ru": "исправить vpn"},
    },
    "nodes": [
        {"id": "intro", "type": "info", "text": {"en": "Hi", "ru": "Привет"}, "next": "choice"},
        {
            "id": "choice",
            "type": "question",
            "text": {"en": "Device?", "ru": "Устройство?"},
            "options": [
                {"id": "win", "label": {"en": "Windows", "ru": "Windows"}, "next": "fix"},
                {"id": "other", "label": {"en": "Other", "ru": "Другое"}, "next": "handoff"},
            ],
        },
        {
            "id": "fix",
            "type": "answer",
            "text": {"en": "Use IKEv2", "ru": "Используйте IKEv2"},
            "sources": ["vpn-troubleshooting"],
            "next": "handoff",
        },
        {
            "id": "lookup",
            "type": "kb_lookup",
            "text": {"en": "Searching", "ru": "Ищу"},
            "query": {"en": "vpn errors", "ru": "ошибки vpn"},
            "next": "handoff",
        },
        {
            "id": "handoff",
            "type": "handoff",
            "text": {"en": "Passing on", "ru": "Передаю"},
            "reason": "vpn_failed",
        },
    ],
}


def test_compile_flow_keeps_localization_and_links():
    flow = compile_flow(BASE_FLOW, ("en", "ru"), "en", "test")
    assert flow["id"] == "vpn-connect"
    assert flow["start"] == "intro"
    assert [n["id"] for n in flow["nodes"]] == ["intro", "choice", "fix", "lookup", "handoff"]
    question = flow["nodes"][1]
    assert question["free_text"] == "kb"
    assert question["allow_back"] is True
    assert question["options"][1]["label"]["ru"] == "Другое"
    assert flow["nodes"][3]["query"]["ru"] == "ошибки vpn"
    assert flow["triggers"]["keywords"]["ru"] == ["впн"]


def test_localized_text_falls_back_to_default_language():
    raw = dict(BASE_FLOW)
    raw["nodes"] = [{"id": "intro", "type": "end", "text": {"en": "Bye"}}]
    raw["start"] = "intro"
    flow = compile_flow(raw, ("en", "ru"), "en", "test")
    assert flow["nodes"][0]["text"] == {"en": "Bye", "ru": "Bye"}


def test_missing_option_id_is_rejected():
    raw = dict(BASE_FLOW)
    raw["nodes"] = [
        {
            "id": "intro",
            "type": "question",
            "text": {"en": "Q"},
            "options": [{"label": {"en": "A"}, "next": "intro"}],
        }
    ]
    with pytest.raises(FlowError, match="id is required"):
        compile_flow(raw, ("en",), "en", "test")


def test_unknown_targets_are_rejected():
    raw = dict(BASE_FLOW)
    raw["nodes"] = [{"id": "intro", "type": "info", "text": {"en": "Hi"}, "next": "nope"}]
    with pytest.raises(FlowError, match="unknown node"):
        compile_flow(raw, ("en",), "en", "test")


def test_bad_node_type_is_rejected():
    raw = dict(BASE_FLOW)
    raw["nodes"] = [{"id": "intro", "type": "redirect", "text": {"en": "Hi"}}]
    with pytest.raises(FlowError, match="type must be one of"):
        compile_flow(raw, ("en",), "en", "test")


def test_duplicate_flow_ids_are_rejected(tmp_path):
    (tmp_path / "a.yaml").write_text(yaml.safe_dump(BASE_FLOW, allow_unicode=True), encoding="utf-8")
    (tmp_path / "b.yaml").write_text(yaml.safe_dump(BASE_FLOW, allow_unicode=True), encoding="utf-8")
    with pytest.raises(FlowError, match="duplicate flow id"):
        load_flows(tmp_path, ("en", "ru"), "en")


def test_drafts_are_never_published(tmp_path):
    draft = dict(BASE_FLOW, status="draft", reviewed=False)
    (tmp_path / "draft.yaml").write_text(yaml.safe_dump(draft, allow_unicode=True), encoding="utf-8")
    result = load_flows(tmp_path, ("en", "ru"), "en", require_reviewed=True)
    assert result.flows == []
    assert any("drafts never auto-publish" in w for w in result.warnings)

    # Explicit opt-out is only for local experiments, not a publishing path.
    result = load_flows(tmp_path, ("en", "ru"), "en", require_reviewed=False)
    assert len(result.flows) == 1


def test_sample_flows_are_reviewed(repo_root):
    result = load_flows(repo_root / "examples" / "flows", ("en", "ru"), "en")
    assert {f["id"] for f in result.flows} == {"vpn-connect", "password-reset"}
    assert result.warnings == []
    for flow in result.flows:
        for node in flow["nodes"]:
            assert node["type"] in {"info", "answer", "question", "kb_lookup", "handoff", "end"}
            assert set(node["text"]) == {"en", "ru"}
