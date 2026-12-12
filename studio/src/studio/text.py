"""Shared text normalisation, language detection, and tokenisation.

The byte-for-byte behaviour of this module is part of the bundle contract:
Studio builds the BM25 index with it, and the Go runtime must produce identical
tokens at query time. Keep `bot/internal/text` in lockstep and let the shared
fixture `examples/fixtures/tokenizer_cases.jsonl` fail loudly on drift.
"""

from __future__ import annotations

import unicodedata

# Ordered longest-first; applied at most once per token.
EN_SUFFIXES = (
    "ations",
    "ation",
    "ings",
    "ing",
    "ers",
    "er",
    "ed",
    "es",
    "s",
    "ly",
    "ment",
    "ness",
)
RU_SUFFIXES = (
    "иями",
    "ями",
    "ами",
    "ого",
    "его",
    "ими",
    "ыми",
    "ой",
    "ей",
    "ах",
    "ях",
    "ов",
    "ев",
    "ий",
    "ый",
    "ые",
    "ие",
    "ая",
    "яя",
    "ое",
    "ее",
    "ы",
    "и",
    "а",
    "я",
    "о",
    "е",
    "у",
    "ю",
    "ь",
)
_EN_BY_LEN = tuple(sorted(EN_SUFFIXES, key=len, reverse=True))
_RU_BY_LEN = tuple(sorted(RU_SUFFIXES, key=len, reverse=True))

MIN_STEM_LEN = 5


def _is_cyrillic(ch: str) -> bool:
    return "\u0400" <= ch <= "\u04FF"


def _is_letter(ch: str) -> bool:
    return ch.isalpha()


def is_cyrillic_token(token: str) -> bool:
    return any(_is_cyrillic(ch) for ch in token)


def stem(token: str) -> str:
    """One-pass, script-aware suffix trim shared with Go."""
    if len(token) < MIN_STEM_LEN:
        return token
    suffixes = _RU_BY_LEN if is_cyrillic_token(token) else _EN_BY_LEN
    for suffix in suffixes:
        if len(token) > len(suffix) and token.endswith(suffix):
            stemmed = token[: -len(suffix)]
            return stemmed if stemmed else token
    return token


def tokenize(text: str) -> list[str]:
    """Lowercase, split on non-alphanumerics, drop 1-char non-digits, stem."""
    if not text:
        return []
    tokens: list[str] = []
    buf: list[str] = []
    for ch in text.lower():
        if ch.isalnum():
            buf.append(ch)
            continue
        if buf:
            tokens.append("".join(buf))
            buf = []
    if buf:
        tokens.append("".join(buf))

    out: list[str] = []
    for tok in tokens:
        if len(tok) == 1 and not tok.isdigit():
            continue
        out.append(stem(tok))
    return out


def token_count(text: str) -> int:
    return len(tokenize(text))


def detect_language(text: str, default: str = "en") -> str:
    """Return 'ru' or 'en' using the shared 20% Cyrillic rule."""
    cyr = 0
    lat = 0
    for ch in text:
        if _is_letter(ch):
            if _is_cyrillic(ch):
                cyr += 1
            else:
                lat += 1
    total = cyr + lat
    if total == 0:
        return default
    return "ru" if (cyr / total) >= 0.2 else "en"


def script_language(text: str) -> str:
    """Document language tag: ru/en for these scripts, otherwise 'und'."""
    cyr = 0
    lat = 0
    for ch in text:
        if _is_letter(ch):
            if _is_cyrillic(ch):
                cyr += 1
            else:
                lat += 1
    if cyr == 0 and lat == 0:
        return "und"
    if cyr >= lat:
        return "ru"
    return "en"


def cache_key(text: str) -> str:
    """Exact-cache key: lowercase + collapsed whitespace, unstemmed."""
    return " ".join(text.lower().split())


def strip_accents(text: str) -> str:
    """Diagnostics only; not used on the retrieval path."""
    return "".join(
        ch
        for ch in unicodedata.normalize("NFKD", text)
        if not unicodedata.combining(ch)
    )
