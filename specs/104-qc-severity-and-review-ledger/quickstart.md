# Quickstart Validation — QC Severity and Review Ledger

## Unit Validation

```powershell
go test ./internal/session ./internal/worker/spec ./internal/worker/runner ./internal/planner ./internal/applyeval -count=1
```

Expected:

- suggestion-only ledgers can pass;
- blocker-bearing ledgers reject pass and accept revise;
- invalid severity does not consume an ID;
- legacy snapshots restore blockers;
- recovered blockers appear in the first Work prompt;
- no recovered blocker means no prompt augmentation;
- `max_qc_negotiation_rounds` defaults to 10, accepts 0, and rejects invalid values.

## Full Gate

```powershell
gofmt -l .
go vet ./...
go test ./internal/... ./cmd/... ./pkg/... -count=1
```

Expected: empty formatting output and all commands exit successfully.
