# Tasks: Slice 215c — Delete `internal/legacy` Stack and Transitional Aliases

> TDD ordering: establish boundary/compat tests first, then delete legacy stack and rewire
> production/example/test callers, then run full gates. All tasks completed.

- [x] T001 Inventory every legacy importer, alias bridge, and legacy test helper; record the `## Old-Path Parity Table` in `plan.md` before production edits.
- [x] T002 Tighten boundary tests (`TestSlice215cNoLegacyStackOrAliases`, `TestSlice215bNoNibInternalImports`) asserting deleted paths are absent, zero Go source references legacy prefixes, and `nib/` never imports `sofa/internal`.
- [x] T003 Migrate `internal/cli/worker_cmd.go` `sofa worker` to `nib/worker.TaskWorker` + `nib/worker/executor.BuiltinExecutor` (`SofaWorkerExecutor`/`SofaMergeTaskExecutor`) through injectable `workerRuntimeOptions` / `workerDaemonNew` seam; preserve all flags, env precedence, validation-before-side-effects, and shutdown behavior.
- [x] T004 Migrate `internal/cli/server_cmd.go` `server --dev` embedded worker/control plane to the same nib worker + generated actor registration; remove legacy `WorkerDaemon`/`NodeActor` factories; preserve capacity/taint/device/device-health option capture.
- [x] T005 Delete `internal/legacy/node/`, `internal/legacy/worker/`, `internal/legacybridge/`, `internal/cli/alias_nib.go`, `internal/examples/minimal_domain/alias_nib.go`, and `internal/server/alias_nib.go`; verify 215c-named alias files remain absent.
- [x] T006 Migrate `internal/examples/minimal_domain` onto canonical `newMiniNodeActor`/`newMiniWorkerDaemon` components backed by `internal/actor/run` DTOs; keep `TestMinimalDomainEndToEnd` and the slice215c QC matrix green.
- [x] T007 Migrate legacy-bridge tests in `internal/actor/run`, `internal/server`, and `internal/worker/runner` to canonical seams: `SofaWorkerExecutor` + `TaskWorker`/nib server integration harnesses, canonical restart recovery integration test, and scenario06 emitting harness events (including reasoning-gate truncation) instead of the deleted daemon archive.
- [x] T008 Update `internal/actor/run/legacy_decouple_215b_test.go` and `tests/arch/testdata/nib_dependency_snapshot.json` to enforce post-215c state.
- [x] T009 Retain/verify negative/adversarial and backward-compatibility tests for CLI validation-before-side-effects, worker capacity/device/health capture, Dapr env restoration, decision validation, rerun/rework idempotency, and checkpoint/epoch fencing.
- [x] T010 Update `scripts/deadcode-allowlist.txt` (remove stale legacy entries, justify post-deletion runtime/test-only surface) and neutral fixture path in `internal/gatequality/deadcode_test.go`; ensure `check-go-quality.go` passes.
- [x] T011 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`, verify repo-wide legacy reference count is zero, and mark all tasks `[x]`.
- [x] T012 Run `gofmt`, `go build ./...`, `go test ./... -count=1`, integration compile checks, targeted scenario06 integration test, `nibboundary`, `hookspurity`, and `check-go-quality.go` until all green.
