# Releasing

Releases are automated: pushing a `v*` tag runs `.github/workflows/release.yml`.

## Checklist

1. Make sure `main` is green (CI + Security workflows).
2. In `CHANGELOG.md`, rename **Unreleased** to the new version with today's date,
   add a fresh empty **Unreleased** section, and update the compare links at the bottom.
3. Commit: `git commit -am "chore: release v1.2.0"` and push to `main`.
4. Tag and push:
   ```bash
   git tag -a v1.2.0 -m "v1.2.0"
   git push origin v1.2.0
   ```
5. Watch **Actions → Release**. It publishes:
   - GitHub Release with archives for linux/macOS/windows × amd64/arm64, `checksums.txt`
     and grouped release notes
   - `ghcr.io/mrmhthegreat/airouter:{1.2.0,1.2,latest}` (multi-arch)
   - build-provenance attestations for the archives and the image
6. Tags containing a hyphen (`v1.3.0-rc.1`) are marked pre-release and do not move `latest`.

## Version numbers

Semantic Versioning. Breaking change to the Go API, HTTP API or CLI flags → major.
New backwards-compatible feature → minor. Fixes → patch.

## Verify a download

```bash
sha256sum -c checksums.txt --ignore-missing
gh attestation verify airouter-1.2.0-linux-amd64.tar.gz --repo mrmhthegreat/airouter
```

## Dry run locally

```bash
goreleaser release --snapshot --clean   # builds into dist/, publishes nothing
```

## One-time repo setup

- Settings → Actions → General → Workflow permissions: **Read and write**.
- Settings → Branches: protect `main` and require the **CI**, **Security** and **PR title** checks.
- Settings → Code security: enable Dependabot alerts, secret scanning and private vulnerability reporting.
- Settings → Pages → Source: **GitHub Actions** (used by `docs.yml`).
- Settings → General: enable Discussions (linked from the issue chooser).
- After the first release, set the GHCR package visibility to **Public**.
