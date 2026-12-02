# Data Model: Unified Handoff Protocol Tables

## HandoffBoundary

- **Fields**: `HandoffBoundary.Value` is a string enum.
- **Values**: `WORKER_TO_ACTOR`, `NODE_TO_RUN`, `MERGE_TO_RUN`.
- **Constraints**: Every outbox transition key must contain one of these values.

## AckVerdict

- **Fields**: `AckVerdict.Value` is a string enum.
- **Values**: `ACK_ACCEPTED`, `ACK_DUPLICATE_NO_OP`, `ACK_STALE_OR_DELETED`, `ACK_RETRYABLE_ERROR`.
- **Constraints**: Every outbox transition key must contain one of these values.

## OutboxState

- **Fields**: `OutboxState.Value` is a string enum.
- **Values**: `IDLE`, `PENDING_ACK`, `SETTLED`.
- **Constraints**: Every outbox state/verdict pair must be defined for every boundary.

## OutboxTransitionKey

- **Fields**: `OutboxTransitionKey.Boundary`, `OutboxTransitionKey.CurrentState`, and `OutboxTransitionKey.Verdict`.
- **Relationships**: Identifies exactly one `OutboxDirective`.
- **Constraints**: The complete Cartesian product must exist.

## OutboxDirective

- **Fields**: `OutboxDirective.NextState`, `OutboxDirective.ClearOutboxItem`, `OutboxDirective.ReleaseWorkerLease`, `OutboxDirective.EnsureRetryTimer`, and `OutboxDirective.UnregisterTimer`.
- **Validation rules**:
  - Retryable errors require `ClearOutboxItem=false`, `ReleaseWorkerLease=false`, and `EnsureRetryTimer=true`.
  - Duplicate no-op and stale/deleted verdicts require `ClearOutboxItem=true`.
  - `ReleaseWorkerLease` may be true only for the worker boundary.

## MergeTrackState

- **Fields**: `MergeTrackState.Value` is a string enum.
- **Values**: `UNTRACKED`, `ENQUEUING`, `ENQUEUED`, `REWORK_ADVANCING`, `MERGED`, `FAILED`.
- **Terminal/protected states for late enqueue responses**: `REWORK_ADVANCING`, `MERGED`, `FAILED`.

## MergeEvent

- **Fields**: `MergeEvent.Value` is a string enum.
- **Values**: `BEGIN_ENQUEUE`, `ENQUEUE_RPC_FAILED`, `TICKET_ACTIVE`, `TICKET_COMPLETED`, `TICKET_REWORK_REQUIRED`, `TICKET_FAILED`, `TICKET_CANCELLED`, `SOURCE_EPOCH_ADVANCED`.

## MergeTransitionKey

- **Fields**: `MergeTransitionKey.CurrentState`, `MergeTransitionKey.Event`, and `MergeTransitionKey.SameEpoch`.
- **Relationships**: Identifies exactly one `MergeTransition`.
- **Constraints**: The complete Cartesian product of state, event, and epoch comparison must exist. `SameEpoch=false` means the event belongs to an older epoch.

## MergeTransition

- **Fields**: `MergeTransition.NextState`, `MergeTransition.Verdict`, `MergeTransition.IncrementReworkCount`, `MergeTransition.ClearNodeErrorMessage`, `MergeTransition.RequestSourceAdvance`, `MergeTransition.AllowSourceDispatch`, `MergeTransition.AdvanceTargetTipSHA`, `MergeTransition.FailMergeNodeAndRun`, and `MergeTransition.WakeReconcileImmediate`.
- **Validation rules**:
  - First same-epoch rework entry authorizes one increment and source advancement.
  - Repeated same-epoch rework retains the state, requests source advancement, and does not increment.
  - Older epochs retain the current state and authorize no side effects.
  - MERGED, REWORK_ADVANCING, and FAILED reject late active/failed-enqueue rollback.
  - Hard failure from a non-terminal state moves to FAILED and authorizes run failure.

## Tables

- **Fields**: `Tables.Outbox` maps `OutboxTransitionKey` to `OutboxDirective`; `Tables.Merge` maps `MergeTransitionKey` to `MergeTransition`.
- **Relationships**: A complete table set backs all direct lookup functions.
- **Validation rules**: Maps must not be nil and must satisfy the five static invariants.

## Step Context and Backoff

- **Step context inputs**: Caller context (used only as an API boundary marker), optional timeout.
- **Step context outputs**: Independent context and cancel function.
- **Backoff inputs**: Attempt index, initial delay, maximum delay.
- **Backoff output**: Deterministic capped delay.
