# Quickstart: verifying the Issue #16 fix

```bash
# 1. Static gates
gofmt -l .
go vet ./...

# 2. Targeted actor tests (race enabled)
go test -race ./internal/actor/run/ ./internal/actor/merge/ -count=1

# 3. The new deadlock regressions
go test ./internal/actor/run/ -run 'MergeCandidateNotificationNeverCallsMergeActor|MergeCandidateTipPrecedence|OutOfOrderMergeRecovery' -v -count=1
go test ./internal/actor/merge/ -run 'FlushPendingAcks' -v -count=1

# 4. Full suite
go test ./... -count=1

# 5. Proof that no callback remains in the notification path
grep -n "GetMergeState" internal/actor/run/run_actor.go
# expected: a single hit inside Reconcile (~L1605)
```

Manual reproduction (Dapr mode): enqueue two candidates on one merge node, let the first complete
while `merge-ack-retry` is armed. Before the fix, `RunActor` blocks in `GetMergeState` and the run
stalls until turn-lock timeout; after the fix, the acknowledgement is accepted on the first delivery
and the second candidate dispatches immediately.
