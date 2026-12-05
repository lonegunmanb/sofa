# Feature Specification: RunActor Pure Reducers, Self-Rework Guard Fix & `GetMergeState` Removal

**Feature Branch**: `110-run-actor-pure-reducers-and-self-rework-fix`
**Created**: 2026-02-14
**Status**: Implemented
**Input**: Stage 7 Track B blueprint `docs/stage7/110-run-actor-pure-reducers-and-self-rework-fix.md`

## 1. Problem Statement

`RunActor`'s inbound callbacks (`OnNodeEvent`, `OnMergeCandidateResult`, `SubmitTrapDecision`)
still perform cross-actor RPCs (`MergeController.GetMergeState`, `NodeController.AdvanceForRework`,
`NodeController.ResetForRerun`, `MergeController.CancelByRun`) and nested `a.Reconcile(ctx)` calls
inside the Dapr actor turn. Under a slow MergeActor/NodeActor this re-introduces the issue #16
30-second actor-lock deadlock (**H2**) and violates the `<10ms` pure-reducer budget of the async
design (**H0**).

Two additional real defects exist today:

- `routeTrapReworkLocked`'s caller branch (`target == "" || target == "caller"`) resets the host and
  the rolling `serialized_worker` suffix **without** persisting `rec.FallbackAdvancing`, and
  `applyTrapPRClosedAnswerLocked`'s `continue_rework` branch never resets the suffix at all. The
  persisted guard is what `Reconcile` consumes, so a rework routed this way can be lost on restart
  and later slices keep a stale baseline (**P0-3**).
- `applyTrapAnswerActions` passes a hard-coded `0` as `sourceEpoch` into
  `completeFallbackAdvance`, so the guard is not released by the matching epoch and the fallback
  cascade actions are replayed (**P0-5**).

Three robustness holes remain on the at-least-once wake path:

- A same-epoch, out-of-order plain `{QUEUED_SLOT, RUNNING}` event can overwrite a terminal node
  (`SUCCEEDED` / `FAILED` / `FALLBACK_TRIGGERED` / `WAITING_HUMAN` / `PAUSED`) or a fully resolved
  after chain, hiding a pending human card (**P1-5**).
- A re-delivered `TrapAnswer` for the same card decrements `TrapReworkCounts` a second time
  (**P2-1**).
- A deterministic invalid `TrapAnswer` returns a Go `error` to the `RelayBus`, which the outbox
  treats as poison and loops on forever (**P2-2**).
- Child-node progress is folded into `syncOperatorAndEvents`, which also writes the global
  `OperatorActor` index for every node transition, serializing all Runs behind one singleton
  (**P2-4**).

## 2. User Stories

### US1 — Merge completion never calls back into `MergeActor`

As a control-plane operator I need `RunActor` to trust the `LatestTargetSHA` / `MergedCommitSHA`
that `MergeActor` already stamped on the ticket/notification, so a completed merge can never deadlock
the pair.

**Acceptance**

- `grep -rn "GetMergeState" internal/actor/run/*.go` shows **no production call site**.
- `Reconcile`'s completed-ticket enqueue branch computes
  `latestTip = nonEmptyString(strings.TrimSpace(ticket.LatestTargetSHA), strings.TrimSpace(ticket.MergedCommitSHA))`.
- `OnMergeCandidateResult` publishes the notification-derived tip only.
- A `MergeController` whose `GetMergeState` calls `t.Fatal` still lets a completed candidate advance
  the merge record's `LatestTargetSHA`.

### US2 — Both self-rework paths persist `FallbackAdvancing` and reset the rolling suffix

As an operator I need `trap "human"` caller reworks and `trap_pr_closed` `continue_rework` answers to
persist the fallback guard and reset every later `serialized_worker` slice exactly once, in both
legacy and async mode.

**Acceptance**

- `routeTrapReworkLocked` caller branch installs
  `rec.FallbackAdvancing = &fallbackAdvanceGuard{FallbackName: "trap:"+name, SourceEpoch, TargetNodeAddr: rec.CanonicalAddress, ExpectedEpoch: rec.CurrentEpoch+1, ResetNodeAddrs: suffix}`,
  sets `act.sourceEpoch`, `act.resetActs`, `act.advance`.
- `routeTrapReworkLocked` targeted branch sets `act.sourceEpoch`.
- `applyTrapPRClosedAnswerLocked` `continue_rework` resets the worker suffix
  (`resetWorkerRecordForCascade(inst, true)`, `inst.WorkBranch = ""`), refreshes the aggregate via
  `updateDynamicAggregateStatus`, and installs
  `FallbackName: "trap_pr_closed:" + card.TrapName`.
