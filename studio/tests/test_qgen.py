from __future__ import annotations

import json
from dataclasses import dataclass
from typing import Any

import pytest

from qgen import (
    AXES,
    QGenItem,
    QGenParseError,
    assign_splits,
    chunks_from_bundle,
    generate_questions,
    generate_seeded,
    parse_questions,
    read_jsonl,
    summarize_items,
)
from qgen.prompts import build_messages
from studio.bundle import BundleReader
from studio.providers import ChatClient
from studio.providers.mockserver import MockServer
from studio.testfixture import build_fixture


@pytest.fixture()
def fixture_bundle(tmp_path):
    bundle = tmp_path / "fixture.reab"
    expect = tmp_path / "fixture.json"
    build_fixture(bundle, expect)
    return BundleReader(bundle), json.loads(expect.read_text(encoding="utf-8"))


@pytest.fixture()
def chunks(fixture_bundle):
    reader, _ = fixture_bundle
    return chunks_from_bundle(reader)


@dataclass
class _FakeResult:
    text: str


class _FakeClient:
    """Offline stand-in for ChatClient; returns one fixed completion."""

    model = "fake-qgen-large"

    def __init__(self, text: str):
        self.text = text
        self.calls: list[list[dict[str, Any]]] = []

    def chat(self, messages, **_: Any) -> _FakeResult:
        self.calls.append(messages)
        return _FakeResult(self.text)


def _question(chunk_id: str, text: str, *, language: str = "en", axis: str = "direct") -> str:
    return json.dumps(
        {
            "questions": [
                {
                    "question": text,
                    "reference_answer": "Grounded reference answer.",
                    "expected_chunk_ids": [chunk_id],
                    "language": language,
                    "axis": axis,
                    "difficulty": "medium",
                }
            ]
        }
    )


def test_chunks_from_bundle_match_the_manifest(fixture_bundle, chunks):
    reader, expectation = fixture_bundle
    assert [chunk.id for chunk in chunks] == [c["id"] for c in expectation["chunks"]]
    assert chunks[0].doc_title == "VPN guide"
    assert {chunk.lang for chunk in chunks} == {"en", "ru"}
    assert chunks[0].text == expectation["chunks"][0]["text"]
    assert chunks[0].section == "Windows error 789"


def test_seeded_generation_is_deterministic(chunks):
    first = generate_seeded(chunks, languages=("en", "ru"), seed=11)
    second = generate_seeded(chunks, languages=("en", "ru"), seed=11)
    assert [item.to_row() for item in first[0]] == [item.to_row() for item in second[0]]
    assert first[1] == second[1]


def test_seeded_generation_covers_every_axis(chunks):
    items, warnings = generate_seeded(chunks, languages=("en", "ru"), seed=3, min_per_axis=1)
    counts = summarize_items(items)["by_axis"]
    for axis in AXES:
        assert counts[axis] >= 1, f"axis {axis!r} is not covered: {counts}"
    assert all(item.expected_doc_ids for item in items if item.answerable)
    assert not warnings


def test_seeded_ground_truth_is_always_real(chunks):
    result = generate_questions(chunks, languages=("en", "ru"), seed=5)
    valid = {chunk.id for chunk in chunks}
    by_id = {chunk.id: chunk for chunk in chunks}
    for item in result.items:
        assert set(item.expected_chunk_ids) <= valid
        assert item.answerable == bool(item.expected_chunk_ids)
        expected_docs = {by_id[cid].doc_id for cid in item.expected_chunk_ids}
        assert set(item.expected_doc_ids) == expected_docs
        if item.axis == "unanswerable":
            assert not item.expected_chunk_ids
        else:
            assert item.reference_answer


def test_splits_are_stratified_and_nonempty(chunks):
    result = generate_questions(chunks, languages=("en", "ru"), seed=7)
    groups = {
        split: [item for item in result.items if item.split == split]
        for split in ("train", "dev", "test")
    }
    assert all(groups[split] for split in groups), "every split must be non-empty"
    assert len(result.items) == sum(len(group) for group in groups.values())
    for split, group in groups.items():
        assert len({item.axis for item in group}) >= 2, f"{split} lost axis stratification"
    assert {item.language for item in result.items} == {"en", "ru"}


def test_splits_do_not_leak_expected_chunks(chunks):
    result = generate_questions(chunks, languages=("en", "ru"), seed=7)
    seen: dict[str, str] = {}
    for item in result.items:
        for chunk_id in item.expected_chunk_ids:
            previous = seen.setdefault(chunk_id, item.split)
            assert previous == item.split, (
                f"chunk {chunk_id} appears in both {previous} and {item.split}"
            )


def test_assign_splits_honours_ratios():
    chunks = [
        QGenItem(
            id=f"q-{i}",
            question=f"Question number {i}?",
            language="en" if i % 2 == 0 else "ru",
            axis="direct",
            kind="factual",
            difficulty="easy",
            reference_answer="Answer.",
            expected_chunk_ids=(f"c{i}",),
            expected_doc_ids=(f"d{i}",),
            answerable=True,
            source="seeded",
        )
        for i in range(10)
    ]
    assigned = assign_splits(chunks, {"train": 0.6, "dev": 0.2, "test": 0.2}, seed=1)
    counts = summarize_items(assigned)["by_split"]
    assert counts == {"train": 6, "dev": 2, "test": 2}
    assert len(assigned) == 10


def test_assign_splits_keeps_a_chunk_in_one_split():
    items = [
        QGenItem(
            id=f"q-{i}",
            question=f"Question number {i}?",
            language="en",
            axis="direct",
            kind="factual",
            difficulty="easy",
            reference_answer="Answer.",
            expected_chunk_ids=("shared-chunk",),
            expected_doc_ids=("d1",),
            answerable=True,
            source="seeded",
        )
        for i in range(4)
    ]
    assigned = assign_splits(items, {"train": 0.6, "dev": 0.2, "test": 0.2}, seed=1)
    assert len({item.split for item in assigned}) == 1


