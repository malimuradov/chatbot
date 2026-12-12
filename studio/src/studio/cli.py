"""Studio CLI: build and qgen (eval/optimize/publish in later milestones)."""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

from studio import __version__
from studio.bundle import BundleReader
from studio.config import ConfigError, load_config
from studio.ingest.pipeline import build_bundle


def _cmd_build(args: argparse.Namespace) -> int:
    cfg = load_config(args.config, env=None)
    paths = args.paths or None
    result = build_bundle(
        cfg,
        out=args.out or cfg.bundle.out,
        version=args.bundle_version,
        env=None,
        embedding_base_url=args.embedding_base_url,
        ingest_result=None if paths is None else _ingest_override(cfg, paths),
    )
    summary = BundleReader(result.artifact.path).summary()
    summary["sha256"] = result.artifact.sha256
    summary["source_digest"] = result.ingest.source_digest
    summary["warnings"] = result.ingest.warnings
    summary["stats"] = result.ingest.stats
    if args.json:
        print(json.dumps(summary, ensure_ascii=False, indent=2))
    else:
        print(f"bundle   {summary['path']}")
        print(f"version  {summary['version']}  build {summary['build_id']}")
        print(
            f"content  {summary['documents']} documents, {summary['chunks']} chunks, "
            f"{summary['bm25_terms']} BM25 terms"
        )
        print(
            f"langs    {', '.join(summary['languages'])}  "
            f"embeddings {summary['embedding']['model']} ({summary['embedding']['dim']}d)"
        )
        print(f"flows    {', '.join(summary['flows']) or '(none)'}")
        print(f"size     {summary['size']} bytes  sha256 {summary['sha256'][:16]}…")
        for warning in summary["warnings"]:
            print(f"warning  {warning}", file=sys.stderr)
    return 0


def _cmd_qgen(args: argparse.Namespace) -> int:
    from qgen import generate_questions
    from qgen.source import chunks_from_bundle

    cfg = load_config(args.config, env=None)
    bundle_path = Path(args.bundle or cfg.bundle.out)
    if not bundle_path.exists():
        raise ConfigError(f"bundle not found: {bundle_path} (run `studio build` first)")
    reader = BundleReader(bundle_path)
    errors = reader.verify_checksums()
    if errors:
        raise ConfigError(f"bundle {bundle_path} failed checksum verification: {errors[0]}")
    chunks = chunks_from_bundle(reader)
    manifest = reader.manifest
    bundle_version = str(manifest["bundle"]["version"])
    build_id = str(manifest["bundle"]["build_id"])

    client = None
    if args.fresh:
        import os

        if not os.environ.get(cfg.llm.base_url_env, ""):
            raise ConfigError(
                f"--fresh needs {cfg.llm.base_url_env} (an OpenAI-compatible endpoint); "
                "seeded generation alone is fully offline"
            )
        from studio.providers import make_studio_client

        client = make_studio_client(cfg, model=cfg.qgen.model)

    splits = dict(cfg.qgen.splits)
    if args.splits:
        try:
            splits = {name: float(value) for name, value in (p.split("=") for p in args.splits)}
        except ValueError as exc:
            raise ConfigError("--splits values must look like train=0.6") from exc
        missing = {"train", "dev", "test"} - set(splits)
        if missing:
            raise ConfigError(f"--splits missing {sorted(missing)}")

    result = generate_questions(
        chunks,
        languages=cfg.languages,
        default_language=cfg.default_language,
        seed=args.seed,
        questions_per_chunk=cfg.qgen.questions_per_chunk,
        min_per_axis=cfg.qgen.min_per_axis,
        max_followups=cfg.qgen.max_followups,
        splits=splits,
        client=client,
        fresh=bool(args.fresh),
        system_prompt=cfg.qgen.system_prompt,
        prompt_version=cfg.qgen.prompt_version,
        model=cfg.qgen.model if args.fresh else "",
        bundle_version=bundle_version,
        build_id=build_id,
    )

    out_dir = Path(args.out or cfg.qgen.out_dir)
    questions_path = result.write_jsonl(out_dir / "questions.jsonl")
    from qgen.serialization import write_jsonl

    for split in ("train", "dev", "test"):
        write_jsonl(
            out_dir / f"{split}.jsonl", [item for item in result.items if item.split == split]
        )
    meta_path = result.write_meta(
        out_dir / "questions.meta.json",
        extra={"bundle_path": str(bundle_path), "chunks": len(chunks)},
    )

    summary = result.summary()
    summary["questions"] = str(questions_path)
    summary["meta"] = str(meta_path)
    summary["out_dir"] = str(out_dir)
    if args.json:
        print(json.dumps(summary, ensure_ascii=False, indent=2))
    else:
        print(f"bundle   {bundle_path}  version {bundle_version}  build {build_id}")
        print(f"chunks   {len(chunks)}  languages {', '.join(result.languages)}")
        print(
            f"questions {summary['total']} "
            f"(answerable {summary['answerable']}, unanswerable {summary['unanswerable']}, "
            f"fresh {summary['fresh']})"
        )
        print(
            f"splits   train {summary['by_split']['train']}  "
            f"dev {summary['by_split']['dev']}  test {summary['by_split']['test']}"
        )
        coverage = ", ".join(
            f"{axis}:{count}" for axis, count in summary["by_axis"].items() if count
        )
        print(f"axes     {coverage}")
        print(f"wrote    {questions_path}")
        for warning in result.warnings:
            print(f"warning  {warning}", file=sys.stderr)
    return 0


