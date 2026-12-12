"""Question generator for evaluation (separate module, separate model/prompt).

The implementation lands in milestone M5; the package is lazy so the rest of the
toolchain does not depend on it before then.
"""

from __future__ import annotations

from typing import Any

__all__ = ["QGenItem", "QGenResult", "generate_questions"]


def __getattr__(name: str) -> Any:
    if name in __all__:
        from qgen import generator

        return getattr(generator, name)
    raise AttributeError(f"module 'qgen' has no attribute {name!r}")
