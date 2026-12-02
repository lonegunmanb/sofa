# Implementation Plan — 051d Actor trap runtime

## Summary

Extend the existing `after`-chain runtime in `internal/actor/run` with an ordered, zero-slot trap state machine. `human` steps park as `WAITING_HUMAN` on a `trap_human` `node.DecisionCard`; `timer` steps park as `ARMED` with a persisted deadline and a per-step Dapr reminder. Both resume through the existing `RunActor.Reconcile` loop: expiry and answered decisions are folded into the same ordered chain walk that already dispatches action steps. `rework` reuses the existing fallback cascade machinery so the upstream path is identical to `StatusFallbackTriggered`.

## Technical approach

1. **Node layer (`internal/actor/node`)**
   - Add `StatusArmed`, `ErrInvalidInput`, `DecisionKindTrapHuman`, `TrapOption`, `DecisionCard.TrapOptions`, `RaiseTrapDecisionReq/Resp`, `TrapAnswer`, `NodeEventNotification.TrapAnswer`, and `ClientStub.RaiseTrapDecision`.
   - `RaiseTrapDecision` appends a deterministic PENDING card (`CardID` supplied by the RunActor), sets `WAITING_HUMAN`, keeps the epoch and never touches the lease/slot.
   - `SubmitDecision` gains a `trap_human` branch that validates the option and `require_feedback`, marks the card `ANSWERED`, sets the node state to `RUNNING`, and emits the `TrapAnswer` event without epoch bump / lease clear / dispatch.
   - `AfterStepRecord` mirror gains `TrapType`, `TrapCardID`, `DeadlineAt`, `ReworkName`, `Outcome`.

2. **Run layer (`internal/actor/run`)**
   - `AfterStepRecord` gains the same trap fields.
   - `nodeStateRecord.TrapReworkCounts map[string]int` is never cleared by rerun/reset/cascade.
   - `persistedRunState.TrapDecisions []node.DecisionCard` and `TrapTimerReminders map[string]trapTimerReminderRecord` persist merge-host cards and reminder→step routing.
   - `planAfterStepDispatchesLocked` walks steps in order, settles expired `ARMED` timers, raises human cards, arms timers, and dispatches action steps only when the first non-`SUCCEEDED` step is `PENDING`.
   - `reconcilePlanResult` gains `persist` (save without waking the loop) plus side-effect queues for step reminders and trap card raises executed after the lock is released.
   - `OnNodeEvent` routes `TrapAnswer` to a dedicated `onTrapAnswer` path before the status dedup switch. `pass_on`/`rework`/`max_reworks` handling reuses `applyFinalAfterStepOutcome`, `collectDownstreamNodes`, the cascade reset helpers, `fallbackAdvanceGuard` recovery and `AdvanceForRework`.
   - `ReminderCall` resolves trap-timer names through `persistedRunState.TrapTimerReminders`.
   - `ListDecisions` merges `TrapDecisions`; `SubmitTrapDecision` validates and resolves merge-host cards through the same path.

3. **Trap plan-node handling** mirrors `action`: declarative in `seedPlanNodesRecursive`, absent from `allDAGNodesSucceeded`, no-op in `reconcilePlanScopeLocked`.

4. **Server**: one additive `errors.Is(err, node.ErrInvalidInput) -> 400` branch in `handleRespondDecision`, only because trap validation wraps `ErrInvalidInput` as required.

## Constitution Check

| Principle | Status | Evidence |
| --- | --- | --- |
| I — Spec-First Delivery | PASS | `specs/051d-.../` contains spec, plan, research, data-model, contracts, quickstart and TDD-ordered `tasks.md`; no production code before the spec. |
| II — Frozen Skeleton Contracts | PASS | Runtime-only change; HCL blocks, `sandbox`/`harness`/`model_provider` singletons, `gatekeeper` and `merge` are untouched. `probe`/`github_pr` stay planned but not executed. |
| III — Golden Delegation (never re-implement) | PASS | No HCL registration, decoding, variable/locals evaluation, meta-attribute handling or DAG traversal is added or bypassed. Only `applyeval` outputs and `plan.NodeSpec` already exported by 051b are consumed. |
| IV — Runtime Safety Invariants | PASS | Trap steps never claim a slot or lease; timer/human suspension releases the actor lock with zero containers; every mutation is epoch-fenced; no LLM prompt enforces a gate. |
| V — Two-Tier TDD | PASS | RED tests are written first in both packages (Tier 1, no external processes); full `go test ./... -count=1` remains green. Tier 2 is unaffected because no adapter/container behaviour changes. |
| VI — Investigate Before Deciding | PASS | Existing `after_chain.go`, `OnNodeEvent` fallback cascade, `AdvanceForRework`, `SubmitDecision`, reminder adapters and test harness fakes were read before designing; the design reuses them instead of adding parallel machinery. |

### Justifications

- **Additive `DecisionCard.TrapOptions`**: reusing `Options []string` would change the wire shape of `request_decision` / `pause_for_human` cards and break existing clients and tests. `TrapOptions` is additive, omitempty, and only populated for `trap_human` cards.
- **Deferred server/UI surfaces**: 053 owns trap cards in the dashboard and the removal of legacy approval. This slice only adds the minimum `ErrInvalidInput`→400 mapping required by the mandated error contract; no REST routes are added for merge-host trap cards.
- **`persistedRunState.TrapDecisions`**: merge hosts have no `NodeActor`, so their cards must live in RunActor state; `ListDecisions` merges them transparently.

## Phases

1. RED: nine mandated tests added and observed failing.
2. GREEN: node types/actor trap card + answer; run after-step trap state machine, timer reminder, human resolution, rework routing and persistent counters.
3. Refactor: dedupe trap config decoding and outcome resolution helpers; keep tests green.
4. Gates: `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`, targeted runs.
