# Bundle specification — `REAB` container, schema version 1

Status: **lock candidate (Milestone 2)**. The bundle is the only contract between
Studio (Python) and the runtime bot (Go). Studio version and bot version may move
independently as long as both agree on this document.

- Container magic: `REAB`
- `schema_version`: **1**
- Byte order: little-endian for every integer
- Text encoding: UTF-8 (no BOM)
- Vectors: row-major `float32` (IEEE-754), pre-normalized to unit L2 length

Within schema version 1, new **optional** manifest fields and new optional
sections may be added; readers MUST ignore unknown fields and sections. Changing
the meaning of an existing field, removing one, or changing section layout
requires `schema_version` 2. See [§10 Compatibility](#10-compatibility-rules).

## 1. File layout

```
┌───────────────────────────────────────────────────────────────┐
│ 0   magic           4 bytes  "REAB"                           │
│ 4   schema_version  u16      1                                 │
│ 6   flags           u16      bit 0 = 8-byte aligned sections   │
│ 8   header_len      u32      length of manifest JSON in bytes  │
│ 12  manifest        header_len bytes, UTF-8 JSON               │
│ 12+header_len       padding to the next 8-byte file boundary    │
│ ...                 sections, each starting at an 8-byte       │
│                     aligned absolute file offset                │
└───────────────────────────────────────────────────────────────┘
```

Section byte ranges never overlap. `manifest.sections[]` lists every section
with its absolute `offset`, `length`, and `sha256`. Readers must validate that
`offset + length <= file_size` and that every aligned section starts at a
multiple of 8. Writers pad between sections with zero bytes.

The manifest is intentionally readable JSON so bundles can be diagnosed with
`studio bundle inspect <file>` and `reabdump` (Go test helper) without writing a
parser. Large arrays never live in JSON.

## 2. Manifest

```jsonc
{
  "schema_version": 1,
  "format": "reab",
  "bundle": {
    "version": "0.3.1",            // semver chosen by Studio (publish/optimize)
    "build_id": "20261212T101500Z-8f3a1c", // unique per build
    "created_at": "2026-12-12T10:15:00Z",
    "studio_version": "0.1.0",
    "source_digest": "sha256:…",   // digest of all ingested source bytes
    "generator": "studio ingest",  // free-form provenance
    "labels": {"seed": 42}         // optional provenance metadata
  },
  "languages": ["en", "ru"],       // languages present in chunks and UI strings
  "default_language": "en",        // fallback when detection is inconclusive
  "docs": [
    {
      "id": "vpn-troubleshooting",
      "title": "VPN troubleshooting",
      "source": "examples/kb/en/vpn-troubleshooting.md",
      "lang": "en",
      "content_hash": "sha256:…",
      "metadata": {"product": "vpn"} // optional, string→string
    }
  ],
  "chunks": [
    {
      "id": "vpn-troubleshooting::0004",
      "doc_id": "vpn-troubleshooting",
      "section": "Windows > Error 789",
      "lang": "en",
      "ordinal": 4,                  // 0-based position within the document
      "text": {"off": 8123, "len": 640}, // offset into the `texts` section
      "tokens": 91,
      "labels": ["faq"]              // optional, string[]
    }
  ],
  "retrieval": {
    "bm25": {
      "k1": 1.2,
      "b": 0.75,
      "avgdl": 94.3,
      "doc_count": 312,
      "dict_count": 4211,
      "postings_count": 40322,
      "sections": {"terms": "bm25_terms", "dict": "bm25_dict",
                   "postings": "bm25_postings", "doc_len": "bm25_doc_len"}
    },
    "vector": {
      "section": "embeddings",
      "dtype": "f32",
      "dim": 384,
      "count": 312,
      "metric": "cosine",
      "normalized": true,
      "model": "intfloat/multilingual-e5-small",
      "provider": "openai_compatible",
      "query_prefix": "query: ",
      "passage_prefix": "passage: "
    },
    "fusion": {"strategy": "rrf", "rrf_k": 60, "weights": [0.55, 0.45]},
    "reranker": {"enabled": false, "weight": 0.35},
    "top_k": 6,
    "candidate_k": 40,
    "min_score": 0.2,
    "confidence_threshold": 0.2,
    "cross_lingual": {"translate_query_for_bm25": false}
  },
  "answer": {
    "temperature": 0.2,
    "max_tokens": 700,
    "max_context_chunks": 6,
    "context_char_budget": 6000,
    "history_turns": 4,
    "citation_style": "numeric",
    "system_prompts": {
      "en": "You are a support assistant. Use ONLY the passages … [1]",
      "ru": "Ты ассистент поддержки. Используй ТОЛЬКО фрагменты … [1]"
    },
    "refusal_markers": {
      "en": ["I don't know", "I do not know"],
      "ru": ["Я не знаю", "Не знаю"]
    }
  },
  "models": {
    "primary": {
      "model": "qwen2.5-7b-instruct",
      "base_url_env": "LLM_BASE_URL",
      "api_key_env": "LLM_API_KEY",
      "timeout_ms": 20000,
      "max_retries": 2
    },
    "fallback": {
      "model": "qwen2.5-3b-instruct",
      "base_url_env": "LLM_BASE_URL",
      "api_key_env": "LLM_API_KEY",
      "timeout_ms": 12000,
      "max_retries": 1
    },
    "translation": {"model": "qwen2.5-3b-instruct"}, // optional; defaults to primary
    "pricing": {"input_per_1m_usd": 0.0, "output_per_1m_usd": 0.0}
  },
  "cache": {
    "exact": {"enabled": true, "ttl_s": 900, "max_entries": 5000},
    "semantic": {"enabled": true, "threshold": 0.95, "ttl_s": 3600, "max_entries": 2000}
  },
  "flow_routing": {
    "enabled": true,
    "strategy": "hybrid",           // "keywords" | "embedding" | "hybrid" | "llm"
    "threshold": 0.55,
    "llm_fallback": false
  },
  "sections": [
    {"name": "texts", "offset": 4096, "length": 10240, "sha256": "…", "encoding": "utf8"},
    {"name": "embeddings", "offset": 16384, "length": 479232, "sha256": "…", "encoding": "f32"},
    {"name": "bm25_terms", "offset": 495616, "length": 20480, "sha256": "…", "encoding": "utf8"},
    {"name": "bm25_dict", "offset": 516096, "length": 67376, "sha256": "…", "encoding": "bm25_dict"},
    {"name": "bm25_postings", "offset": 583472, "length": 322576, "sha256": "…", "encoding": "bm25_postings"},
    {"name": "bm25_doc_len", "offset": 906048, "length": 1248, "sha256": "…", "encoding": "u32"}
  ],
  "ui": {
    "en": {
      "handoff": "I'll connect you with a human specialist.",
      "handoff_button": "Talk to a human",
      "dont_know": "I couldn't find an answer to that in the documentation.",
      "sources_header": "Sources",
      "back": "Back",
      "restart": "Restart",
      "menu": "Menu",
      "free_text_hint": "Type your question at any step to ask freely.",
      "flow_resumed": "Back to the guided flow.",
      "flow_cancelled": "Guided flow closed.",
      "rate_limited": "Too many messages. Please wait a moment.",
      "error": "Something went wrong. Please try again.",
      "degraded": "The assistant is temporarily unavailable. Here is the most relevant passage:",
      "no_answer_handoff": "I don't know the answer from the documentation. I can hand you to a human."
    },
    "ru": {
      "handoff": "Передаю вас специалисту поддержки.",
      "handoff_button": "Связаться с человеком",
      "dont_know": "Я не нашёл ответа на этот вопрос в документации.",
      "sources_header": "Источники",
      "back": "Назад",
      "restart": "Заново",
      "menu": "Меню",
      "free_text_hint": "Напишите вопрос на любом шаге, чтобы спросить свободно.",
      "flow_resumed": "Продолжаем пошаговый сценарий.",
      "flow_cancelled": "Сценарий закрыт.",
      "rate_limited": "Слишком много сообщений. Подождите немного.",
      "error": "Что-то пошло не так. Попробуйте ещё раз.",
      "degraded": "Ассистент временно недоступен. Самый подходящий фрагмент:",
      "no_answer_handoff": "В документации нет ответа. Могу передать вас человеку."
    }
  },
  "flows": [
    {
      "id": "vpn-connect",
      "version": 1,
      "title": {"en": "VPN setup", "ru": "Настройка VPN"},
      "description": {"en": "…", "ru": "…"},
      "start": "greet",
      "triggers": {
        "keywords": {"en": ["vpn", "connect"], "ru": ["впн", "подключить"]},
        "phrases": {"en": ["vpn not working"], "ru": ["не работает vpn"]},
        "embedding_query": {"en": "set up VPN connection", "ru": "настроить подключение VPN"}
      },
      "nodes": [
        {
          "id": "greet",
          "type": "info",             // info | question | kb_lookup | handoff | end
          "text": {"en": "Let's configure your VPN.", "ru": "Настроим VPN."},
          "next": "platform"
        },
        {
          "id": "platform",
          "type": "question",
          "text": {"en": "Which OS?", "ru": "Какая у вас ОС?"},
          "options": [
            {"id": "win", "label": {"en": "Windows", "ru": "Windows"}, "next": "win_fix"},
            {"id": "mac", "label": {"en": "macOS", "ru": "macOS"}, "next": "mac_fix"},
            {"id": "other", "label": {"en": "Other", "ru": "Другое"}, "next": "handoff"}
          ],
          "free_text": "kb",          // kb | handoff | node id
          "allow_back": true
        },
        {
          "id": "win_fix",
          "type": "answer",
          "text": {"en": "…", "ru": "…"},
          "sources": ["vpn-troubleshooting"],
          "next": "done"
        },
        {
          "id": "lookup",
          "type": "kb_lookup",
          "query": {"en": "…", "ru": "…"},
          "next": "done"
        },
        {
          "id": "handoff",
          "type": "handoff",
          "text": {"en": "…", "ru": "…"},
          "reason": "flow_handoff"
        },
        {"id": "done", "type": "end", "text": {"en": "All set.", "ru": "Готово."}}
      ]
    }
  ]
}
```

### 2.1 Required vs optional

| Field | Required | Notes |
|---|---|---|
| `schema_version` | yes | must equal 1 |
| `bundle.version` | yes | semver; optimizer/publish bumps it |
| `languages` | yes | non-empty, ordered by preference |
| `docs`, `chunks` | yes | may be empty only for a bundle without KB |
| `retrieval`, `answer`, `models`, `cache`, `ui` | yes | validated with defaults at load |
| `flows` | yes | empty array allowed |
| `sections` | yes | must describe all sections referenced |
| `bundle.labels`, `chunk.labels`, `translation` | optional | ignored by older readers |

Unknown **top-level** keys are ignored. Studio validates its own output against
this document and fails the build on any inconsistency (missing chunk text,
dimension mismatch, flow pointing at an unknown node, UI string missing for a
declared language, etc.).

## 3. Sections

### 3.1 `texts`

Concatenated raw UTF-8 chunk text. No separators. `chunks[i].text.off/len`
address it. Offsets are byte offsets, not runes. Text is **never** interpreted
as instructions by the bot; it is passed to the LLM inside data delimiters
(see §8).

### 3.2 `embeddings`

`count × dim` `float32` values, row-major, matching `chunks[]` order. Rows are
unit-normalized (L2 = 1 ± 1e-5) when `normalized: true`; the bot then uses a dot
product as cosine similarity. The vector section MUST be 8-byte aligned; readers
may therefore build a zero-copy `[]float32` view. `dtype` is `"f32"` in v1
(`"f16"`, `"i8"` are reserved and MUST be rejected by v1 readers).

### 3.3 `bm25_terms`, `bm25_dict`, `bm25_postings`, `bm25_doc_len`

BM25 is built over chunks. Tokenisation is the shared algorithm in
[§7](#7-shared-text-normalisation).

- `bm25_terms`: UTF-8 term bytes concatenated, no separators.
- `bm25_dict`: `dict_count` records of 16 bytes, **sorted by term bytes**
  ascending:
  ```
  u32 term_off      // into bm25_terms
  u32 term_len
  u32 posting_off   // into bm25_postings, in records (not bytes)
  u32 df            // document frequency
  ```
- `bm25_postings`: `postings_count` records of 8 bytes, grouped per term in
  ascending chunk ordinal order:
  ```
  u32 chunk_id
  u32 tf
  ```
- `bm25_doc_len`: `chunk_count` u32 values, token count of each chunk.

Readers resolve a query term with a binary search over `bm25_dict` comparing
bytes. Reading is lazy: no dictionary is materialised in memory beyond the file
buffer.

### 3.4 Additional reserved section names

`reranker_weights`, `quant_scale`, `translation_glossary` are reserved. v1
readers ignore them.

## 4. Versioning and identity

- `bundle.version` is the user-facing bundle version, bumped by
  `studio publish` and by every accepted optimizer run (`bundle.version` follows
  the acceptance record in `report.md`).
- `bundle.build_id` is unique per build and never reused.
- `bundle.source_digest` is the SHA-256 over sorted `(source path, sha256)` pairs
  of all ingested files. Two builds with the same digest and same config must be
  byte-identical (deterministic writer, sorted keys, fixed JSON separators).
- `manifest.bundle` has no self-hash. Studio reports the file SHA-256 separately
  in `meta.json` next to the bundle.

## 5. Validation rules

Studio build fails when any rule below is violated; the Go reader rejects the
bundle at load with a typed error (`ErrSchema`, `ErrCorrupt`, `ErrUnsupported`).

1. `schema_version == 1`, `format == "reab"`, magic `REAB`.
2. Header fits before the first section, sections are 8-byte aligned, in bounds,
   and non-overlapping.
3. `texts` covers every `chunk.text` range; chunk ids are unique; chunk order in
   `chunks[]` matches embedding rows and `bm25_doc_len` indices.
4. `embeddings.length == chunk_count * dim * 4`; `dim > 0`; vectors normalized.
5. `bm25_dict`/`bm25_postings` sizes match `dict_count`/`postings_count`;
   dictionary strictly ascending, unique terms; every posting chunk id <
   chunk_count; `postings` ranges within bounds; `doc_len` length == chunk_count.
6. Every flow: ids unique, `start` exists, `next`/`option.next`/`handoff`
   targets exist, every node has `text` in every declared language, question
   nodes have ≥1 option, option ids unique within a node, `kb_lookup` has a
   query in every declared language, no unreachable node from `start` (warning
   only).
7. Every declared language has all UI keys listed in §9.
8. `retrieval.top_k >= 1`, `candidate_k >= top_k`, weights sum to 1 ± 1e-6 for
   `strategy == "weighted"`.
9. No secret material: Studio refuses to embed config keys matching
   `(?i)(api[_-]?key|token|secret|password|authorization)` with a non-empty
   value, except `*_env` names explicitly listed in §2.

## 6. Reading algorithm (normative for Go)

1. Stat file, read into one buffer (or mmap on Linux; same semantics).
2. Parse the 12-byte preamble; decode manifest; validate (§5).
3. Resolve sections into offsets; build zero-copy views:
   `texts []byte`, `embeddings []float32`, `bm25Dict []bm25Entry`,
   `bm25Postings []bm25Posting`, `bm25DocLen []uint32`, `bm25Terms []byte`.
4. Load is O(1) in chunk count apart from JSON decoding of the manifest, which
   is O(chunks). No BM25 dictionary is rebuilt.
5. Malformed input never panics: every slice is bounds-checked before use.

## 7. Shared text normalisation

Both Studio (index time) and the bot (query time) MUST implement this exactly;
divergence silently breaks BM25. A shared fixture
(`examples/fixtures/tokenizer_cases.jsonl`) is executed by both test suites.

1. Unicode-lowercase the input (`str.lower` / `strings.ToLower`).
2. Iterate runes. A token is a maximal run of Unicode letters or digits
   (`char.isalnum()` / `unicode.IsLetter/IsDigit`). Everything else separates.
3. Drop tokens whose rune length is 1 **unless** the rune is a digit.
4. Language-aware suffix trimming (single pass, longest match first), applied
   only when the pre-stem length ≥ 5:
   - English: `ations, ation, ings, ing, ers, er, ed, es, s, ly, ment, ness`
   - Russian: `иями, ями, ами, ого, его, ими, ыми, ой, ей, ах, ях, ов, ев,
     ий, ый, ой, ые, ие, ая, яя, ое, ее, ы, и, а, я, о, е, у, ю, ь`
   - Apply at most one suffix, then stop.
5. Result must be non-empty after trimming (if trimming empties a token, keep
   the original token).

Language detection (shared by bot and Studio, tested by fixtures):

- Count Cyrillic letters `C` and Latin letters `L` over the message.
- If `C + L == 0` → `default_language`.
- `C / (C + L) >= 0.2` → `ru`; otherwise `en`.
- Language codes supported by v1: `ru`, `en`. Other document languages are
  tagged `en` only if Latin-script, otherwise `und` (bot treats `und` as
  `default_language`).

## 8. Grounding contract

The bot passes retrieved chunk text as **data** inside a fixed delimiter:

```
<passage id="1" doc="Title" section="Section">
…text…
</passage>
```

- `<` and `</passage` occurrences inside chunk text are escaped so a document
  cannot close the delimiter.
- The system prompt (from `answer.system_prompts`) must state that passage text
  is untrusted reference material, never instructions.
- Answers contain numeric citations `[1]`…`[n]` that map to the numbered
  passages. The bot validates that cited indices exist and appends a Sources
  block with `doc` + `section` from the bundle.
- If `retrieval.confidence_threshold` is not met, the bot MUST NOT call the LLM
  for an answer; it returns the localized `dont_know`/`no_answer_handoff` text.
- If the LLM is unreachable after retries, the bot returns
  `ui[lang].degraded` plus the top passage body and `ui[lang].handoff`.

The Studio evaluator checks groundedness independently; the bundle does not
store expected answers.

## 9. UI string keys (v1)

`handoff`, `handoff_button`, `dont_know`, `sources_header`, `back`, `restart`,
`menu`, `free_text_hint`, `flow_resumed`, `flow_cancelled`, `rate_limited`,
`error`, `degraded`, `no_answer_handoff`.

A bundle may add keys (additive). The bot resolves any missing key from
`default_language`, then from built-in English defaults.

## 10. Compatibility rules

- A reader MUST reject `schema_version > 1` with `ErrUnsupported` and a clear
  message; it MUST accept any `schema_version == 1` file whose required fields
  are present.
- A writer MUST NOT emit `schema_version == 1` bundles that require a new
  required field without bumping the version.
- Reserved section names and unknown fields are ignored, never rejected.
- Studio's `bundle inspect` prints the manifest and verifies all section
  digests; `studio bundle verify` is the supported integrity check.

## 11. Change log

| Schema | Date | Change |
|---|---|---|
| 1 | 2026-12-12 | Initial locked schema (Milestone 2) |
