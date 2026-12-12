"""Question axes, seeded templates, and deterministic ground-truth helpers.

The seeded generator provides broad, reproducible coverage without a model. The
fresh generator (see `qgen.generator`) adds model-written questions on the same
axes, but every question is validated against real bundle chunks before it can
become evaluation ground truth.
"""

from __future__ import annotations

import hashlib
import re
from typing import Iterable, Sequence

from qgen.models import Chunk, QGenItem

CHUNK_AXES = (
    "direct",
    "paraphrase",
    "troubleshooting",
    "how_to",
    "numeric",
    "policy",
    "cross_lingual",
    "follow_up",
)

PAIR_AXES = ("multi_chunk", "comparison")

KIND_BY_AXIS = {
    "direct": "factual",
    "paraphrase": "factual",
    "troubleshooting": "procedural",
    "how_to": "procedural",
    "numeric": "numeric",
    "policy": "policy",
    "cross_lingual": "factual",
    "multi_chunk": "synthesis",
    "comparison": "comparison",
    "follow_up": "contextual",
    "unanswerable": "refusal",
}

DIFFICULTY_BY_AXIS = {
    "direct": "easy",
    "paraphrase": "medium",
    "troubleshooting": "medium",
    "how_to": "medium",
    "numeric": "medium",
    "policy": "medium",
    "cross_lingual": "hard",
    "multi_chunk": "hard",
    "comparison": "hard",
    "follow_up": "hard",
    "unanswerable": "medium",
}

_ERROR_RE = re.compile(
    r"(?i)\b(error|fail(?:ed|s|ure)?|problem|troubleshoot|blocked|crash|"
    r"disconnect(?:s|ed|ion)?|refus(?:e|ed)|denied|ошибк\w*|сбой|проблем\w*|"
    r"не\s+работает|блокир\w*|обрыв\w*|отказ\w*)\b"
)
_POLICY_RE = re.compile(
    r"(?i)\b(refund|policy|policies|terms|licen[cs]e|cancel|renew|delete|"
    r"security|privacy|two[-\s]?factor|2fa|return|warranty|guarantee|"
    r"возврат\w*|правил\w*|услови\w*|отмен\w*|продлен\w*|удал\w*|"
    r"безопасн\w*|конфиденциальн\w*|гаранти\w*)\b"
)
_HOWTO_RE = re.compile(
    r"(?i)\b(how to|open|choose|select|enable|disable|configure|switch|"
    r"install|download|save|click|go to|enter|restart|reset|"
    r"открой\w*|выбер\w*|выбери\w*|включ\w*|отключ\w*|смен\w*|"
    r"настро\w*|перейд\w*|нажм\w*|установ\w*|скача\w*|сохран\w*|"
    r"перезагруз\w*|сброс\w*)\b"
)
_STEPS_RE = re.compile(r"(?m)^\s*(?:\d+[.)]|[-*])\s+\S")
_NUMBER_RE = re.compile(r"(?<![\w.])\d+(?:[.,]\d+)?(?![\w.])")
_SENTENCE_RE = re.compile(r"(?<=[.!?…])\s+")

