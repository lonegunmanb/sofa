# Slice 212 — Sofa Worker and Merge Executors on the TaskExecutor SPI

## Overview

Implement the two Sofa business executors on the standalone `nib/worker/executor.TaskExecutor`
SPI so the same implementations run both in-process through `BuiltinExecutor` (`--dev`) and in a
separate `cmd/sofa-executor` process via `ProcessExecutor`.

## Requirements

1. **`sofa.worker.v1` (`internal/worker/runner/sofa_worker_executor.go`)**
   - Implements `nib/worker/executor.TaskExecutor` and decodes the opaque Sofa worker payload from
     `AssignedTask.Spec.Payload`.
   - Validates the assignment fence (`TaskID`, `Generation`, `Attempt`, `LeaseID`) before touching
     Git, artifacts, checkpoints, or events.
   - Enforces physical two-dimensional isolation `g{Generation}-a{Attempt}` on every remote
     checkpoint branch, candidate branch, and artifact/checkpoint Blob path so a stale attempt can
     never overwrite a newer attempt's results.
   - Owns the in-attempt Gatekeeper self-check revision loop through `WorkerRunner` without
     allocating a new task identity.
   - Supports human-question checkpoint-and-exit as a resumable `WAITING_HUMAN` handoff through the
     Runtime settlement path (never a terminal cancellation), drains human interjections/decision
     answers into the session in both in-process and process modes, and integrates Sidecar Ask live
     session registration through `LiveSessionRegistry` when exposed by the Runtime.
   - Honors cooperative pause through `Runtime.PauseRequested()` and persists a two-phase pause
     checkpoint while the active lease fence is still valid (before TaskActor lease release). The
     worker acknowledges a pause only after an actor-accepted checkpoint, records the result by exact
     assignment fence for retries, retains failed/unconfirmed results so lease release cannot be
     authorized, and keeps the per-attempt LLM proxy usable through the cooperative pause turn while
     revoking it on task exit, abort, or fence rotation.
   - Uses `Runtime.LLMProxy()` descriptors for zero-plaintext model egress and mediates Git
     credential-helper authentication for `SecretRefs` scoped to `git_cred_helper` through an
     authorized host-side helper capability usable in both in-process and external process modes.
     Raw secret values never enter stored task payloads, plugin gRPC responses, sandbox containers,
     or persistent Git credential helpers; token approval runs isolated with only the per-attempt
     in-memory credential cache.

2. **`sofa.merge.v1` (`internal/worker/runner/sofa_merge_executor.go`)**
   - Implements `nib/worker/executor.TaskExecutor`, decodes the opaque merge payload, and validates
     the `(Generation, Attempt, LeaseID)` fence.
   - Executes candidate integration and gatekeeper checks using attempt-scoped branches so each
     attempt is physically isolated under `g{Generation}-a{Attempt}`.
   - Publishes attempt-scoped artifacts/checkpoints through `Runtime` and maps conflicts,
     gatekeeper failures, and successes to terminal `executor.Outcome` values.

3. **Wiring**
   - `internal/worker/runner` exposes a `BuiltinExecutor` registration factory for `--dev` mode.
   - `cmd/sofa-executor` registers real `sofa.worker.v1` and `sofa.merge.v1` handlers, dials the
     reverse `RuntimeService` endpoint supplied in `ExecuteRequest`, and streams heartbeat /
     progress / terminal outcome events.

4. **Isolation and constraints**
   - Do not modify `nib/actor/registry/**`, `nib/sched/**`, or delete
     `internal/legacy/{node,worker}`.
   - Do not leak Sofa Git/HCL/DAG logic into `nib/**`.
   - All production Go code satisfies `.golangci.yml` (`funlen <= 80`, `gocognit <= 30`, `errorlint`,
     `nilerr`, `noctx`, `bodyclose`, `durationcheck`, `nolintlint`).

## Acceptance Criteria

