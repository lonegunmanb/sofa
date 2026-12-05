# Research 075b — anchoring commits that no ref points at

## R1 — Why a branch is needed at all

`git fetch <url> <sha>` only works while the object exists on the remote. A force-push or an
unreachable-object GC (`git gc --prune=now`) deletes commits that no ref points at. A diverged Run
must therefore create a ref that keeps the exact reused commits reachable before the parent Run is
deleted. `sofa/base/<run>/<node>` is that ref: it is namespaced under the same `sofa/` prefix the
cleanup planner already owns, so `DeleteRun` can drop it and no user branch is touched.

## R2 — Fetching an explicit SHA

`git fetch <url> <sha>` (and batches of SHAs) works for local/file transports and for servers with
`uploadpack.allowReachableSHA1InWant` / `allowAnySHA1InWant`. Verified locally: after force-rewriting
`main` from `C1` to `C2`, `git fetch --depth=1 ../remote.git <C1>` still succeeds while `C1` is not
yet pruned, and `git push ../remote.git <C1>:refs/heads/sofa/base/run-1/worker_a` materializes the
anchor. This is why the anchor must be created **before** any GC window, i.e. immediately when a
parent Run is deleted or a child Run is created.

## R3 — One fetch, one push

`git fetch` accepts many refspecs/SHAs and `git push` accepts many `<src>:<dst>` pairs. Batching
removes the per-branch round trip that would otherwise dominate a 15-node divergence. The
implementation dedupes SHAs (several nodes usually share one upstream commit) and keeps a stable
first-seen order so the command shape is deterministic and testable.

## R4 — Why a recording fake rather than mocking exec

`CLIAdapter.runGit` is the single choke point for every git invocation. A package-internal
`runGit` hook lets a Tier 1 test record the exact `fetch`/`push` argument vector without spawning
git. The integration-tagged test then proves the same code path against a real bare repo.

## R5 — Seeding semantics on `NodeActor`

A reused node must look exactly like a node that ran and succeeded: `SUCCEEDED`, epoch 1, an
`Outcome` carrying work branch/commit/result/artifacts, plus `ReusedFrom` provenance. The RunActor's
`Reconcile` already skips non-`PENDING` worker/merge/module records, so no reconcile change is
needed — only state materialization. `ResetForRerun` already increments epoch and clears outcome;
it only needs to clear `ReusedFrom`, which yields exactly `Epoch = 2`, `PENDING`.

## R6 — Applying seeds before the first reconcile

`seedPlanNodesRecursive` rebuilds the plan snapshot from the archive every start. Seeds are applied
right after it: nodes present in the snapshot are updated in place; addresses absent from the
snapshot (expanded `dynamic_worker` children) are created as `worker` records so their parent can
aggregate them without re-expansion. Pinned bases are written into `rec.BaseSHA/BasedSource`, which
`resolveWorkerBasePair` already treats as a locked pair, so no dispatch-path change is needed.

## R7 — Ledger seeding

`Ledger.Restore` would replace protected sources. Registering each seeded entry through
`Register` instead reuses the production invariants (managed kind, owner, protected source) and
then the state snapshots the result.

## R8 — Alternatives rejected

- *Tag-based anchors* (`refs/tags/sofa-base/...`): tags are user-visible and `DeleteRemoteBranch`
  cannot remove them with a branch refspec.
- *Keep parent Run alive forever*: defeats `DeleteRun` semantics and leaks blobs.
- *Copy the whole commit graph into a bundle per child Run*: unbounded blob growth; anchors are
  O(branches).
