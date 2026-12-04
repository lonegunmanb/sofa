# Contract: Git adapter integration capability

## Type

```go
type MergeStrategy string

const (
    StrategyRebase MergeStrategy = "rebase"
    StrategyMerge  MergeStrategy = "merge"
    StrategySquash MergeStrategy = "squash"
)

func NormalizeMergeStrategy(raw string) MergeStrategy // "" / whitespace -> StrategyRebase
```

## Adapter method

```go
IntegrateCandidate(
    ctx context.Context,
    repoURL, targetBranch, candidateBranch string,
    strategy MergeStrategy,
    workDir string,
    auth AuthConfig,
) (RebaseOutcome, error)
```

### Preconditions

- `repoURL`, `targetBranch`, `candidateBranch`, and `workDir` are validated
  (`validateRepoURLForCLI`, `validateBranchForCLI`, non-empty work dir).
- `workDir` is initialized as an isolated repo (`initIsolatedRepo`) and must not be reused.
- An unknown strategy returns an error; no mutation occurs beyond repo initialization.

### Postconditions

| Strategy | Success | Conflict |
| --- | --- | --- |
| `rebase` | `Conflicted=false`, `TargetSHA`=target tip, `RebasedSHA`=HEAD | `Conflicted=true`, `ConflictFiles` sorted, `rebase --abort` completed, no `rebase-merge`/`rebase-apply` dir |
| `merge` | `Conflicted=false`, `RebasedSHA`=HEAD with exactly 2 parents; when the candidate is already contained in the target Git creates no commit, so the documented no-op returns `RebasedSHA=TargetSHA` (single parent) | `Conflicted=true`, `ConflictFiles` sorted, `merge --abort` completed, clean `git status --porcelain` |
| `squash` | exactly one new commit with the candidate tree, or `RebasedSHA=TargetSHA` when no net diff | `Conflicted=true`, `ConflictFiles` sorted, `reset --merge` completed, clean `git status --porcelain` |

### Conflict vs. error classification

- Only unmerged index paths (`git -c core.quotepath=false diff --name-only --diff-filter=U -z`)
  make a failure a conflict. Errors from that collector are wrapped and returned, never swallowed.
- In-progress metadata (`MERGE_HEAD`, `rebase-merge`, `rebase-apply`) only signals that cleanup is
  required. A failure with a clean index (for example a clean merge whose commit finalization
  fails) is cleaned up and then returned as the original Git error, so it can never be reported as
  `rework_source` with an empty `ConflictFiles`.

### Invariants

- All Git invocations use `buildAuthEnv` and the isolated workspace; no host credentials or
  shared caches persist.
- No `.git` lock, partial merge, or in-progress rebase survives a returned result.
- The squash commit pins `GIT_AUTHOR_NAME/EMAIL`, `GIT_COMMITTER_NAME/EMAIL`, and both dates
  (`sofa-worker` / `sofa-worker@sofa.local`, timestamps from the candidate commit); the
  message is deterministic: `sofa: squash <candidate-branch> (<candidate-sha>) onto <target-branch>`.
- `RebaseCandidate(...)` remains on `Adapter` and delegates with `StrategyRebase`, preserving
  all existing callers.

## Consumer contract (`ExecuteMergeCandidate`)

1. Normalize `req.Strategy` with `NormalizeMergeStrategy`.
2. `IntegrateCandidate(...)`.
3. If `Conflicted` → `MergeStatusReworkSource` with `ConflictFiles` + `FailureReport`; never push.
4. Else run `RunGatekeepers` (when configured) on the integrated worktree; failure →
   `MergeStatusReworkSource`; never push.
5. Else `PushCommit(ctx, workDir, repoURL, targetBranch, RebasedSHA, TargetSHA, auth)` — unchanged
   lease protection for every strategy.
