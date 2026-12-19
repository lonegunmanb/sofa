# Tasks: Slice 215b — Decouple Callers from `internal/legacy` Types

> TDD ordering: add failing boundary/compatibility tests first, then relocate DTOs and
> mechanically rewire imports, then run full gates.

- [ ] T001 Inventory every non-legacy `internal/legacy/...` import and referenced symbol; record the exact `## Old-Path Parity Table` in `plan.md` before production edits.
- [ ] T002 Add failing boundary test asserting zero `internal/legacy/` imports outside `internal/legacy/**` (and zero `sofa/internal` imports under `nib/**`).
- [ ] T003 Add failing DTO compatibility and negative tests for moved legacy DTOs (JSON field/tag round-trip, invalid/stale decision/interjection rejection, sidecar/config summary compatibility).
- [ ] T004 Move shared node DTOs/constants/errors from `internal/legacy/node/types.go` to canonical destination package(s), preserving tags/methods, and keep legacy compiling.
- [ ] T005 Move shared daemon/executor DTOs from `internal/legacy/worker/{daemon,executor}` to canonical destination package(s), preserving tags/methods, and keep legacy compiling.
- [ ] T006 Rewire `internal/actor/{run,merge,mergeapi,gen/merge}` to canonical packages and remove all `internal/legacy/...` references.
- [ ] T007 Rewire `internal/server`, `internal/mcpserver`, `internal/cli`, `internal/uidemo`, and `internal/examples/minimal_domain` to canonical packages.
- [ ] T008 Rewire `internal/worker/runner`, `internal/trap/spec`, `internal/action/runtime`, `internal/git`, and all non-legacy tests; update/remove transitional `alias_nib.go` legacy imports.
- [ ] T009 Verify `rg` zero legacy references outside `internal/legacy/**` and `go build ./...` green.
- [ ] T010 Verify negative/compat tests, targeted package tests with `-race`, `go run ./cmd/nibboundary ./nib/...`, and `go run scripts/check-go-quality.go`.
- [ ] T011 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`, then complete the slice.
