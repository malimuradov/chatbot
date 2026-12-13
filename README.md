# Knowledge-base chatbot

A bilingual (English/Russian) support chatbot in two halves that share a single,
versioned artifact:

- **`bot/`** — a small Go runtime that loads a bundle and serves grounded answers
  over HTTP, Telegram, WhatsApp Cloud, and Max. Strictly standard library, CGO
  off, static binary.
- **`studio/`** — an offline Python 3.12 studio (managed with `uv`) that ingests
  documentation, drafts flows, generates and evaluates questions, optimizes
  retrieval/answer parameters, and publishes bundles.

The **bundle is the only contract** between them. The studio never runs in
production, and the bot never edits its knowledge base at runtime.

| | |
| --- | --- |
| Runtime | Go 1.22, stdlib only, `CGO_ENABLED=0` |
| Studio | Python 3.12, `uv`, Optuna |
| Bundle | custom `REAB` container, schema 1 |
| Languages | en, ru — per-message detection, cross-lingual retrieval |
| Channels | `POST /chat`, Telegram, WhatsApp Cloud, Max |
| Tests | fully offline, deterministic mock model/embedding providers |

## Features

- **Hybrid retrieval** — BM25 + vector search fused with RRF (or weighted
  fusion), an optional reranker, precomputed passage embeddings, and a
  configurable OpenAI-compatible endpoint for query embeddings.
- **Grounded answers only** — the model sees numbered passages and must cite
  them. Every answer carries sources with document title and section. Low
  confidence never calls the model; an unreachable model degrades to the top
  passage plus a human handoff.
- **Bilingual by default** — language is detected per message, the answer is
  produced in the user's language, and retrieval works across languages.
- **Guided flows** — YAML decision graphs with `question`, `info`, `answer`,
  `kb_lookup`, `handoff`, and `end` nodes, an intent router, back/restart, and a
  free-text escape to the knowledge base. Flow strings are localized in the
  bundle.
- **Channels in one file each** — a `Channel` interface; adding a channel means
  adding one adapter file. Telegram supports webhook and long polling, WhatsApp
  Cloud verifies `X-Hub-Signature-256` and answers only the final message, Max
  uses long polling.
- **Production-minded** — YAML config with environment overrides, secrets only
  in env, per-user rate limiting, JSON logs with PII masking, retries/fallback
  model, in-memory or Redis sessions with TTL, exact and semantic answer caches.
- **Measured, not assumed** — committed retrieval/load benchmarks and a
  self-checking demo (< 20 checks) run in CI-like local gates.

## Architecture

```
 examples/kb (MD/HTML/TXT/PDF/DOCX)      examples/flows (YAML)
                 \                         /
                  v                       v
        +-------------------------------------------+
        |  studio (Python 3.12, offline)            |
        |  ingest -> build -> qgen -> eval ->       |
        |  optimize -> publish                      |
        +---------------------+---------------------+
                              | REAB bundle (docs, chunks,
                              | embeddings, BM25, flows,
                              | prompts, UI strings)
                              v
        +-------------------------------------------+
        |  bot (Go, static, single binary)          |
        |  retrieval -> routing -> answer -> SSE    |
        +------+-----------+-----------+------------+
               |           |           |
            HTTP /chat  Telegram   WhatsApp / Max
```

## Repository layout

```
bot/                     Go runtime (no third-party modules)
  cmd/bot/               server entrypoint
  cmd/bench/             retrieval + concurrent-load harness
  cmd/mockllm/           deterministic OpenAI-compatible mock server
  internal/bundle/       REAB reader (zero-copy, checksummed)
  internal/retrieve/     BM25 + vector + fusion + confidence
  internal/answer/       grounding, citations, prompt assembly
  internal/engine/       routing, flows, cache, sessions, degradation
  internal/channel/      telegram.go, whatsapp.go, max.go
  internal/httpapi/      /chat, /healthz, /metrics, webhooks, SSE
  Dockerfile             distroless runtime image

studio/                  Python 3.12 studio
  src/studio/            ingest, bundle writer, eval, optimize, publish, demo
  qgen/                  separate question-generation package
  tests/                 offline test suite

examples/                bilingual sample KB, two approved flows, fixtures
docs/                    bundle-spec.md, dependencies.md, bench.md
Makefile                 test, build, demo, bench, docker, ...
```

