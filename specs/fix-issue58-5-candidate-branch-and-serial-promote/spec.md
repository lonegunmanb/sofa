# Issue #58 Track 3c — Candidate Branch Namespace & Serialized Work Promotion

## Problem

Workers currently push directly to the shared managed ref `sofa/work/<run>/<node>`. Concurrent epochs (and the merge host's own `sofa/work/...` ref) can race the same ref, and a worker push that is still in flight when a rework epoch starts can move the shared baseline underneath the next promotion. A candidate ref that uses the same namespace also collides with Git directory/file (D/F) ref locking (`sofa/work/<run>/<node>` vs `sofa/work/<run>/<node>/e<epoch>`).

## Requirements

### R1 — Independent candidate namespace

- Add `git.KindCandidateBranch` and `git.CandidateBranchName(runID, canonicalNodeAddr, epoch)` returning `sofa/candidate/<sanitized-run>/<sanitized-node>/e<epoch>`.
- Keep `git.WorkBranchName(runID, canonicalNodeAddr)` (`sofa/work/<run>/<node>`) unchanged for downstream HCL, `after` chains and `diverge`.
- Candidate refs are managed: ledger validation/snapshot/cleanup and anchor authorization include `sofa/candidate/`.
- `NodeActor` accepts a candidate registration only when `req.Epoch == state.CurrentEpoch` and the branch is exactly `git.CandidateBranchName(state.RunID, state.NodeAddr, req.Epoch)`.
- Seeded-ledger validation accepts candidate entries only under the child Run's own candidate prefix.
- `DeleteRun` and diverge rollback cleanup delete candidate refs through the existing ledger cleanup plan.
- `WorkerRunner.publishWorkBranch` registers and pushes only the candidate ref. Publishing is create-only on an absent ref and a no-op when the ref already serves the same squashed SHA; it never moves an existing candidate ref and never writes `sofa/work/...`.

### R2 — Serialized shared-work promotion barrier

- `DefaultTaskDispatcher` serializes Git push/promote execution per `(normalized repo URL, target ref)`.
- `RunActor` owns a ref-scoped promotion state machine independent of `rec.CurrentEpoch` so reworks never erase an in-flight promotion. It records `PromotedSHA` and `InFlightSHA` in a `WorkPromotions` map keyed by `(normalized repo URL, target ref)`.
- A promotion is launched with `AnchorBranchAtCommit` only after the previous promotion for that ref is confirmed promoted or reconciled via `ls-remote`; when the remote tip is unknown (lost callback, timeout, restart) the actor reconciles before launching the next promotion.
- `after` chains, MergeActor candidate enqueue, downstream dependent dispatch, serialized slice successors and Run outputs are gated on `rec.CommitSHA == promo.PromotedSHA && promo.InFlightSHA == ""` (or an after-chain/external merge result that supersedes it) for the authoritative epoch.

### R3 — Merge-side candidate SHA verification

- `RunActor` passes `CandidateCommitSHA` (`rec.CommitSHA`) with the enqueue request through `MergeActor` → daemon → `ExecuteMergeCandidate` → `git.Adapter.IntegrateCandidate`.
- `CLIAdapter.IntegrateCandidate` fetches `refs/remotes/sofa/candidate`, resolves the fetched SHA immediately, and rejects a mismatch with the control-plane-approved SHA.
- Rebase/merge/squash integrate the already-fetched SHA and never re-read the remote candidate ref.

## Acceptance Scenarios

1. `CandidateBranchName` is deterministic, namespaced under `sofa/candidate/`, and never under an existing work ref path.
2. Worker publication produces one create-only candidate push and reports the candidate ref as its outcome branch.
3. A stale/wrong candidate registration or unexpected candidate name is rejected by the NodeActor.
4. Two promotions of the same shared work ref cannot execute concurrently; after a lost callback, an `ls-remote` reconciliation converges before the next `AnchorBranchAtCommit`.
5. Downstream nodes, merges, after chains and outputs remain locked until the authoritative commit is promoted to `sofa/work/<run>/<node>`.
6. `IntegrateCandidate` rejects a candidate whose fetched SHA differs from `CandidateCommitSHA` before any rebase/merge/squash.
