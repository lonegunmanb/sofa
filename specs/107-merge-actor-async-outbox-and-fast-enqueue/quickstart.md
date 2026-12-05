# Quickstart: Verifying Slice 107

```bash
# Formatting must print nothing.
gofmt -l internal/actor/merge

# Static analysis.
go vet ./...

# Targeted package (all pre-existing tests must stay green).
go test ./internal/actor/merge/... -count=1

# New async tests only.
go test ./internal/actor/merge/... -count=1 -run 'TestMergeActor_(Async|Retry)'

# Full repository suite.
go test ./... -count=1
```

Expected:

- `TestMergeActor_AsyncOutboxSettlesViaTurnLockedRelayWithoutDeadlock` settles in `< 30 ms`,
  leaves `PendingAcks` empty and unregisters `DefaultAckRetryReminderName`.
- `TestMergeActor_RetryRefreshesLatestTargetSHAOnlyForMatchingMergeEpoch` shows sha3 for the
  same-epoch republish and sha2 for the cross-epoch republish.
- `TestMergeActor_AsyncAllIntakePathsReturnWithoutBlockingOnSlowSlotManager` reports each intake
  in `< 15 ms` while `ClaimSlot` blocks 300 ms.
- `TestMergeActor_AsyncModeRejectsUnpreRegisteredBranchAndNeverCallsRunActor` fails the enqueue
  and observes zero branch registrations.

Scope check: `git status --porcelain` lists only
`internal/actor/merge/{types,actor,merge_test}.go` and
`specs/107-merge-actor-async-outbox-and-fast-enqueue/`.
