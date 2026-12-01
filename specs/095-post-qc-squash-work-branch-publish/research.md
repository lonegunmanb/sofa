# Research: Post-QC Squashed `work_branch` Publication

## Findings

### R-1 — Slice 094 prerequisite is absent in the current tree

`grep -rn "SquashCommitsSinceBase" --include=*.go` returned no matches, and
`internal/git/adapter.go`'s `Adapter` interface has no squash method. Slice 095 declares slice
094 as a hard prerequisite, and the verification gates require
`TestCLIAdapter_SquashCommitsSinceBaseIntegration`.

**Decision**: implement the slice 094 Git boundary verbatim from blueprint §2.2 as a
tightly-coupled prerequisite inside this slice. No guesswork is involved: the blueprint pins the
signature, short-circuit rules, plumbing commands, identity, and timestamp source.

### R-2 — Checkpoint commit chain shape

`checkpoint.Manager.SaveCheckpoint` calls `CommitAllAndPush` exactly once per
`sofa_checkpoint` invocation and once more for the final verified checkpoint
(`worker_runner.go` Step 3). A worker turn that calls `sofa_checkpoint` twice therefore yields
three commits: two mid-turn plus the final one. This makes the deterministic harness for
"3 checkpoint commits" straightforward: call `sofa_checkpoint` twice, then `sofa_complete_work`.

### R-3 — Deterministic timestamps and identity

`CLIAdapter` initializes isolated repositories with `user.name=sofa-worker` and
`user.email=sofa-worker@sofa.local`. Reusing that identity plus
`GIT_AUTHOR_DATE`/`GIT_COMMITTER_DATE` derived from the source head's `%at`/`%ct` makes
`commit-tree` fully deterministic for a given `(baseSHA, headSHA, message)` triple.

### R-4 — `commit-tree` never touches the worktree

`git commit-tree` only writes an object and prints the new SHA. It ignores the index and
checked-out `HEAD`, so the trusted repo of `container_nesting` remains byte-identical and no
reset/sync is required.

### R-5 — Net-zero workers

Checkpoint saves already skip committing when the tree is unchanged (`CommitAllAndPush`
`committed=false`), so `finalCommitSHA == baseSHA` for read-only workers. The squash boundary
short-circuits on `headSHA == baseSHA` or equal trees to `(baseSHA, false, nil)` preserving the
existing read-only publication behavior.

### R-6 — Existing test fakes affected by the interface change

`git.Adapter` implementations that need the new method: `CLIAdapter` (production),
`internal/worker/runner` `fakeGitAdapter`, `internal/checkpoint` `fakeGitAdapter`, and
`internal/actor/run` `fakeGitAdapter`. `timelineGitAdapter` embeds `*git.CLIAdapter` and
inherits it. The runner fake defaults to `(headSHA, true, nil)` when no squash SHA is scripted,
so all pre-existing publish assertions keep their prior SHAs.

### R-7 — Zero-change integration coverage

No existing integration test publishes a work branch for a read-only (zero-change) worker; the
container-gated worker integrations all make changes. Tier 1 `TestWorkerRunner_PublishZeroChangeWorkerReturnsBaseSHA`
covers the passthrough contract; Tier 2 uses `TestCLIAdapter_SquashCommitsSinceBaseIntegration`'s
net-zero case for real-Git evidence.

### R-8 — Checkpoint-chain observability in Tier 2 (verified during implementation)

Container-free integration scenarios (`TestWorkerRunnerHostRuntimeEndToEndIntegration`,
`TestWorkerRunnerHostQCGatekeeperMutationWithCleanTreeIntegration`,
`TestWorkerRunnerNestingCheckpointPublishesFromTrustedRepoIntegration`) each save exactly ONE
periodic checkpoint plus the final one, so `git rev-list --count baseSHA..sofa/ckpt/.../e<epoch>`
is `1`, not `> 1`. Asserting `> 1` would therefore encode a false expectation. The Tier 2
invariant actually provable from the remote is *immutability*: the checkpoint branch is still
observable, still carries its own commit, and its tip is NOT the published squashed SHA. The
multi-commit chain (`rev-list --count == 1` on the published branch vs `3` raw checkpoint commits)
is proven by the Tier 1 harness (`TestWorkerRunner_PublishSquashesCheckpointsBeforePush`, three
`saveCheckpoint` calls) and by `TestCLIAdapter_SquashCommitsSinceBaseIntegration` (three real
commits collapse to one).

### R-9 — Zero-change publication push

A zero-change worker leaves `finalCommitSHA == baseSHA`, so `SquashCommitsSinceBase` returns
`(baseSHA, false, nil)` and no commit is synthesised. The pre-existing publication path is left
untouched, which means that when the remote branch tip is still unknown the base SHA may still be
pushed (harmless, and identical to the behaviour before this slice). Tier 1 asserts that no
synthetic commit is ever published.
