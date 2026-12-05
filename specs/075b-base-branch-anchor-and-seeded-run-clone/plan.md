# Plan 075b — base anchor branches + seeded diverged runs

## Technical approach

Four independent, bottom-up layers; each layer is Red→Green before the next starts.

1. **Ledger (`internal/git/ledger.go`)** — pure domain. New `KindBaseBranch` plus
   `BaseBranchName`. `Register` gains a base-branch arm: idempotent on identical
   `(repoURL, branch, baseSHA)`, immutable otherwise unless `epoch` strictly advances. `PlanCleanup`
   already iterates every registered entry, so base anchors are cleaned like any other managed
   branch; a dedicated comment + test locks the behavior.
2. **Git CLI (`internal/git/cli.go`)** — new `BranchAnchorSpec` and
   `AnchorBranchesAtCommits`. One temp bare repo, one `fetch --depth=1` with deduped SHAs, one
   multi-refspec `push`. Command shape is asserted through a package-internal `runGit` test seam
   (a recording fake), and end-to-end against a real local bare repo under `-tags integration`.
3. **NodeActor (`internal/actor/node`)** — `SeedReusedNode` fills a pristine state with the reused
   outcome and provenance; `ResetForRerun` clears `ReusedFrom`. Persisted state and `GetState`
   expose `ReusedFrom`.
4. **RunActor (`internal/actor/run`)** — `StartRunReq` grows the seed fields; `StartRun` applies
   ledger entries, seeded node records/artifacts and pinned bases, persists, seeds NodeActors with
   `errgroup` (limit 8), then reconciles. Lineage is persisted and projected into `GetRunState`.

## Dependency direction

```
run ──uses──> node (SeedReusedNode)
 │              │
 │              └──uses──> artifact, runner
 └──uses──> git (Ledger, BranchEntry, BaseBranchName, WorkBranchName)
```

No package gains a new import cycle: `git` stays free of actor imports, `node` stays free of
`run`, and `run` already imports both.

## Data flow of a diverged start

```
075d (out of scope) plans a diverge
  → anchor parent commits on sofa/base/<run>/<node>
  → POST StartRun{Lineage, SeededNodes, SeededArtifacts, SeededLedgerEntries, PinnedNodeBases}
RunActor.StartRun
  → ledger.Register(seed entries) + Snapshot
  → seedPlanNodesRecursive (golden plan snapshot)
  → applySeededNodes (status/outcome/artifacts/ReusedFrom, dynamic parents, unknown dynamic children)
  → applyPinnedBases (rec.BaseSHA/BasedSource/RepoURL)
  → save state
  → errgroup(limit 8): NodeController.SeedReusedNode for every reused worker
  → Reconcile: seeded nodes are SUCCEEDED ⇒ skipped; pinned start node dispatched from BaseSHA
```

## Concurrency & failure handling

- `errgroup.Group` with `SetLimit(8)` bounds fan-out to NodeActors.
- A seeding failure aborts `StartRun` before the first `Reconcile`, so the Run never starts from a
  half-seeded DAG. State is already persisted, making a retry idempotent (`SeedReusedNode` no-ops).
- `SeedReusedNode` is idempotent so a retried `StartRun` (Dapr at-least-once delivery) is safe.

## Test strategy

| Layer | Tier | File |
| --- | --- | --- |
| Ledger kind/name/register/cleanup | 1 | `internal/git/ledger_test.go` |
| CLI batch command shape | 1 (recording fake) | `internal/git/ledger_test.go` |
| CLI anchor against real bare repo | 2 (`-tags integration`) | `internal/git/cli_integration_test.go` |
| Node seed → rerun transitions | 1 | `internal/actor/node/node_test.go` |
| Seeded pipeline + parent delete | 1 | `internal/actor/run/run_test.go` |

## Rollout / compatibility

`StartRunReq` fields are additive and optional; an empty request behaves exactly as before.
`KindBaseBranch` is additive, and no existing generated branch name changes. Existing persisted
runs deserialize with `ReusedFrom`/`Lineage` nil.
