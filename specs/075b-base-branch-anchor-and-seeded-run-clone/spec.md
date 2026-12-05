# Spec 075b — `sofa/base` anti-GC anchor branches + seeded self-contained diverged runs

## Summary

A diverged Run must survive deletion of the Run it diverged from. Today a fork copies plan
inputs into a new Run, but the commits the new Run starts from live only on the parent Run's
`sofa/work/...` and `sofa/ckpt/...` branches. Once the parent Run is deleted (blobs removed and
branches deleted), those commits become unreachable and the diverged Run can no longer clone or
re-fetch its base.

This slice introduces **anchor branches** (`sofa/base/<run>/<node>`) that pin an already
published commit on the source repository, plus the **seed path** that lets a Run start from
another Run's published work without re-executing the upstream DAG.

Scope is strictly the ledger / git CLI / `NodeActor` / `RunActor` layers. The HTTP/CLI surface and
the Terraform-style override merger belong to `075c`/`075d` and are out of scope.

## User stories

1. **As a Run operator**, when I diverge a Run from `worker.impl`, everything upstream of
   `worker.impl` is reused instead of re-executed, and the new Run starts `worker.impl` from the
   exact commit the parent published.
2. **As a Run operator**, deleting the parent Run never breaks the diverged Run: its anchor
   branches keep every reused commit reachable on the source repository.
3. **As a platform maintainer**, anchoring 15 commits costs one `git fetch` and one `git push`,
   not 15 of each.

## Functional requirements

### FR-1 Ledger base branch kind

- `git.KindBaseBranch = "base_branch"` is a valid managed `BranchKind`.
- `git.BaseBranchName(runID, canonicalNodeAddr)` returns
  `sofa/base/<sanitized runID>/<sanitized node key>`, reusing the existing sanitizers so the name
  is deterministic and collision-free.
- `Ledger.Register` for a base branch is:
  - **idempotent** for the same `(repoURL, branch, baseSHA)` — repeats are no-ops even with a
    different epoch;
  - **immutable** otherwise: a different `baseSHA` is rejected unless the caller advances
    `epoch > existing.Epoch`, which is the merge-conflict rework path;
  - still subject to owner/kind conflict and protected-source rejection.
- `Ledger.PlanCleanup` lists `sofa/base/...` entries for deletion together with work / checkpoint
  / merge branches, except protected sources and explicit preserves.

### FR-2 Batch anchor on the git CLI

- `CLIAdapter.AnchorBranchAtCommit(ctx, repoURL, commitSHA, targetBranch, auth)` delegates to
  `AnchorBranchesAtCommits`.
- `AnchorBranchesAtCommits(ctx, repoURL, []BranchAnchorSpec, auth)`:
  - validates every `CommitSHA` with `IsValidCommitSHA` and every `TargetBranch` as a managed
    branch name (`sofa/base/`, `sofa/work/`, `sofa/ckpt/` only) — `source` branches are never
    touched;
  - dedupes commit SHAs and works in exactly one throwaway bare repository;
  - issues **exactly one** `git fetch --depth=1 <repo> <unique sha...>`;
  - issues **exactly one** `git push <repo> <sha>:refs/heads/<branch> ...`.

### FR-3 Node seeding

- `node.ReusedNodeOrigin{SourceRunID, SourceEpoch}` records the provenance of a reused node.
- `NodeActor.SeedReusedNode(SeedReusedNodeReq)` marks a pristine node as already completed:
  `CurrentEpoch = 1`, `Status = SUCCEEDED`, outcome (work branch, commit SHA, result, artifacts),
  `ReusedFrom`, persisted. Repeated calls are no-ops; a node that already ran is never overwritten.
- `NodeActor.ResetForRerun` on a seeded node advances to `Epoch = 2`, `Status = PENDING`, clears
  `ReusedFrom` and the seeded outcome/checkpoints.

### FR-4 Seeded Run start

- `run.StartRunReq` carries `Lineage *DivergeLineage`, `SeededNodes`, `SeededArtifacts`,
  `SeededLedgerEntries`, `PinnedNodeBases`.
- `StartRun` applies the seeds, pinned bases and ledger entries after `seedPlanNodesRecursive`,
  then calls `NodeController.SeedReusedNode` for every reused worker (static workers, expanded
  `dynamic_worker` children) with bounded concurrency (`errgroup` limit 8), and only then runs the
  first `Reconcile`.
- A seeded upstream node is skipped by `Reconcile`; the diverged start node is dispatched
  immediately from its pinned `BaseSHA`.
- Lineage is persisted on `persistedRunState` and exposed by run detail/state reads.

## Non-functional requirements

- No new dependency; `golang.org/x/sync/errgroup` is already in `go.mod`.
- No re-implementation of `golden`; plan seeding still flows through `seedPlanNodesRecursive`.
- Tier 1 tests stay hermetic; the CLI anchor integration test runs only under `-tags integration`
  against a throwaway bare repo in `t.TempDir()`.

## Out of scope

- HTTP endpoints, `sofa diverge` CLI, HCL override merger (`075c`/`075d`).
- Any `internal/cli`, `internal/server`, `internal/worker`, `internal/sysinfo` or `web/` change.

## Acceptance criteria

- `gofmt -l .` prints nothing.
- `go vet ./...` passes.
- `go test ./internal/git ./internal/actor/node ./internal/actor/run -count=1` passes.
- `go test ./... -count=1` passes.
- `go test -tags integration ./internal/git -count=1` passes.
