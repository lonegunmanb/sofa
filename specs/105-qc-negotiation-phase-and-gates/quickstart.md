# Quickstart: QC Negotiation Validation

## Targeted Tests

```powershell
go test -v ./internal/session ./internal/worker/runner -run "Negotiation|Severity|CheckpointThreshold"
```

Expected: gate-lock, protocol-contract, all-accept, all-dispute, partial, exhaustion, and
disabled-negotiation tests pass.

## Quality Gates

```powershell
gofmt -l .
go vet ./...
go test ./internal/... ./cmd/... ./pkg/... -count=1
```

Expected: no formatting output, zero vet findings, all tests pass.

## Manual State Expectations

- Withdraw/downgrade of every blocker: no extra Work turn before publish.
- Accepted blockers: Work tools become available and only open blockers appear in the
  rework prompt.
- Over-budget dispute: failure reason contains
  `qc negotiation exhausted after <max> rounds`.
