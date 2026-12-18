# Tasks: Dapr host durability, log persistence, and child supervision

**Feature**: `specs/fix-issue103-daprhost-durability/`

Legend: `[P]` = parallelisable with sibling test tasks. Every RED test task precedes the implementation task that makes it pass.

## Phase 1 — Spec-first artifacts

- [ ] T001 Author `spec.md`, `plan.md` (with `## Old-Path Parity Table`), and `tasks.md` before production edits.
- [ ] T002 Capture the red baseline by running `go test ./nib/daprhost -count=1`.

## Phase 2 — RED tests (negative, rerun/compat, supervision)

- [ ] T003 [P] `nib/daprhost/components_test.go`: assert `state.sqlite` keeps `connectionString`, `actorStateStore`, `primaryEncryptionKey`, `secretStore` and adds `timeout: 10s`, `busyTimeout: 5s`.
- [ ] T004 [P] `nib/daprhost/components_test.go`: assert `nameresolution.sqlite` keeps `connectionString` and adds `timeout: 10s`, `busyTimeout: 5s`, `updateInterval: 30s`, `cleanupInterval: 0s`; validate Dapr duration rules (`timeout >= 1s`, whole-second `updateInterval`, `updateInterval - timeout >= 1s`).
- [ ] T005 [P] `nib/daprhost/manager_test.go` (isolation/boundary negative): fake child writes stdout/stderr to persistent `daprd.log`/`scheduler.log` with `0600` permissions; Start failure on unopenable log path returns an error and leaks no process/handle; child exiting prematurely during Start returns a Start error instead of firing a post-Start Watch error.
- [ ] T006 [P] `nib/daprhost/manager_test.go` (rerun/epoch/idempotency): logs append cleanly across Stop/Start reruns; Stop is idempotent; intentional Stop never emits on `Watch()`; a stale log from a previous run does not replace current-run tail; a previous unexpected-exit error is not replayed on a fresh Start.
- [ ] T007 [P] `nib/daprhost/manager_test.go` (supervision): unexpected `daprd` exit after `Start()` sends exactly one error on `Watch()` containing child name, exit code, and bounded log tail; unexpected `scheduler` exit similarly reports scheduler; no goroutine/process leaks after Stop.
- [ ] T008 Run `go test ./nib/daprhost -run 'Test(StateStoreManifest|NameResolutionConfig|Manager.*)' -count=1` and record RED failures.
- [ ] T009 [P] CLI supervision tests: verify the managed server/worker/dev supervision path returns the child error and logs the fatal child exit instead of waiting forever; assert existing flags/options remain accepted.

## Phase 3 — GREEN implementation

- [ ] T010 `nib/daprhost/components.go`: add `timeout`/`busyTimeout` to `state.sqlite`, and `timeout`/`busyTimeout`/`updateInterval`/`cleanupInterval` to `nameresolution.sqlite` while preserving all existing metadata/auth.
- [ ] T011 `nib/daprhost/manager.go`: persist `daprd` and `scheduler` stdout/stderr directly to `<stateDir>/{daprd,scheduler}.log` (`O_APPEND`, `0600`) and replace `boundedBuffer` startup capture with bounded tail-file reads.
- [ ] T012 `nib/daprhost/manager.go`: close log handles cleanly on child exit and `Stop()`; ensure no in-memory pipe copy overhead.
- [ ] T013 `nib/daprhost/manager.go`: add `Watch() <-chan error` and post-`Start` supervisor for both children with exit code + log tail; suppress on intentional `Stop()`.
- [ ] T014 `internal/cli/server_cmd.go`: wire `--dev` mode to `mgr.Watch()`, log fatal child exit with tail, and exit cleanly.
- [ ] T015 `cmd/nib/server_cmd.go` and `cmd/nib/worker_cmd.go`: wire managed `daprhost.Manager.Watch()` supervision and clean shutdown.
- [ ] T016 Targeted tests green: `go test ./nib/daprhost -count=1` and CLI supervision tests.

## Phase 4 — Verification and closure

- [ ] T017 Run `gofmt -w` on changed Go files and `gopls check` diagnostics.
- [ ] T018 Run `go test -race -count=1 ./nib/daprhost ./internal/cli ./cmd/nib`.
- [ ] T019 Run `golangci-lint run ./nib/daprhost/... ./internal/cli/... ./cmd/nib/...`.
- [ ] T020 Run `go run ./cmd/nibboundary ./nib/...`.
- [ ] T021 Inspect `git diff --stat` and verify every Old-Path Parity Table row is wired.
- [ ] T022 Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`, then call `sofa_complete_work`.
