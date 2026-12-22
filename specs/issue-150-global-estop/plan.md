# Implementation Plan — Issue #150 Global Emergency Stop

## 1. Scope & Goals

Implement a durable global Emergency Stop across the control plane and workers
with Priority #1 harness-first termination:

- Durable generation-fenced Operator E-Stop lock with reconciliation/retry.
- Harness process-tree kill handle tracked through launch and teardown for host
  and shared-container runners, signaled before task cancellation or container
  removal.
- Authoritative RunActor/TaskActor parking, lease retirement, checkpoint
  fencing, and checkpoint-based resume.
- Admission fence in registry claims, nib dispatcher, and worker `start_task`.
- Complete workload tracking including one-shot `action`/`trap` routes and wired
  production emergency cleanup.
- Explicit worker discovery-failure status and durable generation-scoped worker
  outcomes surfaced by REST/CLI/WebUI.

## 2. Architecture

### 2.1 Harness-First Kill Sequence

- `nib/harness/runtime/emergency_kill.go` registers a process-tree kill handle
  for every active harness opener.
- `nib/harness/runtime/exec_runner.go` records the shared-container process tree
  handle and signals the full tree (wrapper + descendants) on emergency kill.
- `nib/harness/runtime/client.go` keeps the opener registered through ordinary
  teardown until emergency kill has won the race.
- `nib/worker/emergency_stop.go` performs Phase 1 (LLM proxy sever + harness tree
  signal) before cancelling task contexts; repeated/stale generations are
  idempotent/fenced, and Phase 2 removes only exact handles snapshotted for that
  generation so a newer Resume generation's resources survive.
- `nib/sandbox/runtime/emergency_cleanup.go` and
  `internal/cli/worker_emergency_cleanup.go` provide production Phase 2 cleanup.

### 2.2 Operator Lock and Registry Reconciliation

- `internal/actor/run/operator_system_pause.go` persists the E-Stop lock,
  generation, pending fan-out, and generation-scoped worker outcomes.
- `nib/actor/gen/registry/estop.go` enforces monotonic generation writes and
  exposes latch state on heartbeat.
- `internal/server/system_estop_handlers.go` reconciles the registry latch from
  authoritative Operator state with generation-fenced durable retry (capped
  backoff) across startup/status/resume paths, and records explicit discovery
  failures and generation-scoped per-worker outcomes merged by worker identity.

### 2.3 Run, Task, and Lease Fencing

- `RunActor.PauseRun` with `PauseSource=estop` parks the run, issues
  `EstopGeneration`-fenced `PauseTask` requests, and settles to `PAUSED`.
- `nib/actor/task/domain/control.go` records `EstopGeneration` on task attempts
  and retires the active lease through the claim releaser.
- `nib/actor/task/domain/checkpoint.go` and `terminal.go` reject checkpoint and
  completion writes while `EstopGeneration` is set.
- `RunActor.ResumeRun` with a newer global generation clears the fence and
  resumes from the last checkpoint.

### 2.4 Admission Fence

- `nib/actor/registry/domain/logic.go` rejects `ClaimSlot` under the active
  latch.
- `nib/server/dispatcher.go` refuses to claim/dispatch queued work under the
  latch.
- `nib/worker/handlers.go` rejects `start_task` while the worker latch is active
  and new workers observe the durable latch before admission.

### 2.5 Status and Outcomes

- `OperatorActor.RecordWorkerEstopOutcomes` retains generation-scoped worker
  outcomes and idempotently merges repeats by worker identity; `GET
  /api/v1/system/pause` returns them after reload.
- `internal/cli/ops_cmd.go` distinguishes discovery failure/pending/latch error
  from confirmed zero.
- `web/src/App.vue` renders discovery-failed, pending, latch error, and retained
  outcomes.

## 3. Test Strategy

- Unit tests for domain generators, cleanup hook, CLI formatting, and WebUI.
- Real `genregistry.ProcessRegistryActor`, `gentask.TaskActor`, and `RunActor`
  integration test for E-Stop/Resume and lease retirement.
- Real `ExecContainerRunner` shared-container test using a fake runtime shim
  launching a real multi-process plugin tree, verifying tree death before
  cancellation and before delayed container removal.
