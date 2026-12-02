# Changelog

All notable changes to this project are documented here.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the
project adheres to [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added
- `airouter version` (also `-v` / `--version`) prints the build version.
- Release pipeline (`release.yml` + `.goreleaser.yaml`): multi-platform archives,
  `checksums.txt`, build-provenance attestations and a multi-arch image on GHCR.
- Lint job (golangci-lint, `gofmt`, `go mod tidy` check) and coverage artifact in CI.
- Conventional-Commit PR title check.
- GitHub issue forms, PR template, `CODEOWNERS`, `SUPPORT.md`, `.editorconfig`,
  `docker-compose.yml`, Dependabot for Docker base images, `docs/RELEASING.md`.
- `make lint` and `make cover`.

### Fixed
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
