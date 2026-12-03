# Quickstart: 056b-remove-merge-target-branch

## Focused verification

```bash
# Phase 1 — schema rejection
go test ./internal/merge/spec/... -count=1 -run 'TargetBranch|Schema'

# Phase 2 — planner export
go test ./internal/planner/... -count=1

# Phase 3 — apply-time eval
go test ./internal/applyeval/... -count=1

# Phase 4 — MergeActor + worker
go test ./internal/actor/merge/... ./internal/worker/daemon/... ./internal/worker/runner/... -count=1

# Phase 5 — RunActor + server
go test ./internal/actor/run/... ./internal/server/... -count=1
```

## Full gates

```bash
gofmt -l .            # must print nothing
go vet ./...          # must be clean
go test ./... -count=1
go test -tags integration ./internal/actor/merge/... ./internal/worker/daemon/... -count=1
```

## Web

```bash
cd web
[ -d node_modules ] || npm ci
npm run typecheck
npm run test -- --run
```

## Residual-proof greps

### 1. Removed shared-branch symbols (must be empty)

```bash
grep -rn "ALREADY_MERGED_SHARED_BRANCH\|ErrAlreadyMergedSharedBranch\|anyMergedIntoSharedBranch\|MergedIntoSharedBranch\|SharedTargetBranch" \
  --include=*.go --include=*.ts --include=*.vue internal pkg cmd web
```

### 2. HCL `target_branch` argument surface (must be empty except the negative test)

```bash
grep -rn "target_branch" \
  --include=*.go --include=*.ts --include=*.vue internal/merge internal/planner internal/applyeval web
```

Only `internal/merge/spec/schema_test.go` may still mention it, as the plan-time
rejection fixture.

### 3. Runtime merge-record key `target_branch` (intentionally retained)

`grep -rn "target_branch" internal/actor internal/worker` still reports hits on
`MergeTicket.TargetBranch`, `GetMergeStateResp.TargetBranch`,
`RunMergeCandidateRequest.TargetBranch`, `MergeCandidateResult.TargetBranch` and the
merged-run record's `target_branch` JSON key. **These are not the HCL argument.** They
carry the resolved merge destination and are now always
`git.WorkBranchName(runID, mergeNodeCanonicalAddr)`; deleting them would erase the
`EffectiveTargetBranch` return value. Blueprint §3 Phase 4 only mandates removing
`SharedTargetBranch` / `MergedIntoSharedBranch` from those structs, which is done.

`docs/` and `specs/` may still reference the removal.

## Manual smoke

```hcl
# examples/ — must fail at plan time
merge "integrate" {
  upstream      = source.project
  target_branch = "main"
  sources       = [worker.w1]
}
# Error: Unsupported argument ... "target_branch"
```
