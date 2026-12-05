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

This covers every terminal branch, including the PR-closed `abort_run` reduction: `SubmitTrapDecision`
publishes the terminal projection from the saved state with `publishTerminalRun(ctx, false)` and always
wakes the follow-up turn. It MUST NOT call `UnregisterStepReminder`, and it MUST NOT call
`publishTerminalRun` with the teardown flag set.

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
`RelayPublisher == nil`. The two calls MUST NOT share a deadline: a publish that exhausts its budget
MUST NOT be able to leave the fallback with an expired context.

## C2b — Terminal teardown contract

An async delivery turn MUST NOT perform reminder RPCs. `OnNodeEvent` and `OnMergeCandidateResult`
unregister the reconcile reminder only when `!isAsyncMode()`; the follow-up `Reconcile` turn performs
the teardown through `teardownTerminalReminders` (reconcile reminder under `context.WithoutCancel`, plus
the trap-poll sweep). Legacy mode keeps the inline cleanup.

The same rule applies to `SubmitTrapDecision`'s `abort_run` path: the async turn performs no reminder
RPC and no teardown, and the woken terminal `Reconcile` reaches its fast path, calls
`teardownTerminalReminders` and returns. `publishTerminalRun(ctx, teardownReminders bool)` is the single
switch; only the legacy caller passes `true`.

## C3 — Idempotency contract

- A same-epoch `{QUEUED_SLOT, RUNNING}` event without `TrapAnswer` is superseded when the node is
  `SUCCEEDED`, `FAILED`, `FALLBACK_TRIGGERED`, `WAITING_HUMAN`, `PAUSED`, or when it is `RUNNING`
  **with `AfterChainArmed == true`** (its own work finished and its `after` chain is draining); the
  response is `{Accepted: true, Duplicate: true, RunStatus: <unchanged>}`. `AfterChainResolved` MUST
  NOT be used as the discriminator: it is latched at materialization time and is `true` for live,
  not-yet-dispatched hosts. A `QUEUED_SLOT` host with `AfterChainArmed == false` still accepts its
  first `RUNNING`.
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
- The frame is emitted when the **exposed projection** changes (`nodeProjectionFingerprint`), not when
  the status or error text changes, so a same-status merge candidate advance (`LatestTargetSHA`,
  candidate track) and an `after` step settling under a still-`RUNNING` host both invalidate the cache.
- `nodeProjectionFingerprint` is state-aware (`st, rec`) and hashes the caller's `CommitSHA`,
  `WorkBranch`, `DynamicKeys` and every derived instance child row, so a commit-tip-only progress event
  and a rolling `serialized_worker` slice-state move are projection changes too.
- A payload-only advance publishes a frame while leaving the operator's index untouched.

## C5b — Rework reset durability contract

- Each serialized suffix reset is a separate `ResetForRerun` call; a confirmed reset is pruned from the
  persisted `reset_node_addrs` immediately (`confirmFallbackReset`), because the call bumps that node's
  epoch and must never be repeated.
- While any required reset is unconfirmed, the guard survives the turn, the caller is **not** advanced,
  and the retry is scheduled with `wakeReconcileAsync("fallback_reset_retry")`.
- `a.reconcileWake` MUST NOT be used for that retry: it re-runs the same turn and would spin against a
  persistently failing NodeActor.
- The legacy inline loops obey the same order: `OnNodeEvent` and `applyTrapAnswerActions` call
  `confirmFallbackReset` for each confirmed address **before** `AdvanceForRework`, so a failed advance
  that the follow-up `Reconcile` replays performs zero repeated resets.

## C6 — Merge tip contract

- No production code in `internal/actor/run/` may call `MergeController.GetMergeState`.
- `Reconcile` uses `nonEmptyString(strings.TrimSpace(Ticket.LatestTargetSHA), strings.TrimSpace(Ticket.MergedCommitSHA))`.
- `OnMergeCandidateResult` uses `firstNonBlankVerbatim(Result.LatestTargetSHA, Result.MergedCommitSHA)`.
