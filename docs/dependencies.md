# Dependencies

Rule: a dependency is added only when it saves substantial work, and every one
is listed here with a one-line justification. Secrets never live in files.

## Runtime bot (Go)

**None.** The bot uses only the Go standard library.

| Concern | Choice | Why no dependency |
|---|---|---|
| Bundle format | custom `REAB` reader | one length-prefixed manifest + aligned sections; ~400 LOC, zero-copy, smallest binary |
| BM25 / vectors / RRF | in-repo `internal/retrieve` | ~500 LOC; keeps the hot path allocation-light and benchmarkable |
| HTTP server | `net/http` | routing surface is tiny (`/chat`, `/healthz`, `/metrics`, webhooks) |
| Prometheus metrics | `internal/metrics` text exposition | counters/gauges/histograms are ~200 LOC; avoids a large client library |
| Redis sessions (optional) | `internal/session` RESP client | supports `AUTH/SELECT/GET/SET EX/DEL/PING` only; ~180 LOC; avoids an SDK |
| Retries/backoff | stdlib timers | one backoff helper |
| Logging | `log/slog` | JSON handler built in |
| SQLite | not used | the bundle is a custom format; the bot has no DB requirement |

CGO is off. The binary has no third-party Go modules, so cross-compilation is
plain `GOOS/GOARCH` and `go.sum` stays empty.

## Studio (Python 3.12, managed with uv)

| Package | Justification |
|---|---|
| `pypdf` | PDF text extraction with page/structure access; a hand-rolled PDF parser is not reasonable. |
| `markdown-it-py` | Markdown token stream preserves heading structure for structure-aware chunking; saves a brittle custom parser. |
| `PyYAML` | Flow/config YAML is a product requirement; safe-load and precise errors are built in. |
| `optuna` | Bayesian (TPE) numeric search is explicitly required; re-implementing TPE would be worse than the dependency. |
| `hatchling` | uv build backend so `studio` installs as a console script from `studio/pyproject.toml`. |
| `pytest` (dev only) | Test discovery, fixtures, and readable assertion diffs for the studio suite. |

Deliberately **not** used:

| Rejected | Alternative used |
|---|---|
| `requests` / `httpx` | `urllib.request` with explicit timeouts; one small SSE helper |
| `numpy` | bundle vectors are written with `array('f')`; BM25 build is a `dict` pass |
| `python-docx` | DOCX is a ZIP of OOXML; `zipfile` + `ElementTree` covers paragraph/heading text |
| `beautifulsoup4` | `html.parser` + a small block builder |
| `prometheus_client` (Go side) | in-repo exposition; the Python side does not emit metrics |
| `redis` (Go side) | minimal in-repo RESP client for the 6 commands needed |
| `pydantic` | dataclasses + explicit validators; the schema is documented once in `docs/bundle-spec.md` |
| `tiktoken` | the bundle stores an approximate token count from the shared tokenizer; providers return exact usage |

## Tools

| Tool | Role |
|---|---|
| Go ≥ 1.22 | runtime bot build, tests, benchmarks, cross-compile |
| uv ≥ 0.4 | Python 3.12 toolchain and locked studio environment |
| GNU make | `make test`, `make bench`, `make docker`, `make demo` |
| Docker (optional) | image build; not needed for tests |
| Python 3.12 | studio runtime (installed by uv) |
