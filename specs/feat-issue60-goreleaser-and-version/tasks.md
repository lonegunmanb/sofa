# Tasks: GoReleaser release pipeline and built-in version surface

## Story 1 — Version metadata

- [x] T001 Add failing tests for default/injected `internal/version` values, `Info`, and `String`.
- [x] T002 Implement `internal/version/version.go`.
- [x] T003 Add failing CLI tests for `root.Version`, `sofa --version`, `sofa version`, and
  `sofa version --json`.
- [x] T004 Wire `root.Version` and the `version` subcommand.

## Story 2 — Server version API

- [x] T005 Add failing tests proving `/healthz` keeps `status` and gains `version`, and
  `/api/v1/version` returns the full build info.
- [x] T006 Implement the handlers and public route.

## Story 3 — Installer limits

- [x] T007 Add a failing test pinning 512 MiB per-entry and 1 GiB total defaults.
- [x] T008 Raise `DefaultMaxSingleFileBytes` and `DefaultMaxTotalBytes`.

## Story 4 — Self-contained plugin ZIP packager

- [x] T009 Add failing tests for plugin selection/target validation, release archive names, and
  executable-bit preservation in non-Windows ZIPs.
- [x] T010 Implement `scripts/package-release-plugins.go` around the existing bundlers.

## Story 5 — Release configuration

- [x] T011 Add failing YAML validation tests for `.goreleaser.yaml` and
  `.github/workflows/release.yml`.
- [x] T012 Add the GoReleaser v2 config and tag/manual release workflow.

## Story 6 — Verification

- [x] T013 Run focused tests plus `go run ./scripts/check-go-quality.go`.
- [x] T014 Write `/.sofa/artifacts/summary.md` with evidence.