## Getting started

Prerequisites:

| Tool | Version | Notes |
| --- | --- | --- |
| Go | 1.22+ | runtime, tests, cross-compilation |
| uv | current | installs Python 3.12 and the studio environment |
| GNU make | any | commands below; optional but used by the docs |
| Docker | optional | only for the image build/smoke test |

```bash
make setup        # go mod download + uv sync --project studio
make bundle       # build the example bundle at build/bundle.reab
make demo         # offline end-to-end self-check; writes build/demo/
```

`make demo` needs no API keys: it starts the real bot with the in-process
deterministic mock model and asserts health, English/Russian answers and
citations, flow routing/options/handoff, prompt-injection resistance, SSE
deltas, and Prometheus metrics. A transcript lands in
`build/demo/transcript.md`.

### Run the bot

```bash
cp bot.example.yaml bot.yaml       # then edit paths/providers
make build
./build/chatbot -config bot.yaml   # Windows: .\build\chatbot.exe -config bot.yaml
```

Provide endpoint and credentials through the environment (see below). To stay
fully offline, build the bundle with mock embeddings and run with
`BOT_LLM_PROVIDER=mock`.

```bash
curl -s http://127.0.0.1:8080/healthz
curl -s -X POST http://127.0.0.1:8080/chat \
  -H 'Content-Type: application/json' \
  -d '{"user_id":"demo","text":"Error 789 on Windows"}'
```

`.env.example` documents every variable, but nothing loads it automatically —
export the values in your shell or process manager. Never commit a filled
`.env`.

## Configuration

### Bot (`bot.example.yaml`)

| Section | Keys | Purpose |
| --- | --- | --- |
| `server` | `addr`, `*_timeout_ms`, `max_body_bytes` | listen address and HTTP limits |
| `bundle` | `path`, `verify` | REAB path and startup checksum verification |
| `llm` | `provider` (`auto`/`openai_compatible`/`mock`), `base_url_env`, `api_key_env` | chat model |
| `embeddings` | `provider`, `*_env`, `timeout_ms`, `max_retries` | query embedding endpoint |
| `sessions` | `store` (`memory`/`redis`), `ttl_s`, `max_entries`, `redis.*` | per-user conversation state |
| `cache` | `enabled` | exact + semantic answer caches from the bundle |
| `ratelimit` | `enabled`, `per_user_rps`, `burst`, `max_users` | per-user token bucket |
| `logging` | `level`, `format` (`json`) | structured logs with PII masking |

Values can be overridden per deployment. CLI flags win over the config file.

| Variable | Overrides |
| --- | --- |
| `BOT_CONFIG_PATH` | config file path (also `-config`) |
| `BOT_HTTP_ADDR` | `server.addr` (also `-addr`) |
| `BOT_BUNDLE_PATH` | `bundle.path` (also `-bundle`) |
| `BOT_BUNDLE_VERIFY` | `bundle.verify` |
| `BOT_LLM_PROVIDER` | `llm.provider` |
| `BOT_EMBEDDINGS_PROVIDER` | `embeddings.provider` |
| `BOT_SESSION_STORE`, `BOT_SESSION_TTL_S` | `sessions.store`, `sessions.ttl_s` |
| `REDIS_ADDR`, `REDIS_DB` | Redis endpoint/database |
| `BOT_CACHE_ENABLED` | `cache.enabled` |
| `BOT_RATE_LIMIT_ENABLED`, `BOT_RATE_LIMIT_RPS`, `BOT_RATE_LIMIT_BURST` | rate limiting |
| `BOT_LOG_LEVEL`, `BOT_LOG_FORMAT` | logging |

