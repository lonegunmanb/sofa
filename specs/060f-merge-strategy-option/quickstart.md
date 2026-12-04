# Quickstart: verifying `merge.strategy`

## Fast unit gate

```bash
gofmt -l .
go vet ./...
go test ./... -count=1
```

## Focused unit suites

```bash
go test ./internal/merge/spec/... ./internal/applyeval/... ./internal/planner/... -count=1
go test ./internal/worker/runner/... ./internal/worker/daemon/... -count=1
go test ./internal/actor/merge/... ./internal/actor/run/... -count=1
```

## Real Git integration gate

```bash
go test -tags=integration ./internal/git/ -run 'Integrate|RebaseCandidate' -count=1
```

## Manual smoke test

```hcl
merge "integrate" {
  upstream = worker.discover
  sources  = dynamic_worker.verify
  strategy = "squash" # or "rebase" (default) / "merge"
}
```

- `rebase` → linear candidate history on `sofa/work/<run>/<merge>`.
- `merge` → `git rev-list --parents -n 1 HEAD` shows two parents.
- `squash` → exactly one new commit; no commit when the candidate adds no diff.
- Any conflict → `rework_source`, populated `ConflictFiles`, no push.
