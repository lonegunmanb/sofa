# Tasks: Slice 215c — Delete `internal/legacy` Stack and Transitional Aliases

> TDD ordering: add/adjust boundary and compatibility tests first, then delete legacy
> stack and rewire production/example/test callers, then run full gates.

- [x] T001 Inventory every `internal/legacy` importer, alias bridge, and legacy test helper; record the `## Old-Path Parity Table` in `plan.md` before production edits.
- [x] T002 Add/tighten failing boundary tests: `TestSlice215cNoLegacyReferences` asserting zero legacy references and zero `nib/` → `sofa/internal` imports; include negative cases for both inventory scans.
- [x] T003 Migrate `internal/cli/worker_cmd.go` to `nib/worker.TaskWorker` + `SofaWorkerExecutor`/`SofaMergeTaskExecutor` through an injectable `workerRuntimeOptions` seam; preserve all CLI flags, env precedence, validation-before-side-effects, and startup/shutdown semantics.
- [x] T004 Migrate `internal/cli/server_cmd.go` `--dev` embedded worker to the same seam and remove legacy `newDevWorkerDaemon`/`newDevNodeExecutor`/`newLegacyNodeActor` registration; keep `--dev` capacity/taints/devices/device-probe option capture behavior.
- [x] T005 Delete `internal/legacy/node/`, `internal/legacy/worker/`, `internal/legacybridge/`, `internal/cli/alias_nib.go`, `internal/examples/minimal_domain/alias_nib.go`, and `internal/server/alias_nib.go`; verify the three 215c-named alias files remain absent.
- [x] T006 Migrate `internal/examples/minimal_domain` off legacy `NodeActor`/`WorkerDaemon` to canonical `nib` stack components; keep `TestMinimalDomainEndToEnd` passing end-to-end (decision response, board interjection, pause/resume, checkpoint, artifacts, outputs).
- [x] T007 Migrate/prune legacy-bridge test usages in `internal/actor/run`, `internal/server`, and `internal/worker/runner`: keep new-architecture compat/negative tests, remove legacy-only assertions, and ensure default + integration-tagged files no longer reference deleted bridge.
- [x] T008 Update `internal/actor/run/legacy_decouple_215b_test.go` and `tests/arch` snapshot if needed so boundary/architecture tests enforce post-215c state.
- [x] T009 Add focused negative/adversarial regression tests for migrated worker startup wiring: invalid flags fail closed before side effects, `sofa worker`/`server --dev` capture capacity/labels/devices/taints/device-probe correctly, and rerun-stable CLI/JSON behavior remains backward compatible.
- [x] T010 Run and fix `gofmt`, targeted `go test -race -count=1` per changed package, `go test ./... -count=1`, `go run ./cmd/nibboundary ./nib/...`, `go run ./cmd/hookspurity ./nib/...`, and `go run scripts/check-go-quality.go` until all green.
- [x] T012 Reconcile `main` merge (PR #113): unify duplicated `nib/worker` sidecar handlers so live-opener workers use 215c `SidecarManager` while no-opener workers retain PR #113 stateless registry projection with exact owner matching; restore fail-closed `ClosedSidecarOpener` in `internal/worker/runner/sofa_sidecar_bridge.go`; remove stale `internal/legacy/*` deadcode allowlist entries, append justified Stage-2 runtime/test-seam exceptions for the post-215c reachable set, and neutralize deadcode test fixture paths.
- [x] T011 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`, verify repo-wide legacy reference count is zero, and mark all tasks `[x]`.