_TEMPLATES: dict[str, dict[str, tuple[str, ...]]] = {
    "direct": {
        "en": (
            "What does the documentation say about {topic}?",
            "What should I know about {topic}?",
            "Can you explain {topic} from the documentation?",
        ),
        "ru": (
            "Что документация говорит о разделе «{topic}»?",
            "Что нужно знать о разделе «{topic}»?",
            "Объясните, что сказано в документации о разделе «{topic}».",
        ),
    },
    "paraphrase": {
        "en": (
            "I'm trying to understand {topic}. What does the guide recommend?",
            "Could you sum up the advice about {topic} in your own words?",
            "I'm stuck on {topic}; what does the documentation suggest?",
        ),
        "ru": (
            "Пытаюсь разобраться с разделом «{topic}». Что рекомендует инструкция?",
            "Можете кратко пересказать, что советует документация по теме «{topic}»?",
            "У меня проблема с разделом «{topic}». Что предлагает документация?",
        ),
    },
    "troubleshooting": {
        "en": (
            "How can I fix {topic}?",
            "What should I do when {topic} still fails?",
            "The guide lists {topic} as an error. How do I resolve it?",
        ),
        "ru": (
            "Как исправить ошибку «{topic}»?",
            "Что делать, если проблема «{topic}» не исчезает?",
            "В инструкции раздел «{topic}» описан как ошибка. Как её устранить?",
        ),
    },
    "how_to": {
        "en": (
            "How do I handle {topic} step by step?",
            "What are the steps for {topic}?",
            "Walk me through {topic}.",
        ),
        "ru": (
            "Как выполнить «{topic}» по шагам?",
            "Какие шаги нужны для раздела «{topic}»?",
            "Проведите меня по шагам для «{topic}».",
        ),
    },
    "numeric": {
        "en": (
            "What does the documentation say about {number} in {topic}?",
            "Which limit or number applies to {topic}: {number}?",
            "Explain the {number} rule mentioned under {topic}.",
        ),
        "ru": (
            "Что документация говорит о числе {number} в разделе «{topic}»?",
            "Какой лимит или срок указан для «{topic}»: {number}?",
            "Объясните правило {number} из раздела «{topic}».",
        ),
    },
    "policy": {
        "en": (
            "What is the policy for {topic}?",
            "What are the rules about {topic}?",
            "Am I allowed to change {topic}, and what does the policy say?",
        ),
        "ru": (
            "Какие правила действуют для раздела «{topic}»?",
            "Что говорится в правилах о теме «{topic}»?",
            "Можно ли изменить «{topic}», и что об этом сказано в правилах?",
        ),
    },
    "cross_lingual": {
        "en": (
            "What does the documentation say about {topic}?",
            "How do I handle {topic} according to the guide?",
        ),
        "ru": (
            "Что документация говорит о разделе «{topic}»?",
            "Как решить вопрос с разделом «{topic}» по инструкции?",
        ),
    },
    "follow_up": {
        "en": (
            "And what should I do about {topic} if that does not help?",
            "Is there another option for {topic} if the first fix fails?",
            "What else does the guide recommend for {topic} after that?",
        ),
        "ru": (
            "А что делать с разделом «{topic}», если это не помогло?",
            "Есть ли другой вариант для раздела «{topic}», если первое решение не сработало?",
            "Что ещё рекомендует инструкция по разделу «{topic}» после этого?",
        ),
    },
}

_PAIR_TEMPLATES: dict[str, dict[str, tuple[str, ...]]] = {
    "multi_chunk": {
        "en": (
            "How do {a} and {b} fit together in {doc}?",
            "What should I know about both {a} and {b}?",
            "Combine the advice on {a} and {b}: what does the guide say?",
        ),
        "ru": (
            "Как связаны разделы «{a}» и «{b}» в документе «{doc}»?",
            "Что нужно знать одновременно о разделах «{a}» и «{b}»?",
            "Объедините советы из разделов «{a}» и «{b}»: что говорит инструкция?",
        ),
    },
    "comparison": {
        "en": (
            "What is the difference between {a} and {b}?",
            "How does {a} differ from {b} in the documentation?",
            "Compare the rules for {a} and {b}.",
        ),
        "ru": (
            "В чём разница между разделами «{a}» и «{b}»?",
            "Чем раздел «{a}» отличается от «{b}» в документации?",
            "Сравните правила для разделов «{a}» и «{b}».",
        ),
    },
}

