# Research: `merge.strategy` options

## Findings

### R1. Current state (verified in source)

- `internal/merge/spec/schema.go` registers `strategy` in `mergeAttributes`, defaults
  `Config.Strategy` to `"rebase"`, and rejects anything else with
  `%s strategy must be "rebase"`. The value is decoded with
  `workerspec.OptionalKnownString`, i.e. `golden`'s native expression evaluation is reused
  (no custom HCL loader is introduced).
- `internal/planner/export.go` already writes `"strategy": cty.StringVal(cfg.Strategy)`.
- `internal/applyeval/eval.go` `EvalMergeBase` already reads `strategy` and defaults empty to
  `"rebase"` into `MaterializedMerge.Strategy`.
- The value dead-ends: `internal/actor/run/run_actor.go` `reconcileMergeNodeLocked` builds
  `merge.EnqueueCandidateReq` without `Strategy`; `CandidateTicket`,
  `EnqueueCandidateReq`, `RunMergeCandidateRequest`, and runner
  `MergeCandidateRequest` have no `Strategy`; `merge_primitive.go` always calls
  `RebaseCandidate`.
- `internal/git/cli.go` already contains the reusable primitives:
  `parseNulSeparatedPaths`, `isRebaseInProgress`, `initIsolatedRepo`, `buildAuthEnv`,
  `validateBranchForCLI`, `fullBranchRef`, and the pinned deterministic
  author/committer identity used by `SquashCommitsSinceBase`
  (`sofa-worker` / `sofa-worker@sofa.local` with explicit `GIT_AUTHOR_DATE`).

### R2. Git semantics chosen

| Strategy | Command sequence | Success SHA | Conflict cleanup |
| --- | --- | --- | --- |
| `rebase` | `checkout -B candidate <cand>` + `rebase <target>` | `HEAD` (single parent lineage) | `rebase --abort` |
| `merge` | `checkout -B sofa-target <target>` + `merge --no-ff --no-edit <cand>` | `HEAD` (2 parents) | `merge --abort` |
| `squash` | `checkout -B sofa-target <target>` + `merge --squash <cand>` + `commit` | new single commit, or `TargetSHA` when no net diff | `reset --merge` |

`git merge --squash` never creates `MERGE_HEAD`, so `git reset --merge` is the correct
index/worktree cleanup; `merge --abort` requires the `MERGE_HEAD` created by a real merge.

### R3. Determinism

The squash commit must be reproducible: `SquashCommitsSinceBase` pins
`GIT_AUTHOR_NAME/EMAIL`, `GIT_COMMITTER_NAME/EMAIL` and both dates. `IntegrateCandidate`
reuses exactly that identity and derives the timestamps from the resolved candidate commit
(`git show -s --format=%at/%ct`), so replaying the same (target, candidate) pair yields the
same SHA. The message is derived only from the candidate branch and candidate SHA:
`sofa: squash <candidate-branch> (<candidate-sha>) onto <target-branch>`.

### R4. Empty-diff rule

`git merge --squash` of an already-contained candidate prints "Already up to date." and
stages nothing. `git diff --cached --quiet` exits 0 for an empty index diff; in that case the
adapter returns `RebasedSHA = TargetSHA` without creating an empty commit (an empty commit
would also make `PushCommit` a no-op but would pollute history).

### R5. Interface extension cost

Adding `IntegrateCandidate` to `git.Adapter` requires the six test fakes
(`internal/action/runtime`, `internal/checkpoint`, `internal/actor/run`,
`internal/worker/daemon`, `internal/worker/runner`) to implement it. `RebaseCandidate` is kept
on the interface and delegates to `IntegrateCandidate(..., StrategyRebase, ...)`, so the fakes'
existing scripted `RebaseCandidate` behavior is preserved by delegating in the fakes too.

### R6. Alternatives rejected

- A separate `MergeStrategy` git-only type would require stringly-typed conversion anyway; a
  named string type in `internal/git` gives one normalization point for actor, daemon, runner,
  and adapter.
- Reusing `SquashCommitsSinceBase` for `"squash"` would create the commit with `commit-tree`
  without checking out the target; it does not produce the same "merge --squash + commit"
  worktree the blueprint requires for gatekeeper verification, and it cannot model conflicts.