Secrets and provider settings are read by name, never stored in YAML:
`LLM_BASE_URL`, `LLM_API_KEY`, `LLM_MODEL` (optional override),
`LLM_FALLBACK_MODEL`, `LLM_TIMEOUT_MS`, `EMBEDDINGS_BASE_URL`,
`EMBEDDINGS_API_KEY`, `EMBEDDINGS_MODEL`, `REDIS_PASSWORD`, and the channel
variables below.

### Channels

| Channel | Enable with | Webhook path | Modes |
| --- | --- | --- | --- |
| Telegram | `TELEGRAM_BOT_TOKEN`, optional `TELEGRAM_WEBHOOK_SECRET` | `/webhooks/telegram` | `TELEGRAM_MODE=long_poll` (default) or `webhook` |
| WhatsApp Cloud | `WHATSAPP_ACCESS_TOKEN`, `WHATSAPP_PHONE_NUMBER_ID`, `WHATSAPP_APP_SECRET`, `WHATSAPP_VERIFY_TOKEN` | `/webhooks/whatsapp` | webhook only; HMAC required |
| Max | `MAX_BOT_TOKEN`, optional `MAX_WEBHOOK_SECRET` | `/webhooks/max` | `MAX_MODE=long_poll` (default) or `webhook` |

Telegram webhook requests are authenticated with a constant-time secret check.
WhatsApp requires a valid `X-Hub-Signature-256` and ignores non-final messages
in a batch. Empty tokens disable a channel.

### Studio (`studio.example.yaml`)

Studio config covers project languages, ingest paths/formats, chunking
(`max_tokens`, `overlap_tokens`, `min_tokens`), retrieval defaults, answer
prompt/model settings, caches, flow routing, the separate qgen/judge provider,
evaluation, and the optimizer search space. Secrets are referenced by env name
only (`LLM_BASE_URL`, `STUDIO_LLM_*`, `EMBEDDINGS_*`).

Validation deliberately rejects unsafe setups: the qgen/judge model must differ
from the bot models, the qgen prompt version must differ from the answer prompt
version, and draft flows are excluded unless they are `status: approved` and
`reviewed: true`.

## HTTP API

### `POST /chat`

```json
{
  "user_id": "u-42",
  "text": "Error 789 on Windows",
  "lang": "en",
  "channel": "api",
  "stream": false
}
```

```json
{
  "text": "Error 789 means the L2TP/IPsec tunnel could not be established. [1]\n\nSources\n[1] VPN troubleshooting - VPN troubleshooting > Error 789 on Windows",
  "lang": "en",
  "sources": [
    {
      "index": 1,
      "chunk_id": "vpn-troubleshooting::0002",
      "doc_id": "vpn-troubleshooting",
      "doc_title": "VPN troubleshooting",
      "section": "VPN troubleshooting > Error 789 on Windows"
    }
  ],
  "citations": [1],
  "handoff": false,
  "ended": false,
  "degraded": false,
  "cached": false,
  "model": "mock-chat-small",
  "usage": {"prompt_tokens": 478, "completion_tokens": 18},
  "latency_ms": 1.22,
  "llm_latency_ms": 0.59,
  "ttft_ms": 0.59
}
```

- `lang` may be empty; detection runs per message. `channel` defaults to `api`.
- Rate limiting answers `429` with a localized message and
  `"rate_limited": true`.
- `degraded: true` means the model was unreachable; the answer is the top
  passage plus a handoff.
- `options` is present when a flow question is active.

### `POST /chat` with `"stream": true`

Server-sent events:

```
event: delta
data: {"text":"Error 789 ","full":"Error 789 "}

event: delta
data: {"text":"means the tunnel ","full":"Error 789 means the tunnel "}

event: done
data: {"text":"...","sources":[...],"citations":[1],"stream_suffix":"\n\nSources\n[1] ..."}
```

`delta` carries the piece and the full text so far; `done` carries the complete
response plus the suffix that must be appended after the streamed text. Failures
emit `event: error`.

### Other endpoints