_UNANSWERABLE: dict[str, tuple[str, ...]] = {
    "en": (
        "What is the weather in Tokyo tomorrow?",
        "Who won the 1998 FIFA World Cup?",
        "How do I bake sourdough bread at home?",
        "What is the chemical formula of water?",
        "How do I change a car tire?",
        "Who wrote the novel War and Peace?",
        "What is the capital of Australia?",
        "How tall is Mount Everest?",
    ),
    "ru": (
        "Какая погода в Токио завтра?",
        "Кто выиграл чемпионат мира по футболу в 1998 году?",
        "Как испечь хлеб на закваске дома?",
        "Какова химическая формула воды?",
        "Как поменять колесо на автомобиле?",
        "Кто написал роман «Война и мир»?",
        "Какой город является столицей Австралии?",
        "Какова высота горы Эверест?",
    ),
}


def templates_for(axis: str, language: str) -> tuple[str, ...]:
    by_language = _TEMPLATES.get(axis) or _PAIR_TEMPLATES.get(axis) or {}
    return by_language.get(language) or by_language.get("en") or ()


def has_error(text: str) -> bool:
    return bool(_ERROR_RE.search(text))


def has_policy(text: str) -> bool:
    return bool(_POLICY_RE.search(text))


def has_howto(text: str) -> bool:
    return bool(_STEPS_RE.search(text) or _HOWTO_RE.search(text))


def has_number(text: str) -> bool:
    return bool(_NUMBER_RE.search(text))


def first_number(text: str) -> str:
    match = _NUMBER_RE.search(text)
    return match.group(0) if match else ""


def axis_applicable(
    axis: str,
    chunk: Chunk,
    languages: Sequence[str],
    max_followups: int = 1,
) -> bool:
    if axis in ("direct", "paraphrase"):
        return True
    if axis == "troubleshooting":
        return has_error(chunk.text)
    if axis == "how_to":
        return has_howto(chunk.text)
    if axis == "numeric":
        return has_number(chunk.text)
    if axis == "policy":
        return has_policy(chunk.text)
    if axis == "cross_lingual":
        return any(lang != chunk.lang for lang in languages)
    if axis == "follow_up":
        return max_followups > 0
    if axis in PAIR_AXES:
        return False  # pair axes are per document, not per chunk
    return False


def body_text(chunk: Chunk) -> str:
    """Strip a repeated heading so reference answers quote the substance."""
    lines = chunk.text.splitlines()
    drop = {chunk.section.strip().lower(), chunk.doc_title.strip().lower()}
    drop.discard("")
    while lines and (
        lines[0].strip().lower() in drop or lines[0].lstrip().startswith("#")
    ):
        lines.pop(0)
    body = "\n".join(lines).strip()
    return body or chunk.text.strip()


def excerpt(chunk: Chunk, limit: int = 420) -> str:
    clean = " ".join(body_text(chunk).split())
    if not clean:
        return ""
    parts = [part.strip() for part in _SENTENCE_RE.split(clean) if part.strip()]
    out = ""
    for part in parts or [clean]:
        if not out:
            out = part
        elif len(out) + 1 + len(part) <= limit:
            out = f"{out} {part}"
        else:
            break
    out = out[:limit].strip()
    if out and out[-1] not in ".!?…":
        out += "."
    return out


def normalize_question(text: str) -> str:
    return " ".join(text.lower().split())


def item_id(question: str, language: str, expected_chunk_ids: Iterable[str]) -> str:
    key = "|".join(
        (language, normalize_question(question), ",".join(sorted(expected_chunk_ids)))
    )
    return "qg-" + hashlib.sha1(key.encode("utf-8")).hexdigest()[:12]


def _topic(chunk: Chunk) -> str:
    topic = chunk.section.strip() or chunk.doc_title.strip() or chunk.id
    return topic


def _pick(values: Sequence[str], variant: int) -> str:
    return values[variant % len(values)] if values else ""


