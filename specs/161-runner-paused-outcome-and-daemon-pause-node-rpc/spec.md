# Spec — Slice 161: `runner.StatusPaused`, `PauseRequested` plumbing, and daemon `pause_node` RPC

**Blueprint**: `docs/stage10/161-runner-paused-outcome-and-daemon-pause-node-rpc.md`
**Parent design**: `docs/stage10/cooperative-pause-design.md` (D4, D5, D6, §5)
**Prerequisite**: `160` (`session.OutcomePaused`, `session.WorkSessionConfig.PauseRequested`).

## Scope

Carry the cooperative-pause signal from the worker daemon into the Work session and carry the
resulting `OutcomePaused` back out as a first-class node outcome, without touching `NodeActor`
business logic (slice `162`).

## User stories

### US1 — `runner.StatusPaused` and the paused outcome mapping

`NodeOutcome` gains `StatusPaused OutcomeStatus = "paused"`, `NodeExecutionRequest` gains a
serialization-exempt `PauseRequested func() bool` puller, and the Work phase maps
`session.OutcomePaused` to `NodeOutcome{Status: StatusPaused}`.

**Acceptance**
- `runner.StatusPaused == "paused"`.
- `NodeExecutionRequest.PauseRequested` is `func() bool` with `json:"-"` (never serialized).
- The Work `session.WorkSessionConfig` receives `PauseRequested: req.PauseRequested`, so a session
  asked to pause can call `sofa_pause` and finish with `session.OutcomePaused`.
- The runner returns `NodeOutcome{Status: StatusPaused}, nil` for that outcome, with
  `DecisionRequest == nil` and no extra checkpoint save (the `sofa_pause` handler already persisted
  one through `OnCheckpointRequested`).
- The QC ledger is still persisted on the pause path; a ledger save failure returns
  `NodeOutcome{Status: StatusFailed, FailureReason: <err>}` plus the error.
- QC / negotiation / arbitration sessions never receive `PauseRequested` (D4): a pause request
  active during QC does not block QC tools and QC still produces its verdict.

### US2 — daemon `pause_node` RPC

`internal/worker/daemon` gains a `pause_node` service-invocation route that flips a per-task atomic
flag instead of cancelling anything.

**Acceptance**
- `daemon.PauseNodeRequest{RunID, NodeAddr, Epoch}` and `daemon.PauseNodeResponse{Accepted bool}`
  with the exact JSON tags from the blueprint.
- `RegisterHandlers` routes `"pause_node"` to a handler that validates payload presence, JSON
  decoding, non-empty `run_id`/`node_addr`, and `epoch > 0` with abort-handler-identical wording
  (`pause` substituted for `abort`).
- A live task for the exact `(run_id, node_addr, epoch)` key is marked paused:
  `Accepted=true`, the task context is **not** cancelled, `aborted` is **not** set, and the task is
  **not** removed from `nodeTasks`.
- Unknown task or epoch mismatch returns `Accepted=false` with no error.
- Repeated calls are idempotent (`Accepted=true` each time while the task lives).
- `runNodeTask` passes the task's `pauseRequested.Load` as `NodeExecutionRequest.PauseRequested`, so
  the executor can observe the flag without any context cancellation; the eventual
  `NodeOutcome{Status: StatusPaused}` is reported normally with `Aborted == false`.
- Merge tasks are unaffected (`pause_node` only inspects `nodeTasks`).

### US3 — `WorkerDispatcher.PauseNode` boundary

`internal/actor/node.WorkerDispatcher` gains `PauseNode`, `daprWorkerDispatcher` implements it over
Dapr service invocation method `"pause_node"`, and every test double implements it so the repository
builds.

**Acceptance**
- Interface method
  `PauseNode(ctx context.Context, appID string, req daemon.PauseNodeRequest) (daemon.PauseNodeResponse, error)`.
- Dapr implementation mirrors `AbortNode`, including the nil-client error
  `"node: dapr client unavailable for Worker pause_node"` and the decode error
  `"decode pause_node response: %w"`.
- `fakeWorkerDispatcher` records `pauseCalls` and returns `Accepted: true`;
  `noopNodeWorkerDispatcher` implements the method.
- `NodeActor` business logic is untouched (slice `162`).

## Forbidden areas (blueprint §1)

- No changes to `NodeActor.PauseNode` / `ReportNodeOutcome` or any `NodeActor` business method.
- No production changes under `internal/actor/run/**` (only test doubles implementing
  `node.WorkerDispatcher`).
- `pause_node` never cancels the task context and never reuses `abort_node`.
- No `contracts/actors/**`, `internal/actor/gen/{merge,registry}/**`, `verification/tla/**`,
  `internal/third_party/wontonsched/**` changes expected.
- `MergeWorkerDispatcher` (merge package) untouched.

## Out of scope

- `NodeActor` pause state machine, `RunActor` pause/resume, REST/MCP/CLI/Web UI surfaces
  (slices `162`–`167`).
