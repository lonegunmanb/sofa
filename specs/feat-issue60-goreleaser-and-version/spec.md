# Feature Specification: GoReleaser release pipeline and built-in version surface (Issue #60)

**Feature Directory**: `specs/feat-issue60-goreleaser-and-version/`

**Issue**: GitHub Issue #60 — `feat(release,version): add GoReleaser tag release pipeline for
multi-platform sofa + self-contained plugins and built-in version command`

## Problem

`sofa` has no build-version metadata surface and no tag-driven release pipeline. Operators cannot
ask a binary or a running server which version/commit/date it is, and there is no reproducible way
to publish multi-platform `sofa` archives together with the self-contained harness plugins.

## Requirements

- **FR-1 Version package**: `internal/version` exposes injectable package variables
  `Version = "dev"`, `Commit = "none"`, `Date = "unknown"`, a `BuildInfo` struct, `Info()`, and a
  human-readable `String()`.
- **FR-2 CLI**: `sofa --version` prints the injected version. `sofa version` prints
  `sofa <version> (commit=<commit>, date=<date>)`; `sofa version --json` prints exactly
  `{"version":"...","commit":"...","date":"..."}`.
- **FR-3 Server API**: `GET /healthz` keeps `{"status":"ok"}` and adds `"version"`. A new public
  `GET /api/v1/version` returns the full `{"version","commit","date"}` object.
- **FR-4 Installer limits**: the plugin archive defaults become 512 MiB per file and 1 GiB total so
  the ~278.5 MiB self-contained Codex ZIP extracts cleanly.
- **FR-5 Release packager**: `scripts/package-release-plugins.go` drives the existing copilot,
  codex, and claude self-contained bundlers and emits
  `sofa-harness-<name>_<os>_<arch>.zip` under `-out` (default `dist/plugins`). POSIX executable bits
  survive in ZIP `external_attr` for non-Windows targets.
- **FR-6 GoReleaser + GitHub Actions**: `.goreleaser.yaml` (schema `version: 2`) builds `./cmd/sofa`
  for linux/darwin/windows × amd64/arm64 with `CGO_ENABLED=0`, injected `-ldflags`, OS-appropriate
  archives, `checksums.txt`, and `dist/plugins/*.zip` release extras. `.github/workflows/release.yml`
  runs on semver tags and manual dispatch, builds every plugin/platform in parallel, then runs
  GoReleaser and build-provenance attestation.

## Acceptance scenarios

1. A default local build reports `dev` through package, CLI, and HTTP surfaces.
2. A `-ldflags -X` build reports the injected release tag/commit/date everywhere.
3. A plugin ZIP entry declared executable extracts as `0755`; ordinary files remain `0644`.
4. The Codex 278.5 MiB archive fits both installer size limits.
5. The checked-in release configuration parses and contains every required platform, flags, archive,
   checksum, extra-file, and workflow trigger/permission entry.

## Out of scope

- Publishing anything from a developer workstation or changing existing plugin protocols.
- Any suspended Stage 7 IM gateway type, actor, or file.
