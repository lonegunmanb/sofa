# Worker-to-Actor Delivery Acknowledgement Contract

## Boundary

- Sender: `WorkerDaemon`
- Receiver: node or merge control-plane actor through the configured reporter
- Protocol boundary: `protocol.BoundaryWorkerToActor`
- Pending state: `protocol.OutboxPendingAck`

## Required Helper

```go
func (d *WorkerDaemon) deliverWithAckRetry(
    generation uint64,
    deliverFn func(stepCtx context.Context) error,
) bool
```

The return value is true only after the protocol directive authorizes both clearing the outbox item and releasing the worker lease.

## Attempt Protocol

1. Check the daemon is running and `generation` is current.
2. Create `stepCtx` with `protocol.NewStepContext(d.stopCtxOrBackground(), stepTimeout)`.
3. Invoke `deliverFn(stepCtx)`.
4. Map nil to `protocol.AckAccepted` and non-nil to `protocol.AckRetryableError`.
5. Look up `protocol.LookupOutboxTransition(protocol.BoundaryWorkerToActor, protocol.OutboxPendingAck, verdict)`.
6. If the directive clears the outbox and releases the lease, return true.
7. If the directive requires a retry timer, wait using `protocol.NextBackoff`, then repeat.
8. If generation changes or the daemon stops during the attempt or wait, return false immediately.

## Lease Rules

- The slot remains occupied during every retryable attempt and every backoff wait.
- `ReleaseSlot` is called exactly once after a settling acknowledgement.
- Generation fencing never calls `ReleaseSlot`.
- Daemon shutdown interrupts retry and never sends a new stale release.
- Empty lease identifiers remain a no-op in `releaseSlotBestEffort`.

## Timing Defaults

- Single step: `protocol.DefaultStepRPCTimeout` (30s)
- Initial retry delay: one tenth of `protocol.DefaultOutboxRetryPeriod` (500ms)
- Maximum retry delay: `protocol.DefaultOutboxRetryPeriod` (5s)
- Retry sequence: 500ms, 1s, 2s, 4s, 5s, 5s, ...

`Options.OutcomeReportTimeout`, `Options.OutcomeRetryInitialBackoff`, and `Options.OutcomeRetryMaxBackoff` exist only to support deterministic millisecond-scale tests and operational tuning without changing the protocol package.

## Task Integration

- `runNodeTask` wraps `NodeResultReporter.ReportNodeOutcome`.
- `runMergeTask` wraps `MergeResultReporter.ReportCandidateResult`.
- Both methods release the slot only when the helper returns true and the captured generation is still current.

## Mandatory Regression Contract

- `TestWorkerDaemon_NodeOutcomeRetriesUntilAckBeforeReleasingSlot`
- `TestWorkerDaemon_MergeOutcomeRetriesUntilAckBeforeReleasingSlot`
- `TestWorkerDaemon_OutcomeRetryAbortsImmediatelyOnGenerationFence`
- `TestWorkerDaemon_OutcomeRetryRespectsDaemonShutdown`
