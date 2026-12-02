# Research: Node-to-Run Outbox and Relay Recovery

## Decision: Reuse the shared outbox transition table

**Rationale**: `internal/protocol` already defines `BoundaryNodeToRun`, `OutboxPendingAck`, all acknowledgement verdicts, and the required clear/retry directives. Using the table keeps NodeActor behavior aligned with MergeActor and future WorkerDaemon boundaries.

**Alternatives considered**: Add local switch statements in NodeActor. Rejected because they would duplicate and diverge from the protocol source of truth.

## Decision: Return an acknowledgement verdict from `RunNotifier`

**Rationale**: The current notifier discards the RunActor response and only exposes a transport error. `OnNodeEventResp` already distinguishes accepted, stale epoch, status, and error code. The Dapr adapter can invoke `OnNodeEvent`, decode `OnNodeEventResp`, and classify the result before NodeActor applies the outbox transition.

**Alternatives considered**: Keep `error` only and infer success from absence of error. Rejected because not-found, deleted, and stale responses may be business rejections with no transport error and must settle rather than retry.

## Decision: Persist a deduplicated ordered event outbox in NodeActor

**Rationale**: A notification can be generated before the RunActor is reachable. Persisting it in the actor state prevents loss across actor deactivation. Events are grouped by epoch and replaced by a later terminal status so stale intermediate states are not delivered after the final outcome.

**Alternatives considered**: A background goroutine per notification. Rejected because it escapes Actor single-turn serialization and is not durable.

## Decision: Separate direct-mode synchronous flush from Dapr-mode detach

**Rationale**: Existing unit tests and local direct mode assume synchronous notification behavior. Dapr mode must not hold worker reports across downstream processing. Direct mode therefore flushes once with a 30-second step context; Dapr mode saves, schedules `node-ack-retry`, and returns.

## Decision: Use event watermarks plus fallback advancement protection in RunActor

**Rationale**: `LastAckedEventEpoch` and `LastAckedEventStatus` identify a repeated `(epoch, status)` event without replaying side effects. For duplicate fallback events, a persisted protection record permits only the idempotent `AdvanceForRework` completion, which is required when the original out-of-lock call failed.

**Alternatives considered**: Deduplicate only by updating node status. Rejected because the status can move to `FALLBACK_TRIGGERED` before fallback accounting and cascade actions are complete, and because count increments are side effects that must not repeat.

## Decision: Dapr reconcile relay uses the existing reminder scheduler

**Rationale**: `OnMergeCandidateResult` already establishes the ten-millisecond relay pattern with `EnsureReconcileReminder`. Applying the same pattern to node events preserves Dapr actor serialization and avoids an unsynchronized goroutine.

## Source Findings

- `NodeActor.ReportNodeOutcome`, `SubmitDecision`, `OnWorkerDead`, dispatch transitions, and dispatch failure paths emit node events.
- `RunActor.OnNodeEvent` currently increments `FallbackCounts` and performs resets/reconcile in the same call without a persisted event watermark.
- `OnNodeEventResp` already carries `Accepted`, `StaleEpoch`, `RunStatus`, `ErrorCode`, and `ErrorMessage`.
- `internal/protocol.LookupOutboxTransition` returns `ClearOutboxItem`, `EnsureRetryTimer`, and `UnregisterTimer`, matching the required NodeActor behavior.
- Dapr `RegisterActorReminder` accepts string due time/period values and the existing scheduler abstractions already support both node and run reminder names.
