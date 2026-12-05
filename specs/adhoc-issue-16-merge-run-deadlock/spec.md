# Feature Specification: Eliminate the `MergeActor <-> RunActor` turn-lock deadlock

**Feature Branch**: `adhoc-issue-16-merge-run-deadlock`

**Created**: 2026-12-05

**Status**: Ready for implementation

**Input**: GitHub Issue #16 — `RunActor.OnMergeCandidateResult` performs a synchronous actor-to-actor call back into `MergeActor`.

## Bug Report

A Run can stall permanently once a merge candidate completes:

1. `MergeActor` persists a candidate outcome in its durable outbox (`PendingAcks`) and calls
   `RunActor.OnMergeCandidateResult` from inside a `MergeActor` turn (`flushPendingAcks`, driven
   either synchronously or by the `merge-ack-retry` reminder).
2. `OnMergeCandidateResult` releases its own mutex and then issues a synchronous
   `a.opts.MergeController.GetMergeState(...)` RPC into the same `MergeActor`.
3. The `MergeActor` turn is still blocked waiting for the `RunActor` reply, so the nested
   `GetMergeState` call waits for a turn that can never be released. Both Dapr turns time out, the
   acknowledgement is retried on every `merge-ack-retry` tick, and the Run never advances.

## Root Cause

`internal/actor/run/run_actor.go` (`OnMergeCandidateResult`) derived the authoritative target tip by
calling back into `MergeActor`:

```go
authoritativeTip := ""
if notice.Result.Status == runner.MergeStatusSucceeded && repoURL != "" && targetBranch != "" {
    stepCtx, cancelStep := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
    if mergeState, stateErr := a.opts.MergeController.GetMergeState(stepCtx, repoURL, targetBranch); stateErr == nil && mergeState != nil {
        authoritativeTip = strings.TrimSpace(mergeState.LatestTargetSHA)
    }
    cancelStep()
}
```

The call is not needed: `MergeActor` already owns `state.LatestTargetSHA` and can stamp it onto the
notification it is about to deliver.

## Frozen Invariant (binding)

INVARIANT: `MergeActor -> RunActor` notifications are strictly UNIDIRECTIONAL. `RunActor` MUST NEVER invoke any `MergeActor` method (`GetMergeState`, enqueue, cancel) while handling a merge candidate notification. The authoritative target tip MUST be stamped by `MergeActor` onto the outgoing notification before delivery, so `RunActor` remains a pure consumer of `notice.Result`.

The legitimate `GetMergeState` call inside `Reconcile` (after a *synchronous* `EnqueueCandidate`
returned a `COMPLETED` deduplicated ticket) is a different call path: no `MergeActor -> RunActor`
turn is in flight there, so it is explicitly out of scope and MUST be preserved.

## User Scenarios & Testing

### User Story 1 - Merge outcome delivery never deadlocks the Run (Priority: P1)

As a workflow operator, I need `RunActor` to consume a merge candidate notification without calling
back into `MergeActor`, so an in-flight merge turn can always complete.

**Why this priority**: This is the permanent stall reported in issue #16.

**Independent Test**: Deliver a `SUCCEEDED` notification whose result carries the tip while the
fake merge controller would block forever on `GetMergeState`; the notification must be accepted
promptly with zero `GetMergeState` calls and the node tip must come from the notification.

**Acceptance Scenarios**:

1. **Given** a Run with a merge node awaiting candidates, **When** `RunActor` receives a
   `SUCCEEDED` notification, **Then** no `MergeActor` RPC is issued and the response is
   `Accepted: true`.
2. **Given** the same notification, **When** the merge node record is reloaded, **Then** its
   persisted `LatestTargetSHA` equals the tip carried by `notice.Result`.

### User Story 2 - Tip precedence is owned by the notification (Priority: P1)

As a Run operator, I need the merge tip written by `RunActor` to follow a deterministic precedence,
so a notification stamped by `MergeActor` is authoritative and older payload field shapes still work.

**Independent Test**: Deliver success notifications with only `MergedCommitSHA` set, then with both
fields set, and verify `LatestTargetSHA` wins and `MergedCommitSHA` is the fallback.

**Acceptance Scenarios**:

1. **Given** `Result.LatestTargetSHA == ""` and `Result.MergedCommitSHA == shaMerged`, **When**
   the notification is applied, **Then** the merge node tip becomes `shaMerged`.
2. **Given** both fields are set, **When** the notification is applied, **Then**
   `Result.LatestTargetSHA` wins.
3. **Given** either case, **When** the notification is applied, **Then** zero `GetMergeState`
   calls occur.

### User Story 3 - Out-of-order / rework / stale behavior is unchanged (Priority: P2)

As a maintainer, I need the frozen merge track state machine and outbox acknowledgement table to
keep their existing semantics after the callback removal.

**Independent Test**: Replay the existing out-of-order recovery and rework-exhaustion suites with
MergeActor-stamped notices; every previous assertion still holds and `GetMergeState` is never
called from the notification path.

**Acceptance Scenarios**:

1. **Given** notices delivered out of order and stamped by `MergeActor`, **When** they are applied,
   **Then** the newest stamped tip is retained and no tip regression occurs.
2. **Given** duplicate/stale notices, **When** they are applied, **Then** `IgnoredStale` /
   `Duplicate` verdicts and epoch fencing are unchanged.
3. **Given** `MergeActor` delivers a success whose persisted `LatestTargetSHA` advanced since the
   outbox row was written, **When** the row is (re)delivered, **Then** the delivered notice carries
   the refreshed tip and the outbox row is cleared by `RequestID`.

## Requirements

- **FR-001**: `RunActor.OnMergeCandidateResult` MUST NOT invoke `MergeActor` (no
  `GetMergeState`, enqueue, or cancel RPC) on any branch.
- **FR-002**: `RunActor` MUST derive the success tip locally from
  `notice.Result.LatestTargetSHA`, falling back to `notice.Result.MergedCommitSHA`.
- **FR-003**: `MergeActor` MUST stamp `Result.LatestTargetSHA` from its persisted
  `state.LatestTargetSHA` onto every outgoing `SUCCEEDED` notification at delivery time.
- **FR-004**: Outbox clearing MUST stay keyed by `RequestID`; `DefaultAckRetryReminderName` MUST be
  unregistered when `PendingAcks` becomes empty.
- **FR-005**: The frozen outbox transition table, epoch fencing (`IgnoredStale`), duplicate
  detection, rework accounting, and the `Reconcile`-time `GetMergeState` call MUST NOT change.

## Success Criteria

- **SC-001**: `grep -n "GetMergeState" internal/actor/run/run_actor.go` returns exactly one call
  site (the `Reconcile` enqueue-completed path).
- **SC-002**: New RED/GREEN tests prove `getStateCalls == 0` for success, precedence, and
  out-of-order notification delivery.
- **SC-003**: New `MergeActor` tests prove the delivered notice carries the refreshed
  `state.LatestTargetSHA` and that clearing still unregisters the ack reminder.
- **SC-004**: `go test ./... -count=1` stays green (plus `-race` for the two touched packages).
