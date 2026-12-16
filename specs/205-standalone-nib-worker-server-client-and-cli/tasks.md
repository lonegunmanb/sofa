# Tasks: Slice 205

## TaskActor Lease/Failover Protocol

- [x] T001 Write failing domain tests for `BindLease`, `OnWorkerDead`, and
  `ConfirmRelease` requeue convergence.
- [x] T002 Extend TaskActor DTOs, domain state/verdicts/control/query, and
  `contracts/actors/task_spec.go`.
- [x] T003 Regenerate `nib/actor/gen/task`, update hand-written logic/actor
  bindings, and make TaskActor tests green.

## Executor SPI

- [x] T004 Write failing tests for `BuiltinExecutor` validation, sorted
  capabilities, dispatch, and unknown executors.
- [x] T005 Implement `nib/worker/executor`.

## TaskWorker

- [x] T006 Write failing tests for registration capabilities, heartbeat fence
  rotation, control endpoints, dedupe, and stale process rejection.
- [x] T007 Write failing tests for checkpoint monotonic fencing, blob-first
  ordering, terminal-only completion, and pause/abort non-completion.
- [x] T008 Implement `nib/worker` TaskWorker and Dapr adapters.

## Client

- [x] T009 Write failing tests for Submit defaults/error decoding, control
  calls, workers/decisions/blobs, and WebSocket auth/streaming.
- [x] T010 Implement `nib/client` DTOs and typed client.

## Server

- [x] T011 Write failing tests for auth/origin, tasks/workers/decisions,
  local HMAC presign limits, and WS topic filtering.
- [x] T012 Write failing tests for dispatch claim-key stability, bind/release
  compensation, worker start, and suspect reporting.
- [x] T013 Implement `nib/server` HTTP/WS routes, blob capabilities, dispatcher,
  and actor host wiring.

## CLI and Gates

- [x] T014 Implement `cmd/nib` root, `server`, and `worker` commands.
- [x] T015 Verify `go build -o /tmp/nib-bin ./cmd/nib` (the root default
  `go build ./cmd/nib` output collides with the top-level `nib/` directory),
  dependency exclusion, package tests, `hookspurity`, `nibboundary`, TLA
  regeneration/verification, and `check-go-quality.go`.

## QC Repair (Round 1)

- [x] T016 Write failing regression tests for retried `/start_task` after
  completion, fallback attempt identity, ledger bounding/fencing, and typed-nil
  `TaskExecutor` rejection.
- [x] T017 Implement the bounded process-fence-scoped completed assignment
  ledger and atomic `ProcessID` fencing in `nib/worker`.
- [x] T018 Reject typed-nil `TaskExecutor` values in
  `BuiltinExecutor.Register` and update test fixtures to use non-nil executors.
- [x] T019 Re-run focused unit/race tests, `gopls` diagnostics, boundary and
  purity gates, formal verification checks, and `go run ./scripts/check-go-quality.go`.
