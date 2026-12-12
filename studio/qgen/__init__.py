"""Question generator for evaluation (separate module, separate model/prompt).

Public surface:

- `Chunk` / `QGenItem` / `QGenResult` — stable records and JSONL contract.
- `generate_questions` — seeded + optional fresh generation, dedupe, splits.
- `generate_seeded` / `generate_fresh` — individual stages for tests and tools.
- `read_jsonl` / `write_jsonl` — the evaluator/optimizer input format.

This package does not import the bot's answer prompt, model configuration, or
runtime code. Fresh generation is opt-in and requires an explicit chat client.
"""

from __future__ import annotations

from qgen.generator import (
    ChatLike,
    DEFAULT_SPLITS,
    assign_splits,
    generate_fresh,
    generate_questions,
    generate_seeded,
)
from qgen.models import (
    AXES,
    AXIS_ORDER,
    SPLIT_ORDER,
    Chunk,
    QGenItem,
    QGenResult,
    summarize_items,
)
from qgen.prompts import (
    DEFAULT_SYSTEM_PROMPT,
    QGenParseError,
    build_messages,
    compose_system_prompt,
    parse_questions,
)
from qgen.serialization import read_jsonl, read_meta, write_jsonl, write_meta
from qgen.source import chunks_from_bundle, chunks_from_records

__all__ = [
    "AXES",
    "AXIS_ORDER",
    "ChatLike",
    "Chunk",
    "DEFAULT_SPLITS",
    "DEFAULT_SYSTEM_PROMPT",
    "QGenItem",
    "QGenParseError",
    "QGenResult",
    "SPLIT_ORDER",
    "assign_splits",
    "build_messages",
    "chunks_from_bundle",
    "chunks_from_records",
    "compose_system_prompt",
    "generate_fresh",
    "generate_questions",
    "generate_seeded",
    "parse_questions",
    "read_jsonl",
    "read_meta",
    "summarize_items",
    "write_jsonl",
    "write_meta",
]
