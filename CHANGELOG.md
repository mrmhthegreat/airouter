# Changelog

All notable changes to this project are documented here.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the
project adheres to [Semantic Versioning](https://semver.org/).

## [Unreleased]

## [2.5.0] - 2026-12-22

### Added
- Knowledge bases work without an embedding provider: files are found by their words, `keyword_only` and a note say so, and
  `reindex` adds search by meaning once a provider is set up. See [docs/RAG.md](docs/RAG.md#no-embedding-provider).
- Web UI: answers are shown with headings, lists, tables and code blocks with a copy button; chat settings are folded away;
  keys are masked with Show and Copy; a Knowledge snippet under Connect your app; layout fixes on phones.
- Examples for knowledge bases in Go, Python and JavaScript.

### Security
- `GET /v1/usage` showed tenants the last characters of the operator's provider keys and the upstream address of shared
  models. Both are now left out unless the admin token is used.
- A tenant's daily cap could be missed for hours each day when the tenant and a provider were on different dates (for
  example a UTC tenant and Gemini, which resets at Pacific midnight). The cap is now counted per day of the tenant.
  Counting starts fresh on the day of the upgrade.
- A request whose caller hung up was not counted toward usage or the tenant's cap.

### Fixed
- Knowledge bases were kept only in memory by the CLI and the server whenever provider keys were encrypted (the default), so
  `airouter knowledge add` could not find the knowledge base the command before it had created, and a server restart lost
  everything. They are now saved in the database. Add files again that you uploaded to an earlier version.
- Text in a document could close the tag around a passage in the reranking prompt.
- The image snippet under Connect your app sent a file the API does not accept.
- Gemini transcription called addresses that do not exist (`/v1beta/upload/v1beta/...`) with the built-in preset, and the
  resulting 404 paused the model for 24 hours.
- Speech and transcription models with a small token limit (Groq Orpheus, Whisper) were held to about one request a minute.
- With several requests in progress on one model, token counts were written to the wrong request, so the per-minute token
  limit was enforced too early or too late.
- Replacing a key (`provider set-key`, `POST /v1/providers/{id}/key`) had no effect while the old environment variable was set.
- GPT-6 models refused requests with a `temperature`; it is no longer sent to them, as with OpenAI's other reasoning models.
- `Retry-After` sent as a date is now followed for speech, transcription, embeddings and Gemini attachments too.
- `POST /v1/transcribe` cut recordings over 32 MB short and transcribed only the first part; it now answers `413`.
- Speech, transcription and embedding requests with no model set up answer `503` instead of `500`; a tenant with an unknown
  timezone answers `400`.
- A provider answer that is cut off halfway is treated as an outage, not as a bad answer.
- Browser apps on another origin can use `PATCH` endpoints and the `X-Conversation-ID` and `X-AIRouter-No-History` headers.
- `GET /v1/me/catalog?preset=` (and `airouter me catalog -preset`) filters the list.
- CLI: `me history show|rm`, and `me caps ID LIST` ignored their arguments; `provider import` failed on a model without a
  name that was already there, and erased its key when the file had none; `provider limits` works on shared models;
  `provider set-key` accepts `-key-stdin`; the provider and token footer is shown in a terminal again; `serve` finishes
  the requests in progress before it stops and prints the right address for `-addr HOST:PORT`.
- Documentation: install command and module path for v2, current model tables.

## [2.4.0] - 2026-12-18

### Changed (breaking for Go importers)
- The Go module path is now `github.com/mrmhthegreat/airouter/v2`. Go only accepts tags `v2.0.0` and above when the module path
  ends in `/v2`, so the earlier `v2.x` tags were ignored by the Go proxy and pkg.go.dev kept showing `v1.2.0`. Update imports to
  `github.com/mrmhthegreat/airouter/v2/...` and install the CLI with
  `go install github.com/mrmhthegreat/airouter/v2/cmd/airouter@latest`. Release binaries and Docker images are unaffected.

### Added
- Long chats can go on: `context_mode` (`recent` or `summary`) and `context_chars` on chat requests. In `summary` mode the
  last `history_turns` turns are sent word for word and older turns are folded into a rolling summary written by one of
  the pool's models, saved with the conversation and refreshed in batches. If a summary cannot be written the request
  still goes through, with `airouter.context.warning` set. `GET /v1/conversations/{id}/summary`,
  `POST /v1/conversations/{id}/summarize` and `POST /v1/conversations/{id}/fork` (continue in a new conversation from
  a summary). The web chat has Memory, Turns and Limit controls, Summarize and Continue in new chat. Summaries are deleted
  with their conversation, by retention purge and by "delete all".
- Admin web UI: add models to the shared pool with a pasted key (`POST /v1/providers/catalog`), add any model by id
  (with or without a preset), edit limits (`POST /v1/providers/{id}/limits`) and remove shared models. The free-tier
  button lists why models were skipped.
- My models: add a model that is not in the list; JSON import also accepts a bare list or one provider.

### Fixed
- Go 1.26.12 is now the minimum (`go.mod`), which fixes the standard-library advisories GO-2026-7037, 7039, 7049, 7051 and 7052
  that `govulncheck` reported against 1.26.11 (`net/http`, `mime/multipart`).
- Creating a tenant validates the id (letters, digits, `.`, `_`, `-`), answers `409` for a duplicate instead of a raw SQL
  error, and accepts the daily limit as text.
- The web UI no longer acts as the first tenant alphabetically after visiting My models; the tenant list refreshes after
  a tenant is created.
- Updating a shared model through `POST /v1/providers` without an `api_key` no longer erases its stored key.
- Web UI errors stay on screen longer, can be dismissed, and network failures, timeouts and proxy error pages are explained.

## [2.3.0] - 2026-12-09

### Fixed
- Empty lists are sent as `[]` instead of `null`, which broke parts of the web UI.

## [2.2.0] - 2026-12-07

### Added
- Verified answers: `verify` (CLI `-verify`, form field `verify`) on knowledge-base questions. Code checks that the answer
  cites its sources and that every number in it appears in the cited text; a failing answer is replaced by
  `verify_fallback` and kept in `rejected_answer`. `rag.VerifyAnswer` and `rag.UnsupportedNumbers` are exported for
  use on your own text.

## [2.1.0] - 2026-12-06

### Added
- The `airouter` command loads a `.env` file from the current directory at start (`serve` and all other
  commands), so keys and `AIROUTER_ADMIN_TOKEN` no longer have to be exported by hand. Variables already
  set in the environment win; `PATH`, `HOME`, `LD_*` and similar names are ignored; `AIROUTER_ENV_FILE`
  chooses another file or `off` turns it off. `serve` says how many variables it loaded and warns when
  the file can be read by other users. The Go library never reads it.
- `AIROUTER_RAG=off` turns knowledge bases off; `AIROUTER_RAG_CACHE_MB` sets the search cache size.
- Knowledge bases: custom labels on files with filtered search, optional reranking, follow-up
  question rewriting, adding web pages by address (with private-network protection), a built-in
  PDF reader with OCR for scanned pages (tesseract or a vision model), a Qdrant vector backend, and
  real token streaming for `/v1/rag/query` (`"stream": true`) and `Request.OnToken`. See `docs/RAG.md`.
- `airouter version` (also `-v` / `--version`) prints the build version.
- Prebuilt archives for Linux, macOS and Windows with checksums and provenance attestations, and a multi-arch Docker image.

### Fixed
- Knowledge bases: the search cache dropped every knowledge base once 12 were loaded; it now evicts
  the least recently used one and respects a memory budget (`AIROUTER_RAG_CACHE_MB`). Many searches of
  a knowledge base that is not loaded yet now share one load.
- Knowledge bases with Qdrant: replacing a file deleted its earlier copy before the new vectors were
  stored, so a Qdrant failure lost the file. The earlier copy now stays until the new one is stored.
- Knowledge bases: a PDF of 15 MB could make the built-in reader decode gigabytes (26 seconds, 37 GB
  of allocation). Decoded data is now limited per stream and per file, reading has a time limit, and a
  damaged file cannot crash the caller.
- Knowledge bases: adding a page by address did not block IPv6 addresses that carry a private IPv4
  address (NAT64, 6to4, Teredo, IPv4-compatible) or the reserved 192.0.0.0/24 and 198.18.0.0/15.
- Knowledge bases: a long question or spoken answer was cut at a byte count and could end in half a
  character, sending invalid UTF-8 to the embedding and speech providers.
- Knowledge bases: keyword search dropped Hindi and other Indic words (cut at their vowel signs), did not
  match Arabic/Urdu text with and without short-vowel marks, and treated Chinese, Japanese and Thai
  sentences as one word.
- Knowledge bases: a rate-limited or failed embedding batch lost the whole upload; it is now retried,
  waiting for the provider's retry time when it is short.
- Knowledge bases: a cancelled search was answered with keywords only instead of an error; `instructions`
  had no size limit.
- `-X main.version=…` was a no-op because `main.version` did not exist; release
  binaries now report their real version.

### Changed
- Dockerfile now cross-compiles for the requested target arch (previously always amd64) and has a `HEALTHCHECK`.

## [1.0.0]

- Initial public release.

[Unreleased]: https://github.com/mrmhthegreat/airouter/compare/v2.4.0...HEAD
[2.4.0]: https://github.com/mrmhthegreat/airouter/compare/v2.3.0...v2.4.0
[2.3.0]: https://github.com/mrmhthegreat/airouter/compare/v2.2.0...v2.3.0
[2.2.0]: https://github.com/mrmhthegreat/airouter/compare/v2.1.0...v2.2.0
[2.1.0]: https://github.com/mrmhthegreat/airouter/compare/v1.2.0...v2.1.0
[1.0.0]: https://github.com/mrmhthegreat/airouter/releases/tag/v1.0.0
