# Actor Contract: RunActor Async Reducer (Slice 110)

## C1 — Async reducer contract

`OnNodeEvent`, `OnMergeCandidateResult` and `SubmitTrapDecision` in async mode
(`a.opts.RelayPublisher != nil || a.opts.ClientProvider != nil`) MUST:

1. load state, reduce in memory, `saveStateLocked`;
2. `a.mu.Unlock()`;
3. publish already-computed payloads;
4. wake through `wakeReconcileAsync` when further work is needed;
5. return.

They MUST NOT, on the actor turn, invoke `NodeController.AdvanceForRework`,
`NodeController.ResetForRerun`, `MergeController.CancelByRun`, `MergeController.GetMergeState`,
`MergeController.EnqueueCandidate`, any reminder RPC, or `a.Reconcile`. The `<10ms` budget applies to
the reducer itself; only bounded publishes/wakes may leave the turn and they happen after the unlock.

## C2 — Wake contract

`wakeReconcileAsync(ctx, reason)` MUST:

- when `RelayPublisher != nil && a.ID() != ""`, publish
  `protocol.WakeEnvelope{TargetActorType: RunActorType, TargetActorID: a.ID(), TargetMethod: "Reconcile", Reason: reason}`
  best-effort under a bounded context, ignoring errors;
- otherwise, when `ReminderScheduler != nil && a.ID() != ""`, register
  `EnsureReconcileReminder(ctx, RunActorType, a.ID(), a.opts.ReconcileReminder, protocol.DefaultRelayWakeDelay, a.opts.ReconcileInterval)`
  under a bounded context, ignoring errors;
- never call `a.Reconcile` directly.

`OperatorActor.RecoverActiveRuns` MUST issue one `PublishWake` with `TargetMethod: "Reconcile"` and
one `EnsureReconcileReminder` per active run when the corresponding collaborator is configured, append
the id to `RecoveredRunIDs`, and MUST keep the `RunReconciler` path unchanged when
`RelayPublisher == nil`.

## C3 — Idempotency contract

- A same-epoch `{QUEUED_SLOT, RUNNING}` event without `TrapAnswer` is superseded when the node is
  `SUCCEEDED`, `FAILED`, `FALLBACK_TRIGGERED`, `WAITING_HUMAN`, `PAUSED`, or `AfterChainResolved`;
  the response is `{Accepted: true, Duplicate: true, RunStatus: <unchanged>}`.
- A repeated `TrapAnswer` whose `CardID` equals `rec.LastAckedTrapCardID` is
  `{Accepted: true, Duplicate: true}`; an already `SUCCEEDED`/`FAILED` trap step is a no-op.
- A blank `CardID` preserves the pre-110 behavior (no new dedupe key).
- Duplicate `FALLBACK_TRIGGERED` deliveries in async mode re-wake `Reconcile` and return
  `{Accepted: true, Duplicate: true}` instead of retrying inline.

## C4 — Poison-pill contract

A deterministic invalid `TrapAnswer` (`node.ErrInvalidInput` / `node.ErrInvalidDecision`) in async
mode returns `&OnNodeEventResp{Accepted: false, ErrorCode: ErrCodeInvalidInput, ErrorMessage: <err>}`
with a `nil` Go error, acknowledging the envelope and leaving the card pending. In legacy mode the Go
error is returned unchanged.

## C5 — Publication contract

- No PubSub call may execute while `a.mu` is held.
- `publishRunProjectionEvent(ctx, st)` publishes only `sofa.run.events` with
  `{run_id, namespace, status, error_message, updated_at}` and MUST NOT call
  `OperatorIndex.UpsertRun`.
- `publishRunProjectionEvent` uses
  `protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultRelayPublishTimeout)` (2s).
- `syncOperatorAndEvents` bounds `OperatorIndex.UpsertRun` with
  `protocol.DefaultFastActorRPCTimeout` (5s) and then delegates the event frame to
  `publishRunProjectionEvent`.

## C6 — Merge tip contract

- No production code in `internal/actor/run/` may call `MergeController.GetMergeState`.
- `Reconcile` uses `nonEmptyString(strings.TrimSpace(Ticket.LatestTargetSHA), strings.TrimSpace(Ticket.MergedCommitSHA))`.
- `OnMergeCandidateResult` uses `firstNonBlankVerbatim(Result.LatestTargetSHA, Result.MergedCommitSHA)`.
