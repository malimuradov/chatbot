"""Compile reviewed flow YAML into bundle flow objects.

Nothing here publishes automatically: a flow file is only compiled into a
bundle when `status: approved` and `reviewed: true` (configurable, but enabled
in every shipped config). Drafts produced by `studio` flow drafting stay as
YAML for human review.
"""

from __future__ import annotations

import hashlib
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

import yaml

NODE_TYPES = {"info", "answer", "question", "kb_lookup", "handoff", "end"}


class FlowError(ValueError):
    pass


@dataclass(slots=True)
class CompiledFlows:
    flows: list[dict[str, Any]] = field(default_factory=list)
    warnings: list[str] = field(default_factory=list)
    sources: dict[str, str] = field(default_factory=dict)


def _localized(value: Any, languages: tuple[str, ...], default: str, where: str) -> dict[str, str]:
    if isinstance(value, str):
        return {lang: value for lang in languages}
    if not isinstance(value, dict) or not value:
        raise FlowError(f"{where}: expected a string or language mapping")
    out: dict[str, str] = {}
    fallback = value.get(default)
    for lang in languages:
        text = value.get(lang, fallback)
        if text is None:
            raise FlowError(f"{where}: missing text for language {lang!r}")
        if not isinstance(text, str) or not text.strip():
            raise FlowError(f"{where}: empty text for language {lang!r}")
        out[lang] = text.strip()
    return out


def _string_list(value: Any, where: str) -> list[str]:
    if value is None:
        return []
    if not isinstance(value, list) or not all(isinstance(x, str) for x in value):
        raise FlowError(f"{where}: expected a list of strings")
    return [x.strip() for x in value if x.strip()]


