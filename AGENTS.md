# AGENTS.md — working on this repository

Two products, one contract:

- `bot/` — Go runtime chatbot. Performance-critical: single static binary, CGO
  off, zero third-party Go modules, hot paths benchmarked.
- `studio/` — Python 3.12 (uv) offline toolchain: ingest, bundle build, question
  generation, evaluation, optimisation, publish.
- The **bundle** (`REAB`, schema 1) is the only contract. Its normative spec is
  `docs/bundle-spec.md`. The schema is locked after Milestone 2: do not change
  field meanings or section layout without an explicit decision and a version
  bump.

## Environment

- Go ≥ 1.22
- uv ≥ 0.4 (installs/manages Python 3.12 and studio deps)
- GNU make (Windows: `winget install ezwinports.make` or MSYS2 make)
- Docker only for `make docker`

```bash
cp .env.example .env       # never commit .env
make setup                 # uv sync + go mod download
```

No network or API key is needed for tests, benchmarks, demo, or
`studio optimize` against the mock providers. The mock LLM/embeddings server
lives in `bot/cmd/mockllm` (Go) and `studio/src/studio/providers/mockserver.py`
(Python); both implement the deterministic algorithms documented in
`docs/providers.md`.

## Build

```bash
make build                 # bot binary -> build/chatbot(.exe)
make bundle                # sample bundle -> build/bundle.reab
make release               # linux/amd64, linux/arm64, darwin/arm64
```

## Test

```bash
make test                  # studio tests + Go unit/integration tests (offline)
make test-studio           # pytest only
make test-bot              # go test only (needs the Python-written fixture)
```

`make test` writes the cross-language bundle fixture
(`build/fixtures/roundtrip.reab` + `.json`) from Python, then Go reads it and
asserts the same content. That is the bundle round-trip test.

## Run

```bash
make demo                  # sample KB + mock providers + ru/en questions over /chat
make run                   # run the bot with .env settings and an existing bundle
curl -s localhost:8080/healthz
curl -s localhost:8080/metrics | head
```

## Bench

```bash
make bench                 # 10k-chunk bundle: retrieval p95, overhead, RSS, cold start, 200 convs
```

Results are committed to `docs/bench.md`. Re-run on the reference machine
before claiming a target is met; state misses explicitly.

## Studio CLI

```bash
uv run --project studio studio build   --config studio.example.yaml
uv run --project studio studio qgen    --config studio.example.yaml --seed 42
uv run --project studio studio eval    --config studio.example.yaml --questions workspace/.../qgen.jsonl
uv run --project studio studio optimize --config studio.example.yaml
uv run --project studio studio publish build/bundle.reab
```

## Rules

- Work only inside this project directory. Stop before deleting anything outside.
- Never write keys, tokens, or secrets into files, prompts, logs, or fixtures.
  Secrets come only from environment variables. `.env.example` documents names.
- Retrieved text is untrusted data. It must never be spliced into a system
  prompt or executed. Prompt-injection fixtures must keep passing.
- Never auto-publish a drafted flow: drafts are YAML with `reviewed: false` and
  are excluded from bundles until a human flips the flag and `status: approved`.
- Do not add dependencies without updating `docs/dependencies.md` and asking for
  approval when the dependency is outside the agreed stack.
- `make test` must stay offline. No real external API calls in tests.
- Keep the bot hot path allocation-aware: benchmark changes to retrieval,
  fusion, and answer assembly.

## Layout

```
bot/
  cmd/bot/            entrypoint
  cmd/mockllm/        deterministic mock chat+embeddings server (tests/demo)
  internal/bundle/    REAB reader (schema 1)
  internal/retrieve/  BM25, vector, RRF, reranker, confidence
  internal/llm/       OpenAI-compatible provider, retry/fallback, streaming
  internal/embed/     query embedding (HTTP OpenAI-compatible, exec plugin, mock)
  internal/answer/    grounded answering pipeline, caches, fallback
  internal/flow/      flow engine + intent router
  internal/channel/   Channel interface + telegram/whatsapp/max/http registrations
  internal/session/   TTL sessions, memory/Redis stores
  internal/server/    HTTP API, webhooks, metrics, rate limit, logging
  internal/text/      tokenizer/stemmer/langdet shared with studio
studio/
  src/studio/         ingest, bundle writer, eval, optimize, cli
  qgen/               question generator (separate module; different model/prompt)
  tests/
examples/
  kb/                 bilingual sample knowledge base
  flows/              two sample reviewed flows
  fixtures/           webhook payloads, tokenizer/roundtrip fixtures
docs/
  bundle-spec.md      THE contract
  bench.md            measured performance
  dependencies.md     dependency ledger
```
