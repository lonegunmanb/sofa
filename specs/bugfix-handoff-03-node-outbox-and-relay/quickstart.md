# Quickstart: Node-to-Run Outbox and Relay Recovery

## Prerequisites

- Repository root: `D:\project\sofa`
- Go toolchain from `go.mod`
- No external container or Dapr sidecar is required for the mandatory Tier 1 tests

## Red Phase

Run the mandatory regression tests before implementation:

```powershell
go test ./internal/actor/node ./internal/actor/run -run 'TestNodeActor_OutboxRetriesNotifyNodeEventUntilRunActorAcks|TestNodeActor_OutboxClearsImmediatelyOnStaleEpochOrDeletedRun|TestRunActor_DuplicateFallbackNodeEventNeverDoubleCountsOrDoubleResets' -count=1
```

Expected red result: the new tests fail because the outbox, verdict notifier contract, and RunActor watermark are not implemented.

## Green Phase

After implementation, run the same command and expect all three tests to pass.

## Focused Verification

```powershell
go test ./internal/actor/node/... ./internal/actor/run/... ./internal/protocol/... -count=1
```

## Acceptance Gate

```powershell
gofmt -l .
go vet ./...
go test ./internal/actor/node/... ./internal/actor/run/... ./internal/protocol/... -count=1
go test ./internal/... ./cmd/... ./pkg/... -count=1
```

Expected outcomes:

- `gofmt -l .` prints nothing.
- `go vet ./...` exits successfully.
- Focused and package suites exit successfully.

## Behavioral Evidence

- Retry regression: two retryable failures then acceptance clears the outbox and reminder.
- Stale regression: stale epoch and `NOT_FOUND` settle immediately.
- Fallback regression: three duplicate fallback notices produce one count increment and one epoch advancement.
- Review state snapshots to ensure no WorkerDaemon files or unrelated user changes were modified.
