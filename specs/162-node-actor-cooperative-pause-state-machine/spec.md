# Spec — Slice 162: `NodeActor` cooperative pause state machine (`PausePending`, `Force`, `StatusPaused`)

**Blueprint**: `docs/stage10/162-node-actor-cooperative-pause-state-machine.md`
**Parent design**: `docs/stage10/cooperative-pause-design.md` (D6, D7, D8, D16, §5)
**Prerequisite**: `161` (`WorkerDispatcher.PauseNode`, `runner.StatusPaused`, `daemon.PauseNodeRequest`).

## Scope

Replace the two-mode node pause (`Mode: "planned" | "immediate"`) with one cooperative state
machine: a non-forced pause of a `RUNNING` node records `PausePending` without setting
`ManualPaused`, asks the worker daemon to pause cooperatively, and lets the session hand its work
in via `ReportNodeOutcome{Status: runner.StatusPaused}`. The forced path keeps the old `immediate`
behaviour. All work stays inside `internal/actor/node` plus two compile-only adaptations in
`internal/actor/run/run_actor.go`.

## User stories

### US1 — Contract rename: `PauseNodeReq.Force`, `PauseNodeResp.PausePending`, persisted intent

- `PauseNodeReq{Reason string; Force bool}` with `json:"force,omitempty"`; `Mode` is deleted.
- `PauseNodeResp` keeps every existing field and appends `PausePending bool` with
  `json:"pause_pending,omitempty"`.
- `persistedNodeState` gains `PausePending bool` (`json:"pause_pending,omitempty"`) after
  `ManualPaused`; it is a value field so `clone()` copies it.
- `GetNodeStateResp` is **not** extended: `PausePending` is internal.

**Acceptance**
- A non-forced pause of a `RUNNING` node returns `Paused=false`, `PausePending=true`,
  `Status=RUNNING`, a `GetNodeState().ManualPaused == false`, and exactly one recorded
  `WorkerDispatcher.PauseNode` call for the node's `WorkerAppID` carrying the locked
  `CurrentEpoch`. No `AbortNode` call is made.
- Repeating the call resends the RPC (idempotent, two recorded calls) and keeps `RUNNING`.
- `PausePending` does not fence checkpointing or scoped blob URL minting.
- The forced path is byte-equivalent to the old `immediate`: epoch bumped, lease cleared,
  `AbortNode` called once, status `PAUSED`, slot released, `PAUSED` event emitted, and
  `PausePending` cleared.

### US2 — `ReportNodeOutcome` paused branch

- `case runner.StatusPaused` transitions to `PAUSED`, `ManualPaused=true`, `PausePending=false`,
  `LastError=""`, emits the normal `PAUSED` event and releases the lease.
- A `StatusPaused` report arriving when the node is not `RUNNING` is ignored: accepted=false, no
  state change, no event, lease released (a late hand-in must never fall into `default` → `FAILED`).
- Every other outcome branch clears `PausePending`.
- A hand-in pause clears `PendingArbitrationDirective` exactly like `WAITING_HUMAN` does; the
  forced path does not.

**Acceptance**
- Paused hand-in from `RUNNING`+`PausePending` yields `PAUSED`, `ManualPaused=true`,
  `PausePending=false`, released lease and a `PAUSED` event at the unchanged epoch.
- A stale-epoch `StatusPaused` report returns `StaleEpoch`; a same-epoch `StatusPaused` report on
  a `WAITING_HUMAN` node changes nothing and emits no event.
- `SUCCEEDED` / `WAITING_HUMAN` / `FALLBACK` / `FAILED` all clear `PausePending`.
- Arbitration directive is nil after a cooperative hand-in pause and still present after a force
  pause.

### US3 — Lifecycle cleanup and dispatch-race guards

- `OnWorkerDead` on a `PausePending` node becomes `PAUSED`+`ManualPaused` with `epoch++`, no
  requeue, no new `StartNode`, releases the lease and emits `PAUSED`.
- `StartOrResume`, `ResetForRerun`, `AdvanceForRework`, `SubmitDecision` auto-resume and
  `prepareHumanWakeLocked` all clear `PausePending`.
- `enterQueuedSlot` and both `dispatchCurrentEpoch` guards convert a matching-epoch `PausePending`
  node to `PAUSED` instead of resurrecting `QUEUED_SLOT`, never calling `AbortNode`.

**Acceptance**
- `StartNode` failing after a pause arrived ends in `PAUSED` (never `QUEUED_SLOT`), with the claim
  released and no slot-retry reminder registered.
- The re-lock guard produces `PAUSED` with no `StartNode` call and releases the granted claim.

## Forbidden areas (blueprint §1)

- No `NodeActor` reminder added (D9: resends are driven by `RunActor` reconcile).
- A `PausePending` `RUNNING` node never sets `ManualPaused` (D7).
- `SlotManager` usage unchanged (still only `releaseSlotClaim`).
- No production change under `internal/actor/run/**` other than the two `PauseNodeReq` literals in
  `run_actor.go` (`PauseRun` and `DeleteRun`), so `RunActor` behaviour is unchanged until `163`.
- No `contracts/actors/**`, `internal/actor/gen/{merge,registry}/**`, `verification/tla/**`,
  `internal/third_party/wontonsched/**` changes.

## Out of scope

- `PauseRun` single-semantics rewrite, `GraceSeconds`/`Immediate`, queued resume, reconcile resend,
  REST/MCP/CLI/Web UI (slices `163`–`167`).
