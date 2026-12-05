# Quickstart 075b

## 1. Ledger anchor naming and cleanup (Tier 1)

```bash
go test ./internal/git -run 'TestLedger.*BaseBranch|TestAnchorBranchesAtCommitsSingle' -count=1
```

Expected: `sofa/base/<run>/<node>` names are deterministic, registering the same anchor twice is a
no-op, a different SHA without an epoch bump is rejected, and `PlanCleanup` lists the anchor.

## 2. Batch anchor against a real bare repo (Tier 2)

```bash
go test -tags integration ./internal/git -run TestCLIAdapter_AnchorBranches -count=1 -v
```

Expected: after force-rewriting `main` from `C1` to `C2`,
`sofa/base/run-1/worker_a` still resolves to `C1`, and a 15-branch batch issues one fetch and one
push.

## 3. Node seeding (Tier 1)

```bash
go test ./internal/actor/node -run TestNodeActor_SeedReusedNode -count=1
```

Expected: seed ⇒ `epoch=1 / SUCCEEDED / reused_from`; repeat ⇒ no-op; `ResetForRerun` ⇒
`epoch=2 / PENDING / reused_from=nil`.

## 4. Seeded diverged Run (Tier 1)

```bash
go test ./internal/actor/run -run TestRunActor_StartRunSeededDivergedNodes -count=1 -v
```

Fixture: `worker.plan -> worker.impl -> merge.integrate`.

Expected:

1. `worker.plan` is seeded, never dispatched, and reported by the fake controller's
   `SeedReusedNode` log.
2. `worker.impl` is dispatched on the very first reconcile with its pinned `BaseSHA`.
3. After `DeleteRun(run-1)` removes `runs/run-1/` blobs and `sofa/*/run-1/*` branches, `run-2`
   still reaches `SUCCEEDED`.

## 5. Full gates

```bash
gofmt -l .
go vet ./...
go test ./internal/git ./internal/actor/node ./internal/actor/run -count=1
go test ./... -count=1
go test -tags integration ./internal/git -count=1
```

All five must pass before the slice is committed.
