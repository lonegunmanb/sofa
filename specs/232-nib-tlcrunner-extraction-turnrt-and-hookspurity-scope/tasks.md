# Tasks: Slice 232

## 1. Spec-first artifacts
- [x] Write `spec.md`, `plan.md` (with `## Old-Path Parity Table`), and this `tasks.md` before production edits.

## 2. `nib/tlcrunner` extraction (Red → Green → Refactor)
- [x] R1: Copy `internal/tlcrunner/{runner.go,smart.go}` implementation into `nib/tlcrunner/` (pure stdlib) and migrate `fallback_test.go` / `smart_test.go` with import `github.com/lonegunmanb/sofa/nib/tlcrunner`.
- [x] R1: Verify `go test -count=1 ./nib/tlcrunner/...` passes.
- [x] R2: Replace `internal/tlcrunner/{runner.go,smart.go}` internals with real type aliases/forwarders; verify every symbol in Old-Path Parity Table.
- [x] R2: Verify unchanged `go test -count=1 ./internal/tlcrunner/...` passes through aliases.
- [x] R3: Switch `cmd/sofa-spec-gen/main.go` import to `github.com/lonegunmanb/sofa/nib/tlcrunner` and verify build/tests.

## 3. `nib/turnrt` runtime base (Red-first TDD)
- [x] Add failing `nib/turnrt/runtime_test.go`: action `A` calls `PublishWake("B")`, `B`'s Effects blocks on `ch`; assert A returns in `<10ms`, close `ch` and B completes, `Close()` reaps worker.
- [x] Add failing `nib/turnrt/runtime_test.go`: Effects cut-point unlocks `turnMu`, external action interleaves and mutates state, re-lock refreshes working snapshot; verify interleaving visibility.
- [x] Implement `nib/turnrt/runtime.go` (`Machine[TCtrl, TDom]`, `Turn`, `Cut`/`CutValue`, async FIFO single-worker wake queue, `Run`, `RegisterAction`, `Snapshot`, idempotent `Close`, clone hooks).
- [x] Implement `nib/turnrt/trace_nop.go` (`!with_tla`) and `nib/turnrt/trace_tla.go` (`with_tla`, mutex-serialized NDJSON to `$SOFA_TLA_TRACE_FILE` or stderr).
- [x] Add adversarial/negative table tests: unknown action, nil handler/empty/duplicate registration, error action does not commit uncommitted working state, cut error keeps lock coherent and prior committed state, closed machine rejects Run/PublishWake, double Close, queued wakes FIFO, concurrent race-free turns.
- [x] Verify `go test -race -count=1 ./nib/turnrt/...` and `go test -tags with_tla -count=1 ./nib/turnrt/...` (including NDJSON trace test).
- [x] QC-001 repair: separate short-lived admission/closed-state locking from in-flight tracking so `Close` rejects new admissions promptly without holding the admission lock across Effects; add direct and wake-worker shutdown/effect-callback re-entry regressions and verify `CGO_ENABLED=0`, `-race`, and repeated runs.

## 4. `hookspurity` scope extension
- [x] Add failing positive/negative tests in `tools/linters/hookspurity/analyzer_test.go` for `/nib/session/*/domain` and `/nib/harness/*/domain` plus near-miss exclusions.
- [x] Update `tools/linters/hookspurity/analyzer.go` `isTargetDomainPkg` and docs to include `/nib/session/` and `/nib/harness/` while keeping HP001–HP005 templates untouched.
- [x] Verify `go test -count=1 ./tools/linters/hookspurity/...` and `go run ./cmd/hookspurity ./internal/... ./nib/...`.

## 5. Gates, artifacts, completion
- [x] Run `gofmt` on changed Go files.
- [x] Run targeted `go test -race -count=1` and `golangci-lint run` on changed packages.
- [x] Run `go run ./cmd/nibboundary ./nib/...`.
- [x] Run `bash scripts/verify-tla.sh` without `--force` (executed; exits 1 on pre-existing unrelated `Task.tla`/`contracts/actors/task_spec.go` drift from commit `b1334738`, no slice 232 files or generated lock files modified).
- [x] Run `go run ./scripts/check-go-quality.go`.
- [x] Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
- [x] Tick all tasks `[x]` and call `sofa_complete_work`.