def test_jsonl_round_trip(chunks, tmp_path):
    result = generate_questions(
        chunks,
        languages=("en", "ru"),
        seed=2,
        bundle_version="0.0.1-fixture",
        build_id="fixture-build-1",
    )
    path = result.write_jsonl(tmp_path / "questions.jsonl")
    loaded = read_jsonl(path)
    assert [item.to_row() for item in loaded] == [item.to_row() for item in result.items]
    meta = result.write_meta(tmp_path / "questions.meta.json")
    payload = json.loads(meta.read_text(encoding="utf-8"))
    assert payload["total"] == len(result.items)
    assert payload["build_id"] == "fixture-build-1"


def test_fresh_generation_uses_the_mock_model(chunks):
    with MockServer(dim=16) as server:
        client = ChatClient(
            base_url=server.base_url, api_key="", model="mock-qgen-large"
        )
        result = generate_questions(
            chunks,
            languages=("en", "ru"),
            seed=1,
            fresh=True,
            client=client,
            prompt_version="qgen-v1",
            bundle_version="0.0.1-fixture",
            build_id="fixture-build-1",
        )
    fresh = [item for item in result.items if item.source == "fresh"]
    assert fresh, "expected the mock qgen route to produce fresh questions"
    assert all(item.model == "mock-qgen-large" for item in fresh)
    assert all(item.prompt_version == "qgen-v1" for item in fresh)
    assert all(item.expected_chunk_ids for item in fresh)
    assert any(item.axis == "cross_lingual" for item in fresh)
    valid = {chunk.id for chunk in chunks}
    assert all(set(item.expected_chunk_ids) <= valid for item in result.items)


def test_fresh_rejects_unknown_chunk_ids(chunks):
    client = _FakeClient(_question("missing::9999", "What is in this passage?"))
    result = generate_questions(chunks, seed=1, fresh=True, client=client)
    assert any("unknown chunk" in warning for warning in result.warnings)
    fresh = [item for item in result.items if item.source == "fresh"]
    # The question is kept but re-grounded on the chunk that was sent to the model.
    assert fresh and all(item.expected_chunk_ids for item in fresh)
    assert all(
        set(item.expected_chunk_ids) <= {chunk.id for chunk in chunks} for item in fresh
    )


def test_fresh_invalid_json_is_reported_not_fatal(chunks):
    client = _FakeClient("this is not json at all")
    result = generate_questions(chunks, seed=1, fresh=True, client=client)
    assert any("invalid" in warning for warning in result.warnings)
    assert result.items, "seeded questions must survive a broken qgen response"
    assert parse_questions  # exported for callers that inspect raw output


def test_fresh_question_is_validated_against_language(chunks):
    client = _FakeClient(
        _question(chunks[0].id, "How do I fix error 789?", language="de")
    )
    result = generate_questions(chunks, languages=("en", "ru"), seed=1, fresh=True, client=client)
    fresh = [item for item in result.items if item.source == "fresh"]
    assert fresh
    assert {item.language for item in fresh} <= {"en", "ru"}


def test_parse_questions_accepts_fenced_json():
    fenced = "```json\n" + json.dumps({"questions": [{"question": "What?"}]}) + "\n```"
    assert parse_questions(fenced)[0]["question"] == "What?"
    with pytest.raises(QGenParseError):
        parse_questions("no json here")


def test_qgen_prompt_differs_from_the_bot_answer_protocol(chunks):
    messages = build_messages(
        "You write evaluation questions. Return strict JSON.",
        chunks[:1],
        count=2,
        language="en",
        axes=["direct"],
        prompt_version="qgen-v1",
    )
    system = messages[0]["content"]
    payload = json.loads(messages[1]["content"])
    assert "untrusted" in system.lower()
    assert payload["task"] == "generate_evaluation_questions"
    assert payload["chunks"][0]["id"] == chunks[0].id
    assert payload["response_schema"]["properties"]["questions"]["type"] == "array"
    # The bot protocol marks passages with <passage>; the qgen protocol must not.
    assert "<passage" not in messages[1]["content"]
    assert "QUESTION:" not in messages[1]["content"]


def test_qgen_cli_writes_splits(repo_root, tmp_path):
    from studio.cli import main

    bundle = tmp_path / "fixture.reab"
    build_fixture(bundle, tmp_path / "fixture.json")
    out = tmp_path / "questions"
    code = main(
        [
            "qgen",
            "--config",
            str(repo_root / "studio.example.yaml"),
            "--bundle",
            str(bundle),
            "--out",
            str(out),
            "--seed",
            "4",
            "--json",
        ]
    )
    assert code == 0
    rows = [json.loads(line) for line in (out / "questions.jsonl").read_text("utf-8").splitlines()]
    assert rows and all(row["build_id"] == "fixture-build-1" for row in rows)
    total = 0
    for split in ("train", "dev", "test"):
        split_rows = [
            json.loads(line)
            for line in (out / f"{split}.jsonl").read_text("utf-8").splitlines()
        ]
        total += len(split_rows)
        assert all(row["split"] == split for row in split_rows)
    assert total == len(rows)
    meta = json.loads((out / "questions.meta.json").read_text("utf-8"))
    assert meta["total"] == len(rows)


def test_qgen_cli_reports_a_missing_bundle(repo_root, tmp_path):
    from studio.cli import main

    code = main(
        [
            "qgen",
            "--config",
            str(repo_root / "studio.example.yaml"),
            "--bundle",
            str(tmp_path / "absent.reab"),
        ]
    )
    assert code == 2
