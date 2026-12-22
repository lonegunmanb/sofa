# Issue #157 — Resume FAILED worker node from latest checkpoint with reset QC round budget

## Problem

A worker node that exhausts `max_qc_rounds` (or fails transiently mid-task) ends up `FAILED`.
Operators currently have two coarse options:

- `ResumeRun` (run-wide) rewinds every failed/paused worker back to `PENDING` and bumps the
  nib generation, but preserves the existing QC ledger / round counter, so a node that
  already burned all `max_qc_rounds` can immediately fail again without new budget.
- `RerunNode` rewinds the node and its transitive downstream (`epoch++`), discarding the
  node's latest checkpoint and conversation context.

There is no way to resume **one** `FAILED` worker node **from its latest checkpoint** with a
fresh QC round budget and an optional operator guidance message.

## Requirements

### 1. Eligibility & Guards

- `ResumeFailedNode` is allowed ONLY when:
  - the Run exists and is not `DELETING`/`DELETED`;
  - the target node exists;
  - the target node is a worker (`worker`, `dynamic_worker`, `serialized_worker` — see plan);
  - the target node's status is `FAILED`;
  - the node has a valid persisted checkpoint (a completed checkpoint record reachable from the
    failed nib task's `CheckpointSeq`/`CheckpointBlobKey`/`CheckpointDigest`/`CheckpointHistory`).
- If the node is not `FAILED` -> HTTP `409` conflict (`ErrCodeConflict`).
- If the `FAILED` node has NO valid checkpoint -> HTTP `409` with error code `NO_CHECKPOINT`
  advising the operator to use full `rerun`.

### 2. Checkpoint-Preserving Resume + Reset QC Budget

- Unlike `RerunNode` (epoch++ full reset to `upstream`), resuming a `FAILED` node MUST preserve
  its latest checkpoint commit and conversation/board context and resume execution directly
  from that checkpoint.
- Reset the QC round budget:
  - `reset_qc_rounds` bool, default `true`;
  - `extra_qc_rounds` int > 0 grants additional rounds on top of the configured budget;
  - default resets to the full configured `max_qc_rounds`.
- Optional `message` string: when provided, atomically append it as an operator board message on
  the node so the resumed worker sees the guidance immediately on its first turn.
- Transition the node `FAILED -> QUEUED_SLOT`, allocating a new fenced `TaskActor` generation so
  stale failed attempts cannot interfere.
- Transition the owning Run `FAILED -> RUNNING` without touching already-`SUCCEEDED` siblings;
  downstream `PENDING` nodes proceed automatically once the resumed node succeeds.
- Sync `OperatorActor` run index, invalidate run cache, and broadcast `sofa.run.events`
  (`run_status` + `node_status: QUEUED_SLOT`) over WebSocket.

### 3. Full-Stack Surfaces

- REST: `POST /api/v1/runs/{run_id}/nodes/{node_addr}/resume` accepting optional JSON body
  `{ "reset_qc_rounds": true, "extra_qc_rounds": 0, "message": "" }` returning
  `{ "resumed": true, "run_id", "node_addr", "status": "QUEUED_SLOT", "generation",
  "qc_round_budget", "checkpoint_ref" }`.
- CLI: `sofa nodes resume <run_id> <node_addr> [--extra-qc-rounds N] [--message "..."]`.
- MCP: `sofa_resume_failed_node` tool with clear `ToolAnnotations`.
- WebUI: in `RunDetailView` / `NodeInlinePanel`, show **Resume from Checkpoint** button for
  `FAILED` nodes with a valid checkpoint (with a lightweight modal/form for optional guidance
  message & extra rounds), updating the DAG/panel live to `QUEUED_SLOT` on success.

### 4. Tests

- End-to-end backend test (both `RunActor` + nib-backed task bridge): node exhausts
  `max_qc_rounds` -> `FAILED` with checkpoint -> `ResumeFailedNode` with guidance message ->
  verifies worker starts from checkpoint (not `upstream`), QC budget is reset, guidance message
  is delivered, and downstream `PENDING` node executes once it succeeds.
- Guard tests: `NO_CHECKPOINT` -> `409`, non-`FAILED` node -> `409`, sibling `SUCCEEDED` nodes
  untouched, `OperatorActor` index & WS broadcast updated.
- REST, MCP, CLI, and Vue 3 Vitest tests.

## Existing Mechanics Discovered

- `RunActor.RerunNode` (`internal/actor/run/run_actor.go:8843`) plans a cascade reset
  (`epoch++`).
- `RunActor.ResumeRun` (`run_actor.go:8347`) rewinds all `FAILED` nodes via `resumeNodeRecord`,
  bumping nib generation (`bumpNibTaskGenerationIfOwned`).
- `RunActor.WakeFailedNode` wakes one failed node through `EnqueueInterjection`.
- Nib `TaskActor` keyed by `model.TaskID(owner, generation)`; bumping generation creates a new
  task identity, so the old task's checkpoint must be carried into the new generation (or TaskSpec
  must reference it) for the worker executor to import it via `AssignedTask.Checkpoint*`.
- Worker executor `importAssignedCheckpoint` already loads `task.CheckpointSeq`,
  `task.CheckpointBlobKey`, `task.CheckpointDigest` from the nib `AssignedTask` and restores
  the exact verified checkpoint into the node workspace.
- `NodeExecutionRequest.RequiredCheckpointSeq` pins the exact checkpoint seq to restore.
- `runState` tracks `qcRound` and `qcLedger`; restored checkpoints seed QC ledger / round state.