| Endpoint | Description |
| --- | --- |
| `GET /healthz` | `{"status":"ok","uptime_s":...}` |
| `GET /metrics` | Prometheus text exposition (requests, latency histogram, cache, degraded, rate-limited) |
| `/webhooks/{telegram,whatsapp,max}` | mounted only when the channel is enabled |

## Flows

Flows live in `examples/flows/*.yaml` and are compiled into the bundle. Minimal
shape:

```yaml
id: vpn-connect
status: approved
reviewed: true
title: {en: VPN connection setup, ru: Настройка подключения VPN}
start: platform
triggers:
  phrases:
    en: [vpn not working, cannot connect to vpn]
    ru: [не работает vpn, не могу подключиться к vpn]
nodes:
  - id: platform
    type: question
    text: {en: Which device?, ru: С какого устройства?}
    free_text: kb            # kb | handoff | node id
    options:
      - {id: win, label: {en: Windows, ru: Windows}, next: win_fix}
      - {id: other, label: {en: Other, ru: Другое}, next: lookup}
  - id: win_fix
    type: answer
    text: {en: Switch the tunnel type to IKEv2., ru: Смените тип туннеля на IKEv2.}
    sources: [vpn-troubleshooting]
    next: check
  - id: lookup
    type: kb_lookup
    text: {en: Let me search the docs., ru: Поищу ответ в документации.}
    query: {en: VPN connection error, ru: ошибка подключения VPN}
    next: handoff
  - id: check
    type: question
    text: {en: Did that help?, ru: Помогло?}
    free_text: kb
    options:
      - {id: yes_works, label: {en: Yes, it works, ru: Да, работает}, next: done}
      - {id: no_fails, label: {en: No, still failing, ru: Нет, не работает}, next: handoff}
  - id: done
    type: end
    text: {en: You're connected. Anything else?, ru: Подключение работает. Могу помочь с чем-то ещё?}
  - id: handoff
    type: handoff
    text: {en: I'll pass this to a specialist., ru: Передам вопрос специалисту.}
    reason: vpn_unresolved
```

The router considers phrases, keywords, and embeddings. Users can always answer
with an option number/id, ask a free-text question (handled from the KB without
losing the flow position), or ask to go back/restart. Studio drafts flows for
humans to review; it never auto-publishes them.

## Retrieval and answering

1. Detect the message language (unless explicitly supplied).
2. Optionally translate the query for the BM25 leg in cross-lingual bundles.
3. Embed the query with the configured endpoint (or the bundled mock embedder).
4. Run BM25 and vector search, fuse rankings, optionally rerank, apply the
   confidence threshold.
5. Low confidence: answer from the localized `dont_know`/handoff strings without
   calling the model.
6. Otherwise build a numbered passage context, ask the model to answer only from
   it, and attach citations with document title and section.
7. If the model is unreachable after retries/fallback: return the top passage
   and a handoff with `degraded: true`.

Passages are wrapped as untrusted data (`<passage id="N" doc="..." ...>`) and
the question is separated from the instructions, which resists prompt injection
from ingested documents and user messages.

Sessions keep flow position and recent turns per user (memory or Redis, TTL).
Answer caches are exact and semantic, scoped by language, and controlled by the
bundle manifest plus `cache.enabled`.

## Studio workflow

```bash
# 1. Ingest docs and write a versioned bundle
uv run --project studio studio build --config studio.example.yaml --out build/bundle.reab

# 2. Generate evaluation questions (seeded; --fresh also asks the qgen model)
uv run --project studio studio qgen --seed 7 --fresh

# 3. Score a running bot over the public /chat API (JSON or SSE)
uv run --project studio studio eval --split dev --stream

# 4. Optimize chunking/retrieval/answer/prompt/model parameters
uv run --project studio studio optimize --trials 12

# 5. Publish an accepted, verified bundle with provenance and a changelog
uv run --project studio studio publish --version 0.2.0 --notes "retrieval tuning"
```