def _make(
    *,
    question: str,
    axis: str,
    language: str,
    expected: Sequence[Chunk],
    reference: str,
    source: str,
    bundle_version: str,
    build_id: str,
    context: Sequence[dict[str, str]] = (),
    kind: str | None = None,
    difficulty: str | None = None,
    prompt_version: str = "",
    model: str = "",
) -> QGenItem:
    ids = tuple(chunk.id for chunk in expected)
    docs = tuple(sorted({chunk.doc_id for chunk in expected}))
    return QGenItem(
        id=item_id(question, language, ids),
        question=question,
        language=language,
        axis=axis,
        kind=kind or KIND_BY_AXIS.get(axis, "factual"),
        difficulty=difficulty or DIFFICULTY_BY_AXIS.get(axis, "medium"),
        reference_answer=reference,
        expected_chunk_ids=ids,
        expected_doc_ids=docs,
        answerable=bool(ids),
        source=source,
        context=tuple(context),
        prompt_version=prompt_version or ("seeded-v1" if source == "seeded" else ""),
        model=model,
        bundle_version=bundle_version,
        build_id=build_id,
    )


def seeded_item(
    axis: str,
    chunk: Chunk,
    *,
    languages: Sequence[str],
    variant: int,
    bundle_version: str,
    build_id: str,
) -> QGenItem:
    language = chunk.lang
    topic = _topic(chunk)
    reference = excerpt(chunk)

    if axis == "cross_lingual":
        others = [lang for lang in languages if lang != chunk.lang]
        language = others[variant % len(others)] if others else chunk.lang
        template = _pick(templates_for("cross_lingual", language), variant)
        question = template.format(topic=topic)
    elif axis == "follow_up":
        # Contextual probes are emitted in the chunk language. The evaluator can
        # replay `context` against the bot's session; the final question is the
        # one scored.
        base = _pick(templates_for("direct", language), variant)
        context = [
            {"role": "user", "content": base.format(topic=topic)},
            {"role": "assistant", "content": reference[:300]},
        ]
        question = _pick(templates_for("follow_up", language), variant).format(
            topic=topic
        )
    elif axis == "numeric":
        number = first_number(body_text(chunk)) or first_number(chunk.text)
        template = _pick(templates_for(axis, language), variant)
        question = template.format(topic=topic, number=number)
    elif axis in _TEMPLATES:
        template = _pick(templates_for(axis, language), variant)
        question = template.format(topic=topic)
    else:
        raise ValueError(f"unknown chunk axis {axis!r}")

    if axis == "follow_up":
        return _make(
            question=question,
            axis=axis,
            language=language,
            expected=[chunk],
            reference=reference,
            source="seeded",
            bundle_version=bundle_version,
            build_id=build_id,
            context=context,
        )
    return _make(
        question=question,
        axis=axis,
        language=language,
        expected=[chunk],
        reference=reference,
        source="seeded",
        bundle_version=bundle_version,
        build_id=build_id,
    )


def seeded_pair_item(
    axis: str,
    first: Chunk,
    second: Chunk,
    *,
    variant: int,
    bundle_version: str,
    build_id: str,
) -> QGenItem:
    language = first.lang if first.lang == second.lang else "en"
    template = _pick(templates_for(axis, language), variant)
    question = template.format(
        a=_topic(first),
        b=_topic(second),
        doc=first.doc_title or second.doc_title or first.doc_id,
    )
    reference = f"{excerpt(first)} {excerpt(second)}".strip()
    return _make(
        question=question,
        axis=axis,
        language=language,
        expected=[first, second],
        reference=reference[:900],
        source="seeded",
        bundle_version=bundle_version,
        build_id=build_id,
    )


def unanswerable_item(
    language: str,
    *,
    variant: int,
    bundle_version: str,
    build_id: str,
) -> QGenItem:
    questions = _UNANSWERABLE.get(language) or _UNANSWERABLE["en"]
    question = _pick(questions, variant)
    return _make(
        question=question,
        axis="unanswerable",
        language=language,
        expected=[],
        reference="",
        source="seeded",
        bundle_version=bundle_version,
        build_id=build_id,
    )


def unanswerable_count(language: str) -> int:
    return len(_UNANSWERABLE.get(language) or _UNANSWERABLE["en"])
