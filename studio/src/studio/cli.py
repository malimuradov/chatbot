"""Studio CLI: build, qgen, eval, optimize, publish, and bench-data."""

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


def _cmd_eval(args: argparse.Namespace) -> int:
    import os

    from qgen.serialization import read_jsonl
    from qgen.source import chunks_from_bundle

    from studio.eval import (
        EvalOptions,
        HTTPBotClient,
        Judge,
        calibrate_judge,
        evaluate_items,
        read_human_labels,
        report_payload,
        write_report,
    )
    from studio.providers import make_studio_client

    cfg = load_config(args.config, env=None)
    labels_path = Path(args.labels or cfg.eval.judge.calibration_file)

    judge = None
    if not args.no_judge:
        if not os.environ.get(cfg.llm.base_url_env, ""):
            hint = (
                f"--calibrate needs {cfg.llm.base_url_env} for the judge model"
                if args.calibrate
                else f"the judge needs {cfg.llm.base_url_env}; pass --no-judge "
                "for deterministic checks only"
            )
            raise ConfigError(hint)
        client = make_studio_client(cfg, model=args.judge_model or cfg.eval.judge.model)
        judge = Judge(client, prompt_version=cfg.eval.judge.prompt_version)

    if args.calibrate:
        if judge is None:
            raise ConfigError("--calibrate requires the judge; do not pass --no-judge")
        if not labels_path.exists():
            raise ConfigError(f"calibration labels not found: {labels_path}")
        calibration = calibrate_judge(judge, read_human_labels(labels_path)).to_dict()
        calibration["model"] = judge.model
        calibration["prompt_version"] = judge.prompt_version
        calibration["labels"] = str(labels_path)
        out_dir = Path(args.out or cfg.eval.out_dir)
        out_dir.mkdir(parents=True, exist_ok=True)
        target = out_dir / "calibration.json"
        target.write_text(
            json.dumps(calibration, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
            encoding="utf-8",
        )
        if args.json:
            print(json.dumps(calibration, ensure_ascii=False, indent=2, sort_keys=True))
        else:
            print(f"labels   {labels_path}")
            print(f"judge    {judge.model}  prompt {judge.prompt_version}")
            print(
                f"cases    {calibration['evaluated']}/{calibration['n']} scored, "
                f"{calibration['errors']} errors"
            )
            print(
                f"agreement exact {calibration['exact_agreement']:.3f}  "
                f"within-1 {calibration['within_one']:.3f}  "
                f"MAE {calibration['mean_absolute_error']:.3f}"
            )
            print(
                f"threshold {calibration['best_threshold']}  "
                f"accuracy {calibration['best_threshold_accuracy']:.3f}"
            )
            print(f"wrote    {target}")
        return 0

    questions_path = Path(
        args.questions or (Path(cfg.qgen.out_dir) / "questions.jsonl")
    )
    if not questions_path.exists():
        raise ConfigError(
            f"questions not found: {questions_path} (run `studio qgen` first)"
        )
    items = read_jsonl(questions_path)
    if args.split != "all":
        items = [item for item in items if item.split == args.split]
    if not items:
        raise ConfigError(f"no questions for split {args.split!r} in {questions_path}")

    bundle_path = Path(args.bundle or cfg.bundle.out)
    bundle_meta: dict[str, str] = {}
    chunks = None
    if bundle_path.exists():
        reader = BundleReader(bundle_path)
        errors = reader.verify_checksums()
        if errors:
            raise ConfigError(
                f"bundle {bundle_path} failed checksum verification: {errors[0]}"
            )
        chunks = chunks_from_bundle(reader)
        manifest = reader.manifest
        bundle_meta = {
            "bundle": str(bundle_path),
            "bundle_version": str(manifest["bundle"]["version"]),
            "build_id": str(manifest["bundle"]["build_id"]),
        }
    elif args.bundle:
        raise ConfigError(f"bundle not found: {bundle_path}")

    labels = []
    if args.labels:
        if not labels_path.exists():
            raise ConfigError(f"calibration labels not found: {labels_path}")
        labels = read_human_labels(labels_path)

    options = EvalOptions(
        top_k=args.top_k or cfg.eval.top_k,
        concurrency=args.concurrency or cfg.eval.concurrency,
        stream=args.stream,
        judge=judge is not None,
        context_replay=not args.no_context,
        pricing_input_per_1m=cfg.models.pricing_input_per_1m_usd,
        pricing_output_per_1m=cfg.models.pricing_output_per_1m_usd,
    )
    bot_url = args.bot_url or cfg.eval.bot_url
    client = HTTPBotClient(
        bot_url, timeout_s=cfg.eval.request_timeout_s, stream=args.stream
    )
    report = evaluate_items(
        items,
        client=client,
        options=options,
        chunks=chunks,
        judge=judge,
        calibration_labels=labels or None,
        meta={"bot_url": bot_url, "questions": str(questions_path), "split": args.split}
        | bundle_meta,
    )
    paths = write_report(report, args.out or cfg.eval.out_dir)

    aggregate = report.aggregate
    if args.json:
        payload = report_payload(report)
        payload["paths"] = paths
        print(json.dumps(payload, ensure_ascii=False, indent=2, sort_keys=True))
    else:
        retrieval = aggregate["retrieval"]
        judge_data = aggregate["judge"]
        latency = aggregate["latency"]["client_ms"]
        print(f"bot      {bot_url}")
        print(
            f"questions {aggregate['evaluated']}/{aggregate['total']} evaluated, "
            f"{aggregate['errors']} errors"
        )
        print(
            f"retrieval hit@1 {retrieval['hit@1']:.3f}  hit@{retrieval['k']} "
            f"{retrieval['hit@k']:.3f}  MRR {retrieval['mrr']:.3f}"
        )
        print(
            f"answering citation-valid {aggregate['answering']['citation_valid_rate']:.3f}  "
            f"refusal-ok {aggregate['answering']['refusal_ok_rate']:.3f}"
        )
        if judge is not None:
            print(
                f"judge    mean {judge_data['mean_score']:.2f}  "
                f"pass {judge_data['pass_rate']:.3f}  n {judge_data['n']}"
            )
        print(f"latency  p50 {latency['p50']:.1f} ms  p95 {latency['p95']:.1f} ms")
        print(f"cost     ${aggregate['cost']['total_usd']:.6f}")
        for name, path in paths.items():
            print(f"wrote    {name:8s} {path}")
        for warning in report.warnings:
            print(f"warning  {warning}", file=sys.stderr)

    if args.fail_on_error and aggregate["errors"]:
        return 1
    return 0


def _cmd_optimize(args: argparse.Namespace) -> int:
    import os

    from qgen.serialization import read_jsonl

    from studio.eval import Judge
    from studio.optimize import LiveTrialEvaluator, optimize
    from studio.providers import make_studio_client

    cfg = load_config(args.config, env=None)
    questions_path = Path(
        args.questions or (Path(cfg.qgen.out_dir) / "questions.jsonl")
    )
    if not questions_path.exists():
        raise ConfigError(
            f"questions not found: {questions_path} (run `studio qgen` first)"
        )
    items = read_jsonl(questions_path)

    judge = None
    if not args.no_judge:
        if not os.environ.get(cfg.llm.base_url_env, ""):
            raise ConfigError(
                f"the optimizer quality score uses the judge; set "
                f"{cfg.llm.base_url_env} or pass --no-judge for deterministic checks"
            )
        client = make_studio_client(
            cfg, model=args.judge_model or cfg.eval.judge.model
        )
        judge = Judge(client, prompt_version=cfg.eval.judge.prompt_version)

    evaluator = LiveTrialEvaluator(
        cfg,
        judge=judge,
        stream=args.stream,
        startup_timeout_s=args.startup_timeout,
    )

    def progress(message: str) -> None:
        print(f"optimize {message}", file=sys.stderr)

    result = optimize(
        cfg,
        items,
        evaluator=evaluator,
        out_dir=args.out,
        trials=args.trials,
        seed=args.seed,
        accepted_version=args.version,
        progress=progress,
    )
    summary = result.summary()
    if args.json:
        print(json.dumps(summary, ensure_ascii=False, indent=2, sort_keys=True))
    else:
        print(f"study    {result.study_name}")
        print(
            f"trials   {len(result.trials)} "
            f"({summary['failed_trials']} failed), spent ${result.spent_usd:.6f}, "
            f"stopped {result.stopped_reason}"
        )
        print(
            f"pareto   {', '.join(str(number) for number in summary['pareto']) or '(none)'}"
        )
        if result.acceptance:
            verdict = result.acceptance
            print(
                f"dev      quality {verdict['quality']:.3f} (floor "
                f"{verdict['checks']['quality']['floor']:.3f}), p95 "
                f"{verdict['latency_p95_ms']:.1f} ms "
                f"(budget {verdict['checks']['latency_p95']['budget_ms']:.1f}), "
                f"errors {verdict['errors']}"
            )
        if result.accepted:
            print(
                f"accepted trial {result.accepted.number} as "
                f"{result.accepted_version}"
            )
            if result.test:
                print(
                    f"test     quality {result.test.quality:.3f}, p95 "
                    f"{result.test.latency_p95_ms:.1f} ms (held out)"
                )
        else:
            print("accepted none: no candidate passed the acceptance rule")
        for name, path in result.report_paths.items():
            print(f"wrote    {name:9s} {path}")
        for warning in result.warnings:
            print(f"warning  {warning}", file=sys.stderr)

    if args.fail_on_reject and result.accepted is None:
        return 1
    return 0


def _cmd_bench_data(args: argparse.Namespace) -> int:
    from studio.benchdata import DEFAULT_DIM, DEFAULT_DOCS, DEFAULT_SEED, build_bench_bundle

    summary = build_bench_bundle(
        args.out,
        docs=args.docs or DEFAULT_DOCS,
        seed=DEFAULT_SEED if args.seed is None else args.seed,
        dim=args.dim or DEFAULT_DIM,
    )
    if args.json:
        print(json.dumps(summary, ensure_ascii=False, indent=2, sort_keys=True))
    else:
        print(
            f"wrote    {summary['path']}\n"
            f"content  {summary['documents']} documents, {summary['chunks']} chunks, "
            f"dim {summary['dim']}\n"
            f"size     {summary['size']} bytes\n"
            f"sha256   {summary['sha256']}"
        )
    return 0


def _cmd_publish(args: argparse.Namespace) -> int:
    from studio.publish import publish_bundle

    cfg = load_config(args.config, env=None)
    source = Path(args.bundle or cfg.bundle.out)
    if not source.exists():
        raise ConfigError(f"bundle not found: {source} (run `studio build` first)")
    result = publish_bundle(
        source,
        out=Path(args.out or "dist/bundle.reab"),
        version=args.version,
        changelog=Path(args.changelog or "CHANGELOG.md"),
        notes=args.notes or "",
    )
    if args.json:
        print(json.dumps(result.to_row(), ensure_ascii=False, indent=2, sort_keys=True))
    else:
        print(f"source   {result.source}  version {result.previous_version}")
        print(f"version  {result.version}  build {result.build_id}")
        print(f"bundle   {result.out}  {result.size} bytes")
        print(f"sha256   {result.sha256}")
        print(
            f"content  {result.documents} documents, {result.chunks} chunks, "
            f"flows {', '.join(result.flows) or '(none)'}"
        )
        print(f"provenance {result.provenance}")
        print(f"changelog  {result.changelog}")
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

    ev = sub.add_parser("eval", help="score bot answers against generated questions")
    ev.add_argument("--config", default="studio.example.yaml", help="studio config YAML")
    ev.add_argument(
        "--questions",
        help="questions JSONL (default: qgen.out_dir/questions.jsonl)",
    )
    ev.add_argument(
        "--split",
        default="all",
        choices=["all", "train", "dev", "test"],
        help="evaluate one split only (default: all)",
    )
    ev.add_argument("--bundle", help="bundle for source text (default: bundle.out)")
    ev.add_argument("--bot-url", dest="bot_url", help="override eval.bot_url")
    ev.add_argument("--out", help="output directory (default: eval.out_dir)")
    ev.add_argument("--top-k", dest="top_k", type=int, help="retrieval cut-off")
    ev.add_argument("--concurrency", type=int, help="parallel conversations")
    ev.add_argument(
        "--stream",
        action="store_true",
        help="use SSE streaming and measure client time-to-first-token",
    )
    ev.add_argument(
        "--no-context",
        dest="no_context",
        action="store_true",
        help="do not replay follow-up context turns",
    )
    ev.add_argument(
        "--no-judge",
        dest="no_judge",
        action="store_true",
        help="deterministic checks only (no Studio judge model)",
    )
    ev.add_argument("--judge-model", dest="judge_model", help="override eval.judge.model")
    ev.add_argument(
        "--calibrate",
        action="store_true",
        help="score the human-labelled calibration fixture and exit",
    )
    ev.add_argument(
        "--labels",
        help="human labels JSONL (default: eval.judge.calibration_file); also "
        "calibrates the judge during a normal evaluation",
    )
    ev.add_argument(
        "--fail-on-error",
        dest="fail_on_error",
        action="store_true",
        help="exit 1 when any question fails",
    )
    ev.add_argument("--json", action="store_true", help="print the eval summary as JSON")
    ev.set_defaults(func=_cmd_eval)

    opt = sub.add_parser(
        "optimize", help="search chunking/retrieval/answer/prompt parameters with Optuna"
    )
    opt.add_argument("--config", default="studio.example.yaml", help="studio config YAML")
    opt.add_argument(
        "--questions",
        help="questions JSONL with train/dev/test splits "
        "(default: qgen.out_dir/questions.jsonl)",
    )
    opt.add_argument(
        "--out", help="base output directory (default: optimize.out_dir)"
    )
    opt.add_argument(
        "--trials", type=int, help="override optimize.max_iterations for this run"
    )
    opt.add_argument("--seed", type=int, help="override optimize.seed")
    opt.add_argument(
        "--version",
        help="version for an accepted bundle (default: patch bump of bundle.version)",
    )
    opt.add_argument(
        "--no-judge",
        dest="no_judge",
        action="store_true",
        help="deterministic checks only (quality drops the judge component)",
    )
    opt.add_argument("--judge-model", dest="judge_model", help="override eval.judge.model")
    opt.add_argument(
        "--stream",
        action="store_true",
        help="evaluate candidate bots over SSE streaming",
    )
    opt.add_argument(
        "--startup-timeout",
        dest="startup_timeout",
        type=float,
        default=20.0,
        help="seconds to wait for a candidate bot to answer /healthz",
    )
    opt.add_argument(
        "--fail-on-reject",
        dest="fail_on_reject",
        action="store_true",
        help="exit 1 when no candidate passes the acceptance rule",
    )
    opt.add_argument("--json", action="store_true", help="print the summary as JSON")
    opt.set_defaults(func=_cmd_optimize)

    pub = sub.add_parser(
        "publish", help="bump a verified bundle version and record provenance"
    )
    pub.add_argument("--config", default="studio.example.yaml", help="studio config YAML")
    pub.add_argument(
        "--bundle", help="source bundle (default: bundle.out from config)"
    )
    pub.add_argument(
        "--out", help="published bundle path (default: dist/bundle.reab)"
    )
    pub.add_argument(
        "--version", help="explicit version (default: patch bump of the source version)"
    )
    pub.add_argument(
        "--changelog",
        help="changelog to append to (default: CHANGELOG.md)",
    )
    pub.add_argument("--notes", help="free-form note stored with the publication")
    pub.add_argument("--json", action="store_true", help="print the result as JSON")
    pub.set_defaults(func=_cmd_publish)

    bench = sub.add_parser(
        "bench-data", help="write a deterministic 10k-chunk bundle for `make bench`"
    )
    bench.add_argument(
        "--out", default="build/bench/kb10k.reab", help="output bundle path"
    )
    bench.add_argument("--docs", type=int, default=None, help="number of documents")
    bench.add_argument("--seed", type=int, default=None, help="generation seed")
    bench.add_argument("--dim", type=int, default=None, help="embedding dimension")
    bench.add_argument("--json", action="store_true", help="print the summary as JSON")
    bench.set_defaults(func=_cmd_bench_data)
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
