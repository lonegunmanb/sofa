# Feature Specification - Slice 203: Model-Driven `nib.TaskActor` and ACK Terminal Protocol

## Summary

Stage 13 phase D introduces the production `nib.TaskActor` as a generated
state machine. The actor owns the single-task distributed protocol surface:

1. the `(Generation, Attempt, LeaseID, CheckpointSeq)` fence;
2. the closed eleven-state lifecycle with strict zero-lease waiting/paused
   states;
3. the `(ControlVersion, DecisionID)` two-key resume handshake that never
   auto-queues a human answer;
4. the `SubmitDeadline` + `TerminalReceipt` + `ArtifactPin` + `AckTaskTerminal`
   terminal adoption protocol;
5. the write-ahead durable reminder state machine covering both the business
   outbox and `PendingReleases`.

The rich transitions live in `nib/actor/task/domain`; the reflection-free
generated actor lives in `nib/actor/gen/task`, produced only by
`sofa-spec-gen` from `contracts/actors/task_spec.go`.

## Goals

- Add the shared DTO surface in `nib/actor/task` (`TaskStatus` from
  `nib/model`, terminal receipt, artifact pin, pending release/event).
- Implement pure domain transitions for submit, checkpoint, completion,
  decision answer, resume, pause, cancel, ACK, release confirmation and
  retention sweep.
- Enforce the fixed `MaxSubmitLifetime = 15m`, `MaxClockSkew = 30s` and
  `TombstoneTTL = 1h` submission window, including pre-submit Cancel/Pause
  interception.
- Reject stale `(Generation, Attempt, LeaseID)` checkpoints and terminal
  settlements.
- On terminal settlement atomically record `ArtifactPin(nib.terminal:<task>)`,
  a `TerminalReceipt`, and a durable release obligation. Never delete an
  unacknowledged receipt on `SubmitDeadline` expiry; retain it for
  `UnackedTerminalRetention = 7d`.
- On `AckTaskTerminal(TaskID, Generation)` release the pin and keep a short
  duplicate-ack tail.
- Implement write-ahead reminder registration and turn-lock-local
  unregistration in `nib/actorrt`.
- Generate Go and TLA+ artifacts and lock the Task model in
  `verification/tla/generated/proofs.lock.json`.

## Non-Goals

- No server, client, CLI or worker runtime (Slice 205).
- No cross-actor `TaskRegistryCluster` or `ControllerTask` compose model
  (Slice 204).
- No ProcessExecutor, pure-resource scheduling, secret resolution or LLM proxy.
- No changes to `wontonsched`, legacy `internal/actor/**`, or any existing
  actor state machine semantics.

## User Stories

### US1 - A stale attempt can never checkpoint or settle

As an operator, only the current `(Generation, Attempt, LeaseID)` may persist
progress or a terminal receipt. An old attempt that recovers after a worker
replacement is rejected and its result stays in the abandoned
`g{Generation}-a{Attempt}` physical prefix.

Acceptance:
- A checkpoint with stale generation, attempt, lease or non-increasing
  `CheckpointSeq` is rejected and leaves state unchanged.
- A completion with a stale quadruple is rejected.
- The active quadruple can checkpoint and settle once.

### US2 - A finished task is never forgotten before ACK

As the upper control plane, once `nib` reports a terminal result I can crash
before sending the ACK and still recover the exact receipt days later.

Acceptance:
- Terminal transition writes `TerminalReceipt` and a pin before returning.
- Advancing past `SubmitDeadline` does not remove an unacked receipt.
- `AckTaskTerminal` with the matching generation releases the pin; a duplicate
  ACK is idempotent; a different generation is rejected.
- Unacked receipts survive up to 7 days; acked receipts survive a short tail.

### US3 - A human decision never auto-queues

As the decision center, answering a `WAITING_HUMAN` task parks it in
`DECISION_ANSWERED` until the controller explicitly resumes with both keys.

Acceptance:
- `SubmitDecision` only accepts `WAITING_HUMAN`, sets the pending decision ID
  and does not increment `Attempt` or enqueue.
- `ResumeTask` requires `ControlVersion` to strictly increase.
- A decision resume additionally requires an exact `DecisionID` match.
- Successful resume updates `AppliedControlVersion`, increments `Attempt` and
  transitions to `QUEUED`.

### US4 - Durable obligations survive a crash before wake-up

As an operator, a crash between persisting a new outbox/release obligation and
arming the retry reminder must never strand that obligation.

Acceptance:
- The durable reminder is registered before the state write in the same Actor
  turn lock; a registration failure aborts the save.
- Exceeding `MaxPendingOutboxEvents = 1024` returns
  `ErrOutboxBackpressure` before commit.
- The reminder is unregistered only inside the turn-lock critical section that
  observed both the outbox and `PendingReleases` empty.
- Every durable `PendingRelease` is immediately dispatched to the
  ProcessRegistryActor release boundary after the creating turn commits, and
  every retry-reminder turn re-attempts outstanding releases outside the turn
  lock. The obligation is cleared only after a `ClosedClaims` confirmation
  (`ReleaseClaimResp.Closed == true`).

### US5 - Task model is formally locked

Acceptance:
- `Task.tla` and `Task.cfg` are generated by `sofa-spec-gen`.
- TLC verifies `TypeOK`, terminal/waiting zero-lease, pin-until-ACK and
  pending-release convergence invariants.
- `proofs.lock.json` records the Task fingerprint and distinct-state count.

## Requirements

- `go run ./cmd/hookspurity ./nib/...` is clean.
- `go run ./cmd/nibboundary ./nib/...` is clean (`[NIB001]` + `[NIB002]`).
- `nib/actor/task.ClaimReleaser` is the consumer-side release boundary; a nil
  releaser leaves the obligation durable and the retry reminder armed.
- All production functions satisfy `funlen <= 80` and `gocognit <= 30`.
- `nib/actor/gen/task/*.gen.go` is never hand-edited.
- `go run ./scripts/check-go-quality.go` passes.
