# Implementation Plan: Slice 110

**Branch**: `110-run-actor-pure-reducers-and-self-rework-fix`
**Spec**: `specs/110-run-actor-pure-reducers-and-self-rework-fix/spec.md`
**Blueprint**: `docs/stage7/110-run-actor-pure-reducers-and-self-rework-fix.md`

## Constitution Check

| Principle | Status | Notes |
|-----------|--------|-------|
| Spec-first, no code before spec | PASS | `spec.md`/`plan.md`/`tasks.md` written before any production edit |
| Strict TDD (Red before Green) | PASS | 5 failing tests added first, failure evidence recorded in `tasks.md` |
| Pure-core boundaries (no transport in domain logic) | PASS | cross-actor RPCs stay behind existing controller interfaces; async callbacks no longer call them |
| Surgical slice sizing | PASS | exactly 4 Go files + this spec directory |
| No Git operations by the agent | PASS | host owns commits; no `git add/commit/push/checkout/reset/clean` |
| No `golden` re-implementation | PASS | no plan/DAG/HCL handling touched |
| Legacy behavior preserved | PASS | async-only branches are gated by `isAsyncMode()`; only the mandated bug fixes apply to legacy |

## Exact Files

| File | Change |
|------|--------|
| `internal/actor/run/types.go` | `OnNodeEventResp.Duplicate` |
| `internal/actor/run/run_actor.go` | `RunOptions.RelayPublisher`, `nodeStateRecord.LastAckedTrapCardID`, `trapAnswerActions.sourceEpoch`, `isAsyncMode`, `wakeReconcileAsync`, `publishRunProjectionEvent`, `isSupersededSameEpochProgressEvent`, `GetMergeState` removal, two self-rework guard fixes, async pure-reducer returns, per-card idempotency, poison-pill absorption, lock-free publication |
| `internal/actor/run/operator_actor.go` | `OperatorOptions.RelayPublisher` + `OperatorOptions.ReminderScheduler`, dual-wake `RecoverActiveRuns` |
| `internal/actor/run/run_actor_test.go` | 5 required tests + local fakes/helpers |

## Helper Signatures

```go
// run_actor.go
func (a *RunActor) isAsyncMode() bool
func (a *RunActor) wakeReconcileAsync(ctx context.Context, reason string)
func (a *RunActor) publishRunProjectionEvent(ctx context.Context, st persistedRunState)
func isSupersededSameEpochProgressEvent(rec *nodeStateRecord, notice *node.NodeEventNotification) bool
```

## Data-Flow — async `OnNodeEvent`

```
notice ──► load state ──► duplicate-ack / stale-epoch / superseded guards
      ──► apply reduction (trap answer / status switch) ──► saveStateLocked
      ──► unlock ──► publish node/topology events ──► projection (if status unchanged)
      ──► if async: wakeReconcileAsync(shouldReconcile) ──► return Duplicate/Accepted
      ──► if legacy: CancelByRun / ResetForRerun / AdvanceForRework / Reconcile (unchanged)
```

## Legacy vs Async Matrix

| Entry point | Legacy (`RelayPublisher == nil && ClientProvider == nil`) | Async |
|---|---|---|
| `OnNodeEvent` | full synchronous action loop + inline `Reconcile` | persist + wake + return `{Accepted}` |
| `OnNodeEvent` duplicate `FALLBACK_TRIGGERED` | `retryFallbackAdvance` | `wakeReconcileAsync("fallback_retry")`, `Duplicate: true` |
| `OnNodeEvent` invalid `TrapAnswer` | `nil, err` | `{Accepted:false, ErrorCode:ErrCodeInvalidInput}, nil` |
| `OnMergeCandidateResult` | rework `AdvanceForRework` + `scheduleReconcileReminder` | `wakeReconcileAsync("merge_candidate_result")`, immediate return |
| `SubmitTrapDecision` | `applyTrapAnswerActions` (advance + reconcile) | unregister poll reminder, terminal publish, wake, return |
| `Reconcile` fallback advances | executed | executed (the async consumer) |
| `OperatorActor.RecoverActiveRuns` | `RunReconciler.Reconcile` per run | `PublishWake` + `EnsureReconcileReminder` per run |

## Technical Decisions

- **D1**: `isAsyncMode()` is an option-driven capability test, not a build flag, so direct/embedded
  Dapr (`ClientProvider != nil` with a nil client) keeps deferring work through reminders.
- **D2**: `wakeReconcileAsync` prefers the relay wake and always has the reminder fallback, so an
  environment without a relay publisher cannot stall a run.
- **D3**: `publishRunProjectionEvent` is the only child-progress publisher; `syncOperatorAndEvents`
  remains the top-level status publisher and delegates its event frame to it.
- **D4**: The guard is persisted *before* any action executes, so a crash between persist and action
  resumes via `Reconcile`'s `collectFallbackAdvanceActions`.
- **D5**: `isSupersededSameEpochProgressEvent` runs in both modes: the guard is a correctness fix for
  at-least-once delivery, not an async optimization.

## Risks

- Adding `act.resetActs` to the caller branch issues `ResetForRerun` RPCs that were previously only
  applied to in-memory state; the full Tier-1 suite must stay green.
- The unconditional superseded guard could mask legitimate legacy re-entry; tests assert the three
  allowed transitions still apply.