- `applyTrapAnswerActions` passes `act.sourceEpoch` to `completeFallbackAdvance`.
- In async mode the callback performs **no** `ResetForRerun` / `AdvanceForRework`; the persisted
  guard drives exactly one of each on the next `Reconcile`.
- Re-delivering the same `CardID` neither decrements the rework budget twice nor resets twice.

### US3 — Same-epoch monotonicity, per-card idempotency and poison-pill absorption

As a dashboard user I must never lose a pending decision because a late duplicate progress event
overwrote the parked node.

**Acceptance**

- Same epoch, plain `{QUEUED_SLOT, RUNNING}` arriving after the node reached
  `{SUCCEEDED, FAILED, FALLBACK_TRIGGERED, WAITING_HUMAN, PAUSED}` — or while the node is `RUNNING`
  with `AfterChainArmed` set (its own work finished, `after` chain still draining) — returns
  `OnNodeEventResp{Accepted: true, Duplicate: true}` and leaves both node status and pending cards
  untouched.
- A host that has never been dispatched (`QUEUED_SLOT`, `AfterChainArmed == false`) still accepts its
  first `RUNNING` event.
- `WAITING_HUMAN -> PAUSED` (same epoch) applies normally.
- `WAITING_HUMAN -> RUNNING` carrying `TrapAnswer != nil` applies normally (explicit approval).
- A repeated `TrapAnswer` for `rec.LastAckedTrapCardID` returns `Duplicate: true` with no state
  mutation; an already `SUCCEEDED`/`FAILED` trap step is an idempotent no-op.
- Invalid trap answers in async mode return `ErrorCode: ErrCodeInvalidInput` with a **nil** Go error;
  legacy mode keeps returning the Go error.

### US4 — Async callbacks return immediately and publish projections lock-free

As the control plane I need node progress to be observable without touching the global
`OperatorActor` singleton, and without any pubsub call under `a.mu`.

**Acceptance**

- Async mode is `a.opts.RelayPublisher != nil || a.opts.ClientProvider != nil`.
- `OnNodeEvent`, `OnMergeCandidateResult` and `SubmitTrapDecision` persist state and return **before**
  any `CancelByRun` / `ResetForRerun` / `AdvanceForRework` / nested `Reconcile`.
- Pending work is re-driven by `wakeReconcileAsync` (`protocol.WakeEnvelope{TargetMethod: "Reconcile"}`)
  with a bounded `EnsureReconcileReminder` fallback when only `ReminderScheduler` is available, so
  embedded Dapr mode never stalls.
- `publishRunProjectionEvent` publishes only `sofa.run.events`
  (`run_id`, `namespace`, `status`, `error_message`, `updated_at`) under
  `protocol.DefaultRelayPublishTimeout` (2s), never `OperatorIndex.UpsertRun`, and is only called
  after `a.mu.Unlock()`.
- `syncOperatorAndEvents` bounds `UpsertRun` with `protocol.DefaultFastActorRPCTimeout` (5s) and then
  delegates the event frame to `publishRunProjectionEvent`.
- `OperatorActor.RecoverActiveRuns` issues one `PublishWake` and one `EnsureReconcileReminder` per
  active run and still populates `RecoveredRunIDs`; the legacy `RunReconciler` path is unchanged when
  `RelayPublisher == nil`.
- Neither wake path may consume the other's budget: the publish and the reminder fallback each get
  their own bounded step context, so a publish that times out can never leave the fallback expired.
- Terminal deliveries (`node`/`merge`) perform **no** reminder RPC on the intake turn in async mode;
  the woken `Reconcile` performs the teardown. Legacy mode keeps its inline cleanup.
- The run frame is emitted whenever the **exposed projection** changes — not merely when the status or
  error text changes — so a same-status merge candidate advance (`LatestTargetSHA`, candidate track)
  or an `after` step settling under a still-`RUNNING` host cannot leave the cache stale. A payload-only
  update must still not upsert the operator index.

## 3. In Scope / Out of Scope

**In scope (only these files may change)**

- `internal/actor/run/types.go`
- `internal/actor/run/run_actor.go`
- `internal/actor/run/operator_actor.go`
- `internal/actor/run/run_actor_test.go`
- `specs/110-run-actor-pure-reducers-and-self-rework-fix/`

**Out of scope**

