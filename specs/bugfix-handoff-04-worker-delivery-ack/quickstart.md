# Quickstart: Worker Delivery Acknowledgement Validation

## Prerequisites

- Run from repository root `D:\project\sofa`.
- The prerequisite `bugfix-handoff-01` protocol table is present.
- Do not run commit or push commands in this worker execution.

## Red

After adding only `internal/worker/daemon/delivery_ack_test.go`, run:

```powershell
go test -v ./internal/worker/daemon/... -run 'TestWorkerDaemon_(NodeOutcomeRetriesUntilAckBeforeReleasingSlot|MergeOutcomeRetriesUntilAckBeforeReleasingSlot|OutcomeRetryAbortsImmediatelyOnGenerationFence|OutcomeRetryRespectsDaemonShutdown)' -count=1
```

Expected before implementation: the tests fail because the daemon still performs one five-second report and releases the slot even after a retryable report failure.

## Green

After implementing the protocol-table-driven helper and both integrations, run:

```powershell
go test -v ./internal/worker/daemon/... -count=1
```

Expected: all worker daemon tests pass, including the four mandatory delivery acknowledgement regressions.

## Repository Gates

```powershell
gofmt -l .
go vet ./...
go test ./internal/... ./cmd/... ./pkg/... -count=1
```

Expected: formatting output is empty, vet reports no findings, and all tests pass.

## Manual Invariants

- During retryable node or merge failures, `ReleaseSlot` remains at zero calls.
- After acknowledgement, `ReleaseSlot` has exactly one call.
- A heartbeat-triggered generation fence ends retry with no further report and no release.
- `Stop` ends a pending retry promptly and leaves no active task.
