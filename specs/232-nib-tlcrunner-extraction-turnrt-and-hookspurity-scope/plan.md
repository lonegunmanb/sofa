# Implementation Plan: Slice 232

## Approach

1. **Spec-first**: write `spec.md`, this `plan.md` with the parity table below, and `tasks.md` before touching production code.
2. **TLC runner extraction**:
   - Move the existing pure-stdlib implementation verbatim into `nib/tlcrunner/runner.go` and `nib/tlcrunner/smart.go`.
   - Copy `fallback_test.go` and `smart_test.go` into `nib/tlcrunner/` and point their imports at `github.com/lonegunmanb/sofa/nib/tlcrunner`.
   - Keep `internal/tlcrunner` tests untouched; they validate the alias layer.
   - Replace `internal/tlcrunner/runner.go` and `smart.go` with real Go type aliases, constant aliases, and thin function forwarders to `nib/tlcrunner`.
   - Switch `cmd/sofa-spec-gen/main.go` import to `nib/tlcrunner`.
3. **`nib/turnrt`**:
   - Implement `Machine[TCtrl, TDom]` with `turnMu sync.Mutex`, `Turn` working snapshot, `Cut`/`CutValue` unlock-relock-refresh cut point, registered action handlers, asynchronous FIFO wake queue with one dedicated worker goroutine, idempotent `Close` with `sync.Once` + `workerDone` reaping, and `Snapshot()`.
   - Use defensive copies through optional clone callbacks in `Config`, nil-map initialization, and comma-ok lookup; return `ErrClosed`/`ErrUnknownAction`/`ErrDuplicateAction`.
   - Provide `trace_nop.go` (`!with_tla`) and `trace_tla.go` (`with_tla`) mirroring `nib/actorrt` NDJSON/env behavior.
   - Write red-first tests covering async WakeSelf `<10ms` non-blocking, Effects cutpoint interleaving/refresh, worker reaping via unexported done channel, race-free concurrency, adversarial cases, and a `with_tla` trace test.
4. **`hookspurity` scope**:
   - Extend `isTargetDomainPkg` path predicate for `/nib/session/` and `/nib/harness/`; update package/Analyzer docs.
   - Add positive and near-miss negative scratch tests in `analyzer_test.go`.
5. **Verification**: gofmt, targeted race tests, with_tla and formal tag compilation, golangci-lint on changed packages, `nibboundary`, `hookspurity`, `verify-tla.sh` (no force), `check-go-quality.go`.

## Old-Path Parity Table

Every pre-existing `internal/tlcrunner` exported symbol and external contract must remain available with identical signature/semantics.