- `internal/actor/{node,merge,registry,relay}`, `internal/server`, `internal/webui`, `web/`,
  `go.mod`, `go.sum`.
- Removing `MergeController.GetMergeState` from the interface or its Dapr adapter (tests still need
  the seam for bomb stubs).
- Any change to legacy (non-async) behavior other than the two rework bug fixes, the `GetMergeState`
  removal and the same-epoch/idempotency guards mandated above.

## 4. Functional Requirements

- **FR-001** No production `GetMergeState` call may remain in `internal/actor/run/`.
- **FR-002** Both self-rework paths must persist a `fallbackAdvanceGuard` whose `SourceEpoch` matches
  the epoch later passed to `completeFallbackAdvance`.
- **FR-003** Async-mode callbacks must not invoke Node/Merge controller RPCs or `Reconcile`.
- **FR-004** Async-mode callbacks must remain pure reducers: persist, publish, wake, return. Measured
  budget `<10ms` for the state work (no cross-actor RPC on the turn).
- **FR-005** Same-epoch late progress events must be acknowledged as duplicates without regressing a
  parked/terminal node.
- **FR-006** Re-delivered trap answers must be idempotent per `CardID`.
- **FR-007** Deterministic invalid trap answers in async mode must produce a structured
  `ErrorCode` response with a nil Go error.
- **FR-008** Projection events must never call `OperatorIndex.UpsertRun` and never be published while
  `a.mu` is held.
- **FR-009** `RecoverActiveRuns` must dual-wake (`PublishWake` + `EnsureReconcileReminder`) without
  blocking, with independent deadlines for the two paths, and must keep the legacy reconciler path
  when no publisher exists.
- **FR-010** Failed suffix resets must stay pending: a serialized self-rework cascade may not clear the
  guard or advance the caller until every required suffix reset is confirmed, and a confirmed reset
  must never be repeated (it bumps the NodeActor epoch).
- **FR-011** A same-epoch late progress event must not regress a host whose own work succeeded and
  whose `after` chain is still draining (`RUNNING` + `AfterChainArmed`), while a host that has never
  been dispatched still accepts its first `RUNNING`.
- **FR-012** The projection fingerprint must cover the whole exposed node summary (including the commit
  tip, work branch and rolling-chain slice state), so payload-only progress always invalidates the run
  frame cache.
- **FR-013** No async-mode delivery turn — including the PR-closed `abort_run` reduction — may perform a
  reminder RPC; the follow-up `Reconcile` owns every teardown.

## 5. Success Criteria

- `go test ./internal/actor/run/ -count=1 -race` passes.
- `go test ./... -count=1` passes.
- `gofmt -l .` is empty and `go vet ./...` is clean.
- The five required tests exist and fail before the implementation, then pass after.
- Every QC round-1 blocker has a test that fails against the pre-fix behaviour (mutation-verified) and
  passes after the repair: `TestRunActor_AsyncTerminalNodeDeliveryDefersReminderTeardown`,
  `TestRunActor_PayloadOnlyAfterStepProgressPublishesRunProjection`,
  `TestRunActor_MultiSourceMergeCompletionPublishesProjectionWithinBudget`,
  `TestRunActor_ArmedAfterChainHostRejectsLateSameEpochProgress`,
  `TestRunActor_SelfReworkSuffixResetFailureKeepsGuardPending`,
  `TestOperatorActor_RecoverActiveRunsKeepsIndependentWakeContexts`,
  `TestRunActor_AsyncInvalidTrapAnswerIsAbsorbedAsPoisonPill`,
  `TestRunActor_DuplicateTrapCardReplayPreservesReworkBudget`,
  `TestRunActor_ProjectionPublishHoldsNoActorLock`.
- Every QC round-2 blocker has a test that fails against the pre-fix behaviour (mutation-verified) and
  passes after the repair: `TestRunActor_CommitTipOnlyProgressPublishesRunProjection`,
  `TestRunActor_LegacyAdvanceFailureDoesNotRepeatSuffixResets`,
  `TestOperatorActor_RecoverActiveRunsArmsReminderAfterBlockedPublish`,
  `TestRunActor_AsyncTrapAbortDefersReminderTeardown`, the `fallback_reset_retry` wake assertion inside
  `TestRunActor_SelfReworkSuffixResetFailureKeepsGuardPending`, and the `human_rework_caller_explicit`
  arm of `TestRunActor_AsyncSelfReworkInBothHumanTrapAndPRClosedPersistsGuard`.