def _ingest_override(cfg, paths: list[str]):
    from studio.ingest.pipeline import ingest

    return ingest(cfg, paths)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="studio",
        description="Offline studio for the knowledge-base chatbot runtime.",
    )
    parser.add_argument("--version", action="version", version=f"studio {__version__}")
    sub = parser.add_subparsers(dest="command", required=True, metavar="command")

    build = sub.add_parser("build", help="ingest docs and write a REAB bundle")
    build.add_argument("--config", default="studio.example.yaml", help="studio config YAML")
    build.add_argument("--out", help="output bundle path (default: bundle.out in config)")
    build.add_argument("--paths", nargs="*", help="override ingest source paths")
    build.add_argument("--bundle-version", dest="bundle_version", help="override bundle version")
    build.add_argument(
        "--embedding-base-url",
        dest="embedding_base_url",
        help="override the embeddings base URL for this build (credentials still come from env)",
    )
    build.add_argument("--json", action="store_true", help="print the build summary as JSON")
    build.set_defaults(func=_cmd_build)

    qgen = sub.add_parser("qgen", help="generate evaluation questions from a bundle")
    qgen.add_argument("--config", default="studio.example.yaml", help="studio config YAML")
    qgen.add_argument("--bundle", help="bundle to read chunks from (default: bundle.out)")
    qgen.add_argument("--out", help="output directory (default: qgen.out_dir)")
    qgen.add_argument("--seed", type=int, default=0, help="deterministic generation seed")
    qgen.add_argument(
        "--fresh",
        action="store_true",
        help="also ask the configured qgen model for questions (needs the LLM env URL)",
    )
    qgen.add_argument(
        "--splits",
        nargs="*",
        metavar="NAME=RATIO",
        help="override train/dev/test ratios, for example train=0.6 dev=0.2 test=0.2",
    )
    qgen.add_argument("--json", action="store_true", help="print the qgen summary as JSON")
    qgen.set_defaults(func=_cmd_qgen)
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    from studio.providers.http import ProviderError

    try:
        return int(args.func(args))
    except (ConfigError, ProviderError, ValueError, OSError) as exc:
        print(f"studio {args.command}: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":  # pragma: no cover
    raise SystemExit(main())