| Old surface (`internal/tlcrunner`) | New owner (`nib/tlcrunner`) | Internal compatibility form | Production caller / test coverage |
| --- | --- | --- | --- |
| `const JarRelPath`, `JarMountPath`, `GeneratedRelDir`, `LockRelPath`, `DefaultImage`, `DefaultMaxHeap`, `DefaultWorkers`, `WorkDirMountPath`, `MetaDirMountPath`, `RuntimeEnv` | same consts in `nib/tlcrunner/runner.go` | const aliases in `internal/tlcrunner/runner.go` | `cmd/sofa-spec-gen` runners, `internal/tlcrunner/fallback_test.go`, migrated nib tests |
| `type CommandRunner interface`, `type OSRunner struct{}` + `Run`, `LookPath` | same in `nib/tlcrunner/runner.go` | type aliases in `internal/tlcrunner/runner.go` | `Runner.Cmd`, fallback/smart tests |
| `type ContainerRuntime` + `IsLocal()` | same in `nib/tlcrunner/runner.go` | type alias in `internal/tlcrunner/runner.go` | `DetectRuntime`, `Runner.Verify`, fallback tests |
| `FindRepoRoot()`, `FindRepoRootFrom(start string)` | same in `nib/tlcrunner/runner.go` | thin forwarders in `internal/tlcrunner/runner.go` | `cmd/sofa-spec-gen/main.go` calls; formal tests |
| `DetectRuntime(look func(string) (string, error))` | same in `nib/tlcrunner/runner.go` | thin forwarder in `internal/tlcrunner/runner.go` | fallback tests (`SOFA_TLC_RUNNER` env matrix) |
| `type Runner struct{RepoRoot,Image,MaxHeap,Workers,Runtime,Cmd}` + `Verify` | same in `nib/tlcrunner/runner.go` | type alias in `internal/tlcrunner/runner.go` | `cmd/sofa-spec-gen/tla.go`, formal tests, fallback test |
| `type Result struct{Model,ExitCode,DistinctStates,Stdout,Stderr,Duration}` | same in `nib/tlcrunner/runner.go` | type alias in `internal/tlcrunner/runner.go` | `SmartRunner`, cmd spec-gen, formal tests |
| `FileSHA256(path string)` | same in `nib/tlcrunner/runner.go` | thin forwarder in `internal/tlcrunner/runner.go` | `cmd/sofa-spec-gen`, lock verification |
| `type ModelArtifact` + `Fingerprint()` | same in `nib/tlcrunner/smart.go` | type alias in `internal/tlcrunner/smart.go` | `cmd/sofa-spec-gen`, `SmartRunner`, formal tests |
| `ComputeModelArtifactSHA256(tla, cfg []byte)` | same in `nib/tlcrunner/smart.go` | thin forwarder in `internal/tlcrunner/runner.go` | `CheckDiskDrift`, cmd spec-gen, smart tests |
| `type LockModel`, `type Lock` + `Marshal()` | same in `nib/tlcrunner/smart.go` | type aliases in `internal/tlcrunner/smart.go` | `proofs.lock.json`, `cmd/sofa-spec-gen`, smart tests |
| `ParseLock(raw []byte)`, `LoadLock(path string)`, `SaveLock(path string, lock)` | same in `nib/tlcrunner/smart.go` | thin forwarders in `internal/tlcrunner/smart.go` | cmd spec-gen, smart tests |
| `type Decision`, `const SkipMessage`, `type SelectOptions` | same in `nib/tlcrunner/smart.go` | aliases in `internal/tlcrunner/smart.go` | `SelectAffectedModels`, cmd/smart tests |
| `SelectAffectedModels`, `AffectedModelNames` | same in `nib/tlcrunner/smart.go` | thin forwarders in `internal/tlcrunner/smart.go` | cmd spec-gen incremental skip/verify, smart tests |
| `CheckDiskDrift`, `CheckDrift`, `CheckModelDrift`, `CheckNoStaleRecords` | same in `nib/tlcrunner/smart.go` | thin forwarders in `internal/tlcrunner/smart.go` | `--check-lock` production gate, smart tests |
| `UpdateLock(models, results, tla2toolsSHA)` | same in `nib/tlcrunner/smart.go` | thin forwarder in `internal/tlcrunner/smart.go` | `--update-lock`, smart tests |
| `type Verifier`, `type SmartRunner`, `type Report` + `Execute` | same in `nib/tlcrunner/smart.go` | type aliases in `internal/tlcrunner/smart.go` | cmd spec-gen, smart tests |
| `cmd/sofa-spec-gen/main.go` import path `internal/tlcrunner` | imports `github.com/lonegunmanb/sofa/nib/tlcrunner` | n/a | `FindRepoRoot` call sites at `main.go` (~219, ~306) |
| `hookspurity` target predicate for actor domain paths | unchanged plus `/nib/session/` and `/nib/harness/` | n/a | existing + new scope tests |
| `hookspurity` HP001–HP005 templates/rules | unchanged | n/a | full `analyzer_test.go` matrix |

## Risks & Mitigations
- **Hidden unexported test dependencies**: `internal/tlcrunner` tests are external `tlcrunner_test`; verified they only use exported symbols. Internal tests stay to pin alias parity.
- **Goroutine leak on Close**: worker done channel + `WaitGroup`; test asserts `workerDone` closes and `PublishWake` returns false after Close.
- **Deadlock on WakeSelf / Close racing effects**: `PublishWake` only appends under a tiny queue mutex and signals a buffered channel; dedicated worker calls `Run` separately. `Run` uses `lifecycleMu` only for admission/closed-state tracking and an `inFlight` wait group; `Close` marks closed and releases `lifecycleMu` before waiting, so an effect callback re-entering `Run` promptly receives `ErrClosed` instead of blocking behind a pending writer.
- **Holding lock across effect**: `Cut` commits then unlocks before callback; uses defer to always re-lock and refresh snapshot even on error/panic; `Run`'s deferred unlock is gated on `Turn.locked`.
- **Trace build tags**: same file naming/build constraints as `nib/actorrt`; verify both default and `-tags with_tla`.
- **funlen/gocognit**: keep worker loop, cut logic, and commit/trace helpers small and single-purpose.