- `sofa.worker.v1` and `sofa.merge.v1` satisfy `executor.TaskExecutor` and work through both
  `BuiltinExecutor` and `cmd/sofa-executor`.
- Unit tests prove distinct `(Generation, Attempt)` values produce physically disjoint branch and
  Blob prefixes and cannot overwrite each other.
- Tests cover the Gatekeeper loop, interjection draining, cooperative pause checkpointing, and
  merge fencing.
- QC rework regression tests cover pre-grant/reassignment payload fencing, fail-closed model
  credentials, sensitive-marked payload rejection, resumable human handoff, assigned-checkpoint
  recovery, runtime decision drains after the first turn, live session discovery, host-mediated
  external Git authentication, cross-attempt write rejection, pause checkpoint acceptance under
  the active fence, pause-handoff failure retention, snapshot-error handling under explicit control
  versions, idempotent same-version pause replay, cooperative pause LLM-proxy retention, persistent
  Git helper isolation, merge target ledger ownership, and host/container launcher routing.
- `go test ./internal/worker/runner/...`, `go build ./cmd/sofa-executor`, and
  `go run ./scripts/check-go-quality.go` pass.

## QC Round 1 Repair Details

- **QC-004 resumable human handoff**: `TaskActor` gains a fenced `WaitForHuman` transition
  (`Generation`, `Attempt`, `LeaseID`, `TaskID`) that records a `PendingRelease` and converges to
  `WAITING_HUMAN` only after registry release confirmation. `SofaWorkerExecutor` reports
  `WAITING_HUMAN` instead of `CANCELED`; `TaskWorker` invokes `WaitForHuman` before removing the
  active execution and never calls `CompleteTask`. A subsequent `SubmitDecision` and `ResumeTask`
  still enforce the `(ControlVersion, DecisionID)` fence, while a real cancellation remains
  terminal `CANCELED`.
- **QC-010 pause bridge and fence ordering**: the plugin's accepted `Pause` RPC is bridged into
  `grpcRuntime.PauseRequested()` with idempotent duplicate handling and reconnect on transient
  `WatchPause` errors. The worker pause endpoint waits for the executing task to finish its
  checkpoint/cleanup, and the server forwards cooperative pause to the worker before invoking
  `Tasks.PauseTask`, so the checkpoint is admitted under the active lease before release.

## QC Round 2 Repair Details (QC-020–QC-024)

- **QC-020 pause checkpoint handoff**: `TaskWorker` records the pause handoff outcome by
  `(processID, leaseID, taskID, generation, attempt)` before closing the active task, requires a
  checkpoint accepted by the TaskActor after the pause request, and retains failed/unconfirmed
  outcomes for retries (including partial-fence retries and after task exit). Failed handoffs clear
  no active lease authorization and are not recorded as completed assignments; a new reservation for
  the exact assignment clears stale handoff state.
- **QC-021 explicit control-version snapshot errors**: `nib/server` checks `GetTask` errors before
  evaluating an explicitly supplied `control_version`, returns `TASK_SERVICE_ERROR` without
  contacting the worker or TaskActor on snapshot failure, and preserves confirmed-absent handling.
- **QC-022 Git token approval persistence**: `pkg/hosthelper/git` isolates the `git credential
  approve` subprocess environment, clears inherited credential helpers with `-c credential.helper=`,
  and adds only the per-attempt in-memory `credential-cache` helper. Real-Git tests with global,
  command-line, and repository persistent helpers verify that no store file or token is written.
- **QC-023 cooperative pause proxy lifetime**: `TaskWorker.handlePauseTask` no longer revokes the
  per-attempt LLM proxy before signaling pause; the proxy remains usable for the pause turn and is
  closed/revoked when execution exits. Immediate abort and fencing revocation remain unchanged.
- **QC-024 idempotent pause replay**: `nib/server` recognizes a same-generation, same-control-version
  pause already applied in `PAUSING` or `PAUSED`, skips worker signaling, and delegates the replay to
  the TaskActor. Stale active control versions still return `CONTROL_VERSION_STALE`.
