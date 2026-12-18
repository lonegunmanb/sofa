# Tasks: Dapr host durability, log persistence, and child supervision

**Feature**: `specs/fix-issue103-daprhost-durability/`

Legend: `[P]` = parallelisable with sibling test tasks. Every RED test task precedes the implementation task that makes it pass.

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md`, `plan.md` (with `## Old-Path Parity Table`), and `tasks.md` before production edits.
- [x] T002 Capture the red baseline by running `go test ./nib/daprhost -count=1`.

## Phase 2 — RED tests (negative, rerun/compat, supervision)

- [x] T003 [P] `nib/daprhost/components_test.go`: assert `state.sqlite` keeps `connectionString`, `actorStateStore`, `primaryEncryptionKey`, `secretStore` and adds `timeout: 10s`, `busyTimeout: 5s`. (RED: assertions failed on missing `timeout`/`busyTimeout`.)
- [x] T004 [P] `nib/daprhost/components_test.go`: assert `nameresolution.sqlite` keeps `connectionString` and adds `timeout: 10s`, `busyTimeout: 5s`, `updateInterval: 30s`, `cleanupInterval: 0s`; validate Dapr duration rules (`timeout >= 1s`, whole-second `updateInterval`, `updateInterval - timeout >= 1s`). (RED: assertions failed on missing config keys.)
- [x] T005 [P] `nib/daprhost/manager_test.go` (isolation/boundary negative): fake child writes stdout/stderr to persistent bounded raw capture `daprd.stderr.log`/`scheduler.stderr.log` with `0600` permissions; Start failure on unopenable raw log path returns an error and leaks no process/handle; child exiting prematurely during Start returns a Start error instead of firing a post-Start Watch error.
- [x] T006 [P] `nib/daprhost/manager_test.go` (rerun/epoch/idempotency): logs append cleanly across Stop/Start reruns; Stop is idempotent; intentional Stop never emits on `Watch()`; a stale log from a previous run does not replace current-run tail; a previous unexpected-exit error is not replayed on a fresh Start.
- [x] T007 [P] `nib/daprhost/manager_test.go` (supervision): unexpected `daprd` exit after `Start()` sends exactly one error on `Watch()` containing child name, exit code, and bounded log tail; unexpected `scheduler` exit similarly reports scheduler; no goroutine/process leaks after Stop.
- [x] T008 Run `go test ./nib/daprhost -run 'Test(StateStoreManifest|NameResolutionConfig|Manager.*)' -count=1` and record RED failures. (RED: new component assertions and `Watch`/`logFile` compile references failed before implementation.)
- [x] T009 [P] CLI supervision tests: verify the managed server/worker/dev supervision path returns the child error and logs the fatal child exit instead of waiting forever; assert existing flags/options remain accepted.

## Phase 3 — GREEN implementation

- [x] T010 `nib/daprhost/components.go`: add `timeout`/`busyTimeout` to `state.sqlite`, and `timeout`/`busyTimeout`/`updateInterval`/`cleanupInterval` to `nameresolution.sqlite` while preserving all existing metadata/auth.
- [x] T011 `nib/daprhost/manager.go`: pass Dapr native rotation flags (`--log-file=<stateDir>/{daprd,scheduler}.log`, `--log-file-max-size=20`, `--log-file-max-backups=3`, `--log-file-max-age=7`) for both children and capture raw stdout/stderr separately in bounded/rotated `<stateDir>/{daprd,scheduler}.stderr.log` (20 MiB, 3 backups, 7 days, `0600`).
- [x] T012 `nib/daprhost/manager.go`: close raw capture handles cleanly on child exit and `Stop()`; drain child output before reporting exit and keep bounded 64 KiB diagnostic tails with native-log fallback.
- [x] T013 `nib/daprhost/manager.go`: add `Watch() <-chan error` and post-`Start` supervisor for both children with exit code + log tail; suppress on intentional `Stop()`.
- [x] T014 `internal/cli/server_cmd.go`: wire `--dev` mode to `mgr.Watch()`, log fatal child exit with tail, and exit cleanly.
- [x] T015 `cmd/nib/server_cmd.go` and `cmd/nib/worker_cmd.go`: wire managed `daprhost.Manager.Watch()` supervision and clean shutdown.
- [x] T016 Targeted tests green: `go test ./nib/daprhost -count=1` and CLI supervision tests. (GREEN: `nib/daprhost` 11.781s; `internal/cli` + `cmd/nib` supervision tests pass.)

## Phase 4 — Verification and closure

- [x] T017 Run `gofmt -w` on changed Go files and `gopls check` diagnostics.
- [x] T018 Run `go test -race -count=1 ./nib/daprhost ./internal/cli ./cmd/nib`.
- [x] T019 Run `golangci-lint run ./nib/daprhost/... ./internal/cli/... ./cmd/nib/...`.
- [x] T020 Run `go run ./cmd/nibboundary ./nib/...`.
- [x] T021 Inspect `git diff --stat` and verify every Old-Path Parity Table row is wired.
- [x] T022 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`, then call `sofa_complete_work`.

## Phase 5 — QC Round 1 remediation (Issue #103 native rotation + bounded raw capture)

- [x] T023 [P] `nib/daprhost/manager_test.go`: table-driven `TestManager_NativeLogRotationArgsForBothChildren` asserts both `daprd` and `scheduler` command args contain `--log-file=<stateDir>/<role>.log`, `--log-file-max-size=20`, `--log-file-max-backups=3`, and `--log-file-max-age=7` with a `stateDir` containing spaces. (QC-001 RED observed in Round 1 audit; GREEN now.)
- [x] T024 [P] `nib/daprhost/manager_test.go`: table-driven `TestManager_RawCaptureForBothChildren` drives 21 MiB stdout plus `fatal error: qc103-<ROLE>-raw-stderr` stderr for both roles and asserts `<stateDir>/<role>.stderr.log` retains `-TAIL-MARKER` and the fatal stderr text. (QC-002 RED observed in Round 1 audit; GREEN now.)
- [x] T025 [P] `nib/daprhost/manager_test.go`: sustained-output and age-pruning tests lock the raw retention policy: each retained file <= 20 MiB, at most 3 backups, total <= 80 MiB per child, final stdout/stderr panic markers retained, backups older than 7 days pruned, `0600` permissions, idempotent close and `os.ErrClosed` after close.
- [x] T026 `nib/daprhost/log_rotation.go` + `nib/daprhost/manager.go`: implement `rotatingLogFile` (append-on-open, rotate-before-exceed, timestamped backups, count+age pruning, cross-file bounded `Tail`) and wire native `--log-file*` flags into `buildDaprdArgs` and scheduler args; keep raw capture separate from native logs.
- [x] T027 Align `spec.md`, `plan.md` Old-Path Parity Table, and tests with the original Issue #103 logging contract while preserving SQLite hardening and child supervision.
- [x] T028 Final verification: `go test -race -count=1 ./nib/daprhost`, `golangci-lint run ./nib/daprhost/...`, `go run ./cmd/nibboundary ./nib/...`; update `/.sofa/artifacts/summary.md` and call `sofa_complete_work`.
