# Quickstart: Merge Actor to Run Actor Handoff Recovery

## Prerequisites

- The `bugfix-handoff-01-protocol-table` slice is present.
- Working directory is the repository root.

## Focused Regression Tests

```powershell
go test ./internal/actor/merge/... ./internal/actor/node/... ./internal/actor/run/... ./internal/protocol/... -count=1
```

Expected: all tests pass, including:

- `TestRunActor_MergeEnqueueCanceledThenDeduplicatedCompletedSettlesSucceeded`
- `TestMergeActor_OutboxStopsRetryingOnStaleOrDeletedRun`
- `TestRunActor_MergeReworkDuplicateDeliveryAndFailedAdvanceNeverDoubleCountsOrDispatchesStaleEpoch`
- `TestRunActor_OutOfOrderMergeRecoveryPreservesLatestTargetSHA`
- `TestMergeActor_DeduplicatesFailedTicketButAllowsRetryAfterCancelled`

## Repository Gates

```powershell
gofmt -l .
go vet ./...
go test ./internal/... ./cmd/... ./pkg/... -count=1
```

Expected:

- `gofmt -l .` prints nothing.
- `go vet` exits successfully.
- All packages pass.

## TDD Checkpoint

Before implementation, run the focused tests and confirm each new regression fails for the absent persistence, idempotency, or terminal-state behavior rather than a typo or fixture failure.
