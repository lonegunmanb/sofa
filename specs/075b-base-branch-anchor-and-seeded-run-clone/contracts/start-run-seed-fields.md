# Contract — `StartRunReq` seed fields

All fields are optional; a request without them behaves exactly as before.

## Wire shape

```json
{
  "run_id": "run-2",
  "namespace": "default",
  "plan_blob_key": "runs/run-2/plan/plan.sofaplan",
  "plan_sha256": "…",
  "lineage": {
    "parent_run_id": "run-1",
    "diverged_from_node": "worker.impl",
    "base_mode": "published_commit"
  },
  "seeded_nodes": {
    "worker.plan": {
      "status": "SUCCEEDED",
      "based_source": "main",
      "base_sha": "<40-hex>",
      "repo_url": "https://github.com/example/sofa.git",
      "work_branch": "sofa/work/run-1/worker.plan_ab12cd34",
      "commit_sha": "<40-hex>",
      "result": "{\"slices\":3}",
      "artifacts": [{"id": "art-1", "…": "…"}],
      "reused_from": {"source_run_id": "run-1", "source_epoch": 1}
    }
  },
  "seeded_artifacts": {"art-1": {"id": "art-1", "…": "…"}},
  "seeded_ledger_entries": [
    {
      "repo_url": "https://github.com/example/sofa.git",
      "branch": "sofa/base/run-1/worker.plan_ab12cd34",
      "base_sha": "<40-hex>",
      "kind": "base_branch",
      "owner_node": "worker.plan",
      "epoch": 1,
      "registered": true
    }
  ],
  "pinned_node_bases": {
    "worker.impl": {"based_source": "main", "base_sha": "<40-hex>"}
  }
}
```

## Ordering contract inside `StartRun`

1. Archive download and source resolution (unchanged).
2. `ledger := git.NewLedger(protectedRefs...)`.
3. `seedPlanNodesRecursive` (unchanged) — the plan snapshot exists.
4. Apply `SeededLedgerEntries` via `ledger.Register`; snapshot into state. Invalid entries fail the
   start with `invalid_input`.
5. Apply `SeededNodes` — update snapshot records or create records for plan-absent addresses
   (expanded `dynamic_worker` children); merge artifacts into `PublishedArtifacts`.
6. Apply `PinnedNodeBases` — write `BaseSHA`/`BasedSource`(/`RepoURL`) onto the record so
   `resolveWorkerBasePair` locks the pair.
7. Persist state (unchanged durability point), sync operator/events.
8. Seed reused NodeActors with `errgroup` limit 8; failure returns `accepted=false` and no reconcile.
9. First `Reconcile` (`reason = "start_run"`).

## Idempotency

- `StartRun` on an existing Run returns the existing status without re-applying seeds.
- `SeedReusedNode` no-ops for an already-seeded node, so a redelivered `StartRun` cannot double
  seed.
- Seeded ledger registration is idempotent on `(repoURL, branch, baseSHA)`.

## Read model

`GetRunState` / run detail exposes `lineage` from `persistedRunState.lineage`, so the dashboard can
render "diverged from run-1 at worker.impl" after a cold start.
