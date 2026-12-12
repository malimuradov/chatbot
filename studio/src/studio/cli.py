"""Studio CLI: build (now), qgen/eval/optimize/publish in later milestones."""

from __future__ import annotations

import argparse
import json
import sys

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
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    try:
        return int(args.func(args))
    except (ConfigError, ValueError, OSError) as exc:
        print(f"studio {args.command}: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":  # pragma: no cover
    raise SystemExit(main())
