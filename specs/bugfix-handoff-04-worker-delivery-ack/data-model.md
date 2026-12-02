# Data Model: Worker Delivery Acknowledgement and Lease Protection

## DeliveryRetryPolicy

Represents the normalized policy used for one pending outcome delivery.

| Field | Type | Validation | Default |
|-------|------|------------|---------|
| `OutcomeReportTimeout` | `time.Duration` | Non-positive values normalize to `protocol.DefaultStepRPCTimeout` | 30s |
| `OutcomeRetryInitialBackoff` | `time.Duration` | Non-positive values normalize to one tenth of `protocol.DefaultOutboxRetryPeriod` | 500ms |
| `OutcomeRetryMaxBackoff` | `time.Duration` | Non-positive values normalize to `protocol.DefaultOutboxRetryPeriod` | 5s |
| `attempt` | `int` | Zero-based retry wait index passed to `protocol.NextBackoff` | 0 |

## DeliveryAttempt

Represents one outbound `ReportNodeOutcome` or `ReportCandidateResult` call.

| Field | Type | Validation |
|-------|------|------------|
| `stepCtx` | `context.Context` | Created through `protocol.NewStepContext` before every attempt |
| `error` | `error` | Nil maps to `protocol.AckAccepted`; non-nil maps to `protocol.AckRetryableError` |
| `verdict` | `protocol.AckVerdict` | Must be one of the two mapped verdicts for this slice |
| `directive` | `protocol.OutboxDirective` | Looked up for `BoundaryWorkerToActor` and `OutboxPendingAck` |

## WorkerSlotLease

Represents the lease reservation held by the active task.

| Field | Type | Invariant |
|-------|------|-----------|
| `leaseID` | `string` | Passed unchanged to the release request |
| `leaseKey` | `string` | Passed unchanged to the release request |
| `occupied` | derived boolean | Remains true through all retryable attempts and backoff waits |
| `released` | derived boolean | Becomes true at most once after a settling acknowledgement |

## GenerationFence

Represents the daemon generation captured when the task was accepted.

| Field | Type | Invariant |
|-------|------|-----------|
| `generation` | `uint64` | Compared before every delivery attempt and observed through the generation-change channel while waiting |
| `current` | derived boolean | False after self-fencing or shutdown; false forbids reports and lease release |

## DaemonShutdown

Represents graceful process stop.

| Field | Type | Invariant |
|-------|------|-----------|
| `stopCtx` | `context.Context` | Canceled by `Stop`; observed by delivery backoff waits |
| `retryResult` | `bool` | False on shutdown so callers do not send a stale release |

## State Transitions

```text
task active + PendingAck
  -> report succeeds
     -> directive clears outbox and releases lease
        -> caller releases slot once
  -> report fails
     -> directive ensures retry timer
        -> keep live task and lease while waiting
        -> generation still current and daemon running
           -> next attempt
        -> generation changed
           -> exit without report or release
        -> daemon stopping
           -> exit without report or release
```
