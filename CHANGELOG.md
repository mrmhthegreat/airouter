# Changelog

All notable changes to this project are documented here.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the
project adheres to [Semantic Versioning](https://semver.org/).

## [2.2.0]

### Added
- Verified answers: `verify` (CLI `-verify`, form field `verify`) on knowledge-base questions. Code checks that the answer
  cites its sources and that every number in it appears in the cited text; a failing answer is replaced by
  `verify_fallback` and kept in `rejected_answer`. `rag.VerifyAnswer` and `rag.UnsupportedNumbers` are exported for
  use on your own text.

## [2.1.0]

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
- Release pipeline (`release.yml` + `.goreleaser.yaml`): multi-platform archives,
  `checksums.txt`, build-provenance attestations and a multi-arch image on GHCR.
- Lint job (golangci-lint, `gofmt`, `go mod tidy` check) and coverage artifact in CI.
- Conventional-Commit PR title check.
- GitHub issue forms, PR template, `CODEOWNERS`, `SUPPORT.md`, `.editorconfig`,
  `docker-compose.yml`, Dependabot for Docker base images, `docs/RELEASING.md`.
- `make lint` and `make cover`.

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
- Broken Release badge in the README.
- Stale project-layout sections in README and CONTRIBUTING.
- `SECURITY.md` pointed to a placeholder email and a non-existent `airouter -v`;
  it now uses GitHub private vulnerability reporting and `airouter version`.

### Changed
- Dockerfile now cross-compiles for the requested target arch (previously always amd64) and has a `HEALTHCHECK`.
- Releases are now produced by `release.yml` instead of the CI workflow.

## [1.0.0]

- Initial public release.

[Unreleased]: https://github.com/mrmhthegreat/airouter/compare/v1.0.0...HEAD
[1.0.0]: https://github.com/mrmhthegreat/airouter/releases/tag/v1.0.0
