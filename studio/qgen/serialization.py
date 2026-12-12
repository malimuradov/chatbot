"""JSONL/meta persistence for generated questions (the M6/M7 input contract)."""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any, Iterable, Mapping

from qgen.models import QGenItem, QGenResult


def write_jsonl(path: str | Path, items: Iterable[QGenItem]) -> Path:
    target = Path(path)
    target.parent.mkdir(parents=True, exist_ok=True)
    rows = [item.to_row() for item in items]
    lines = [
        json.dumps(row, ensure_ascii=False, sort_keys=True, allow_nan=False)
        for row in rows
    ]
    target.write_text("\n".join(lines) + ("\n" if lines else ""), encoding="utf-8")
    return target


def read_jsonl(path: str | Path) -> list[QGenItem]:
    source = Path(path)
    items: list[QGenItem] = []
    for number, line in enumerate(source.read_text(encoding="utf-8").splitlines(), 1):
        if not line.strip():
            continue
        try:
            row = json.loads(line)
        except json.JSONDecodeError as exc:
            raise ValueError(f"{source}:{number}: invalid JSON: {exc}") from exc
        if not isinstance(row, dict):
            raise ValueError(f"{source}:{number}: expected a JSON object")
        try:
            items.append(QGenItem.from_row(row))
        except ValueError as exc:
            raise ValueError(f"{source}:{number}: {exc}") from exc
    return items


def write_meta(
    path: str | Path,
    result: QGenResult,
    extra: Mapping[str, Any] | None = None,
) -> Path:
    target = Path(path)
    target.parent.mkdir(parents=True, exist_ok=True)
    payload = result.summary()
    if extra:
        payload.update(extra)
    target.write_text(
        json.dumps(payload, ensure_ascii=False, indent=2, sort_keys=True, allow_nan=False)
        + "\n",
        encoding="utf-8",
    )
    return target


def read_meta(path: str | Path) -> dict[str, Any]:
    source = Path(path)
    data = json.loads(source.read_text(encoding="utf-8"))
    if not isinstance(data, dict):
        raise ValueError(f"{source}: expected a JSON object")
    return data
