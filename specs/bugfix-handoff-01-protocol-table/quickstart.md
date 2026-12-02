# Quickstart: Unified Handoff Protocol Tables

## Prerequisites

- Go 1.27.3 or the repository's configured Go toolchain
- Repository root: `D:\project\sofa`

## Validate the Slice

Run the mandatory protocol tests first:

```powershell
go test ./internal/protocol/... -v -count=1
```

Expected outcome: all mandatory replay, late-response, duplicate-rework, validation, and step-context tests pass.

Run formatting, vetting, and the requested broader suites:

```powershell
gofmt -l .
go vet ./...
go test ./internal/... ./cmd/... ./pkg/... -count=1
```

Expected outcome: formatting output is empty, vet exits zero, and all selected packages pass.

## Useful Test Scenarios

- Historical completion after a canceled enqueue becomes MERGED with immediate reconcile.
- Late TICKET_ACTIVE/ENQUEUE_RPC_FAILED after rework or merge never rolls state back.
- Five same-epoch rework deliveries increment exactly once.
- Caller deadline cancellation does not terminate an independently timed step.
- Mutated table copies fail validation for every frozen invariant.

## Scope Check

Verify no production file under `internal/actor` or `internal/worker` changed:

```powershell
git diff --name-only -- internal/actor internal/worker
```

Expected outcome: no output.
