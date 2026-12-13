"""Bundle version helpers shared by the optimizer and the publish command.

`bundle.version` is the user-facing semver described in `docs/bundle-spec.md` §4.
Every published bundle and every accepted optimizer run bumps it, so the bump
rule lives in one place instead of being duplicated in each command.
"""

from __future__ import annotations

import re

_SEMVER = re.compile(
    r"^(?P<major>0|[1-9]\d*)\.(?P<minor>0|[1-9]\d*)\.(?P<patch>0|[1-9]\d*)"
    r"(?P<suffix>[-+][0-9A-Za-z.-]+)?$"
)


def is_semver(version: str) -> bool:
    return bool(_SEMVER.match((version or "").strip()))


def check_version(version: str) -> str:
    """Return a stripped version or raise `ValueError` when it is empty."""
    text = str(version or "").strip()
    if not text:
        raise ValueError("bundle version must not be empty")
    return text


def bump_patch(version: str) -> str:
    """Bump the semver patch component, keeping any pre-release suffix.

    Raises `ValueError` for non-semver input so callers can tell the user to
    pass an explicit `--version` instead of silently inventing a scheme.
    """
    text = check_version(version)
    match = _SEMVER.match(text)
    if not match:
        raise ValueError(
            f"bundle version {text!r} is not semver; pass an explicit --version"
        )
    return (
        f"{match['major']}.{match['minor']}.{int(match['patch']) + 1}"
        f"{match['suffix'] or ''}"
    )


__all__ = ["bump_patch", "check_version", "is_semver"]