def compile_flow(
    raw: dict[str, Any], languages: tuple[str, ...], default: str, where: str
) -> dict[str, Any]:
    if not isinstance(raw, dict):
        raise FlowError(f"{where}: flow must be a mapping")
    flow_id = raw.get("id")
    if not isinstance(flow_id, str) or not flow_id.strip():
        raise FlowError(f"{where}: id is required")
    flow_id = flow_id.strip()
    version = raw.get("version", 1)
    if not isinstance(version, int) or version < 1:
        raise FlowError(f"{where}: version must be a positive integer")
    start = raw.get("start")
    if not isinstance(start, str):
        raise FlowError(f"{where}: start is required")
    nodes_raw = raw.get("nodes")
    if not isinstance(nodes_raw, list) or not nodes_raw:
        raise FlowError(f"{where}: nodes must be a non-empty list")

    nodes: list[dict[str, Any]] = []
    node_ids: set[str] = set()
    for idx, node_raw in enumerate(nodes_raw):
        nwhere = f"{where}.nodes[{idx}]"
        if not isinstance(node_raw, dict):
            raise FlowError(f"{nwhere}: node must be a mapping")
        nid = node_raw.get("id")
        if not isinstance(nid, str) or not nid.strip():
            raise FlowError(f"{nwhere}: id is required")
        nid = nid.strip()
        if nid in node_ids:
            raise FlowError(f"{nwhere}: duplicate node id {nid!r}")
        node_ids.add(nid)
        ntype = node_raw.get("type")
        if ntype not in NODE_TYPES:
            raise FlowError(f"{nwhere}: type must be one of {sorted(NODE_TYPES)}")
        node: dict[str, Any] = {
            "id": nid,
            "type": ntype,
            "text": _localized(node_raw.get("text"), languages, default, f"{nwhere}.text"),
        }
        if "next" in node_raw and node_raw["next"] is not None:
            node["next"] = str(node_raw["next"])
        if ntype == "question":
            options_raw = node_raw.get("options")
            if not isinstance(options_raw, list) or not options_raw:
                raise FlowError(f"{nwhere}: question nodes need at least one option")
            options = []
            opt_ids: set[str] = set()
            for oidx, opt_raw in enumerate(options_raw):
                owhere = f"{nwhere}.options[{oidx}]"
                if not isinstance(opt_raw, dict):
                    raise FlowError(f"{owhere}: option must be a mapping")
                oid = opt_raw.get("id")
                if not isinstance(oid, str) or not oid.strip():
                    raise FlowError(f"{owhere}: id is required")
                oid = oid.strip()
                if oid in opt_ids:
                    raise FlowError(f"{owhere}: duplicate option id {oid!r}")
                opt_ids.add(oid)
                if not isinstance(opt_raw.get("next"), str):
                    raise FlowError(f"{owhere}: next is required")
                options.append(
                    {
                        "id": oid,
                        "label": _localized(opt_raw.get("label"), languages, default, f"{owhere}.label"),
                        "next": opt_raw["next"].strip(),
                    }
                )
            node["options"] = options
            node["allow_back"] = bool(node_raw.get("allow_back", True))
            free_text = node_raw.get("free_text", "kb")
            if not isinstance(free_text, str) or not free_text:
                raise FlowError(f"{nwhere}: free_text must be 'kb', 'handoff' or a node id")
            node["free_text"] = free_text
        if ntype == "kb_lookup":
            node["query"] = _localized(node_raw.get("query"), languages, default, f"{nwhere}.query")
        if ntype == "answer":
            sources = _string_list(node_raw.get("sources"), f"{nwhere}.sources")
            node["sources"] = sources
        if ntype == "handoff":
            node["reason"] = str(node_raw.get("reason", "flow_handoff"))
        nodes.append(node)

    if start not in node_ids:
        raise FlowError(f"{where}: start node {start!r} does not exist")

    ids = {n["id"] for n in nodes}
    for node in nodes:
        for target_key in ("next",):
            if target_key in node and node[target_key] not in ids:
                raise FlowError(f"{where}: node {node['id']!r} points to unknown node {node[target_key]!r}")
        for opt in node.get("options", []):
            if opt["next"] not in ids:
                raise FlowError(
                    f"{where}: option {node['id']}.{opt['id']} points to unknown node {opt['next']!r}"
                )
        if node.get("free_text") not in (None, "kb", "handoff") and node["free_text"] not in ids:
            raise FlowError(
                f"{where}: node {node['id']!r} free_text points to unknown node {node['free_text']!r}"
            )

    triggers_raw = raw.get("triggers") or {}
    if not isinstance(triggers_raw, dict):
        raise FlowError(f"{where}: triggers must be a mapping")
    keywords_raw = triggers_raw.get("keywords") or {}
    phrases_raw = triggers_raw.get("phrases") or {}
    triggers: dict[str, Any] = {"keywords": {}, "phrases": {}, "embedding_query": {}}
    for lang in languages:
        kws = _string_list(
            keywords_raw.get(lang, []) if isinstance(keywords_raw, dict) else [],
            f"{where}.triggers.keywords.{lang}",
        )
        phrases = _string_list(
            phrases_raw.get(lang, []) if isinstance(phrases_raw, dict) else [],
            f"{where}.triggers.phrases.{lang}",
        )
        triggers["keywords"][lang] = [k.lower() for k in kws]
        triggers["phrases"][lang] = [p.lower() for p in phrases]
    emb = triggers_raw.get("embedding_query")
    if emb:
        triggers["embedding_query"] = _localized(emb, languages, default, f"{where}.triggers.embedding_query")

    compiled = {
        "id": flow_id,
        "version": version,
        "title": _localized(raw.get("title"), languages, default, f"{where}.title"),
        "description": _localized(
            raw.get("description", raw.get("title")), languages, default, f"{where}.description"
        ),
        "start": start,
        "triggers": triggers,
        "nodes": nodes,
    }

    # Reachability warning (not an error: authors sometimes keep staging nodes).
    reachable = {start}
    changed = True
    while changed:
        changed = False
        for node in nodes:
            if node["id"] not in reachable:
                continue
            targets = [node.get("next")] + [o["next"] for o in node.get("options", [])]
            for target in targets:
                if target and target in ids and target not in reachable:
                    reachable.add(target)
                    changed = True
    return compiled


def load_flows(
    flows_dir: str | Path,
    languages: tuple[str, ...],
    default_language: str,
    require_reviewed: bool = True,
) -> CompiledFlows:
    result = CompiledFlows()
    root = Path(flows_dir)
    if not root.exists():
        return result
    seen: set[str] = set()
    for path in sorted(root.rglob("*.yaml")) + sorted(root.rglob("*.yml")):
        raw = yaml.safe_load(path.read_text(encoding="utf-8"))
        if raw is None:
            continue
        if not isinstance(raw, dict):
            raise FlowError(f"{path}: flow file must be a mapping")
        status = str(raw.get("status", "draft")).lower()
        reviewed = bool(raw.get("reviewed", False))
        if require_reviewed and (status != "approved" or not reviewed):
            result.warnings.append(
                f"{path}: skipped ({status}, reviewed={reviewed}); drafts never auto-publish"
            )
            continue
        compiled = compile_flow(raw, languages, default_language, str(path))
        if compiled["id"] in seen:
            raise FlowError(f"{path}: duplicate flow id {compiled['id']!r}")
        seen.add(compiled["id"])
        result.flows.append(compiled)
        result.sources[compiled["id"]] = hashlib.sha256(path.read_bytes()).hexdigest()
    return result
