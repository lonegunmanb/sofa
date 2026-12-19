# Tasks: Slice 215b — Decouple Callers from `internal/legacy` Types

> TDD ordering: add failing boundary/compatibility tests first, then relocate DTOs and
> mechanically rewire imports, then run full gates.

- [x] T001 Inventory every non-legacy `internal/legacy/...` import and referenced symbol; record the exact `## Old-Path Parity Table` in `plan.md` before production edits.
- [x] T002 Add failing boundary test asserting zero `internal/legacy/` imports outside `internal/legacy/**` and `*/alias_nib.go`, and zero `sofa/internal` imports under `nib/**` (`TestSlice215bNoLegacyImportsOutsideLegacy`, `TestSlice215bNoNibInternalImports` in `internal/actor/run/legacy_decouple_215b_test.go`).
- [x] T003 Add DTO compatibility and negative/adversarial tests in `internal/actor/run/node_compat_215b_test.go` and `internal/worker/runner/legacy_decouple_215b_test.go`:
  - `TestSlice215bDecisionCardJSONCompat` — full field/JSON-tag/`omitempty` round-trip and rerun stability for `DecisionCard`;
  - `TestSlice215bLegacyNodePayloadDecodesIntoCanonicalDTOs` — legacy `GetNodeStateResp`, `SubmitDecisionReq`, `EnqueueInterjectionReq` payload decoding and idempotent re-marshal;
  - `TestSlice215bWorkerConfigSummaryJSONCompat` — `WorkerConfigSummary` and nested summaries JSON parity;
  - `TestSlice215bNodeActorIDEncodingNegativeAndRerun` — deterministic encoding and malformed-ID rejection with `ErrInvalidActorID`;
  - `TestSlice215bNodeDecisionAndInterjectionNegativePaths` — invalid interjection inputs, pending-trap chat bypass rejection, invalid option and feedback-required rejection (`ErrInvalidDecision`/`ErrInvalidInput`), actionable acceptance, duplicate/stale card replay rejection with `ErrInvalidDecision`, stale-epoch outcome rejection, and terminal-state interjection rejection with `ErrInvalidState`;
  - `TestSlice215bSidecarDTOJSONCompat`, `TestSlice215bLegacySidecarPayloadDecodesIntoCanonicalDTOs`, `TestSlice215bSidecarBusinessErrorCompat`, `TestSlice215bExecutorDTOJSONCompat`, `TestSlice215bDaemonDTOJSONCompat`, `TestSlice215bWireConstantsPreserved` — sidecar/executor/daemon DTO wire compatibility, fail-closed business error behavior, and wire-constant preservation.
- [x] T004 Move shared node DTOs/constants/errors from `internal/legacy/node/{types.go,node_domain.go,config_summary.go,control_plane_client.go,actor.go}` to `internal/actor/run` (`node_types.go`, `node_domain.go`, `node_config_summary.go`, `node_client_stub.go`, `node_control_plane_client.go`, `node_dto_core.go`), preserving tags/methods, and keep legacy compiling via thin aliases.
- [x] T005 Move shared daemon/executor DTOs from `internal/legacy/worker/{daemon,executor}` to canonical destinations (`internal/worker/runner/daemon_*.go`, `internal/worker/runner/executor_*.go`, `internal/git/executor.go`, `internal/action/runtime/container.go`, `internal/trap/spec/rework.go`), preserving tags/methods, and keep legacy compiling.
- [x] T006 Rewire `internal/actor/{run,merge,mergeapi,gen/merge}` to canonical packages and remove all `internal/legacy/...` references.
- [x] T007 Rewire `internal/server`, `internal/mcpserver`, `internal/cli`, `internal/uidemo`, and `internal/examples/minimal_domain` to canonical packages (only explicit transitional constructor `*/alias_nib.go` bridges remain).
- [x] T008 Rewire `internal/worker/runner`, `internal/trap/spec`, `internal/action/runtime`, `internal/git`, and all non-legacy tests; deleted `internal/action/runtime/alias_nib.go`, `internal/git/alias_nib.go`, and `internal/worker/runner/alias_nib.go` legacy aliases.
- [x] T009 Verify `rg` zero legacy references outside `internal/legacy/**` and `*/alias_nib.go`, zero `sofa/internal` imports in `nib/**`, and `go build ./...` green.
- [x] T010 Verify negative/compat tests, targeted package tests with `-race`, `golangci-lint` on changed packages, `go vet`, `go run ./cmd/nibboundary ./nib/...`, and all acceptance package suites pass.
- [x] T011 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`, then complete the slice.