| Stage | What it does |
| --- | --- |
| `build` | Structure-aware chunking (MD/HTML/PDF/DOCX/TXT), language tags, embeddings, BM25 index, reviewed flows, UI strings, manifest |
| `qgen` | Seeded + fresh questions across axes with expected chunks and reference answers; train/dev/test splits |
| `eval` | Hit@k, MRR, latency/TTFT/tokens/cost, a separate judge model with strict JSON, deterministic checks, judge calibration against human labels |
| `optimize` | Optuna (TPE/random) over the configured space; rebuilds the bundle per trial, train → dev → held-out test, hard iteration/spend caps, acceptance rule, Pareto front, bundle + report + changelog |
| `publish` | Bumps the version, verifies checksums, refuses non-accepted optimizer bundles and same-version/source=target writes, records provenance and changelog |

The optimizer only accepts a candidate when dev quality clears the floor, p95
latency stays within budget, and there are no errors. The held-out split is
reported but never used to choose or accept. A rejected run leaves artifacts and
a report, not a publishable bundle.

## Testing and gates

| Command | Runs |
| --- | --- |
| `make test` | studio pytest suite, Python→Go bundle round-trip fixture, Go unit tests |
| `make lint` | `go vet ./...` and Python byte-compilation |
| `make build` | host bot + mock server binaries into `build/` |
| `make demo` | self-checking end-to-end demo with the mock model |
| `make bench` | deterministic 10k-chunk bundle, retrieval benchmark, 200-conversation load run, `docs/bench.md` |
| `make docker` | multi-stage image `rea-chatbot:dev` |
| `make clean` | remove `build/` |

No test makes a real API call: the Go side has an in-process deterministic mock,
and the studio side uses the `cmd/mockllm` server plus a mirrored mock embedder.

## Benchmarks

Targets and one representative run on an 8-CPU Windows host (see
[`docs/bench.md`](docs/bench.md) for the committed report and method):

| Budget | Measured | Target | Status |
| --- | --- | --- | --- |
| retrieval p95 @ 10k chunks | 18.75 ms | < 25 ms | PASS |
| `/chat` overhead p95, 200 concurrent conversations | 3.45 ms | < 50 ms | PASS |
| cold start | 0.16 s | < 1 s | PASS |
| idle RSS | 9.8 MB | < 80 MB | PASS |
| container image | 15.3 MB | < 30 MB | PASS |

Retrieval hit@1 is 0.990 with 0 errors; the load run completes 600 requests with
0 errors and 0 rate-limited responses. The benchmark corpus is synthetic and
deterministic, so only timings vary between machines.

## Docker

```bash
make docker
docker run --rm -p 8080:8080 \
  -v "$PWD/build/bundle.reab:/bundle.reab:ro" \
  -e BOT_BUNDLE_PATH=/bundle.reab \
  -e LLM_BASE_URL=https://api.example.com/v1 \
  -e LLM_API_KEY="$LLM_API_KEY" \
  rea-chatbot:dev
```

The image uses a static `linux/amd64` build and a distroless non-root runtime;
the bundle is mounted at deploy time, never baked into the image.

Cross-compilation is plain Go:

```bash
make release   # linux/amd64, linux/arm64, darwin/arm64 with CGO off
```

## Documentation

- [`docs/bundle-spec.md`](docs/bundle-spec.md) — normative REAB layout, manifest,
  sections, validation, text normalization, grounding contract, UI keys.
- [`docs/dependencies.md`](docs/dependencies.md) — every dependency and its
  justification, plus deliberate rejections.
- [`docs/bench.md`](docs/bench.md) — generated benchmark report and method.

## Design notes

- The runtime has **zero third-party Go modules**; the bundle reader, BM25,
  vector search, Prometheus exposition, Redis RESP client, and OpenAI-compatible
  HTTP/SSE client are in-repo.
- The bundle is immutable at runtime and checksum-verified on load.
- Draft flows require explicit human review before they can be published.
- Secrets live only in the environment; they are never written to YAML, bundles,
  prompts, or logs.
- Limits are real constraints (format, protocol, budgets), not arbitrary caps,
  and completeness is derived from examined coverage rather than declared.
