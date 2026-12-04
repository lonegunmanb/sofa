# Tasks: 076a Actor DAG Topology, State Cache, ListDecisions Pruning

Legend: each story lists RED (failing test) tasks before GREEN (implementation) tasks.

## Story 1 — Single-read actor state (`internal/daprhost`)

- [x] T1.1 RED: `internal/daprhost/state_manager_test.go` — `countingClient` stub embedding
      `daprclient.Client`, overriding only `GetActorState`/`SaveStateTransactionally`.
      `TestActorStateManagerSingleReadOnContainsThenGet`.
- [x] T1.2 RED: `TestActorStateManagerAbsentKeyDoesNotPoisonContains`.
- [x] T1.3 RED: `TestActorStateManagerSaveTransactionOperations`.
- [x] T1.4 RED: `TestActorStateManagerNoErrorAfterSave`.
- [x] T1.5 Confirm RED: `go test ./internal/daprhost/ -run TestActorStateManager -count=1` fails.
- [x] T1.6 GREEN: `internal/daprhost/state_manager.go` (trackedEntry/opKind, Contains/Get/Add/Set/
      SetWithTTL/Remove/Save/Flush per `contracts/state-manager.md`).
- [x] T1.7 GREEN: rewire `NewActorStateManager` in `internal/daprhost/manager.go`; drop the
      `actorstate` import.
- [x] T1.8 REFACTOR: `go test ./internal/daprhost/... -count=1` green; `components_test.go`
      untouched and still passing.

## Story 2 — Topology-ready run state (`internal/actor/run`)

- [x] T2.1 RED: `TestGetRunStateExportsDAGTopology` in `run_test.go`.
- [x] T2.2 RED: `TestGetRunStateExportsTrapDecisions`.
- [x] T2.3 GREEN: `types.go` — `NodeRunSummary.DependsOn`/`ParentDynamicAddr`,
      `GetRunStateResp.TrapDecisions`, `ListDecisionsReq.Status`.
- [x] T2.4 GREEN: `nodeStateRecord.DependsOn` + `dependsOnForPlanNode` helper; wire into
      `seedPlanNodesRecursive` and `ensureNodeRecord` (module-root injection included).
- [x] T2.5 GREEN: dynamic expansion `DependsOn=[canon]`; serialized expansion `[canon]` / `[prev]`.
- [x] T2.6 GREEN: `GetRunState` projects `DependsOn` (cloned) + `ParentDynamicAddr` + cloned
      `TrapDecisions`.

## Story 3 — Pruned decision listing

- [x] T3.1 RED: `TestListDecisionsPrunesByWorkerStatus` (10 `SUCCEEDED`, 5 `PENDING`,
      1 `WAITING_HUMAN`, 1 `PAUSED`; counting `NodeController`).
- [x] T3.2 GREEN: `ListDecisions` locked-read → unlock → `errgroup.SetLimit(8)` fan-out →
      prune → append trap cards → sort by `(NodeAddr, ID)`.
- [x] T3.3 GREEN: preserve the `NodeAddr` early-return path unchanged.

## Story 4 — Lock-free run state reads

- [x] T4.1 RED: `TestGetRunStateServesSnapshotWhileReconcileHoldsLock`.
- [x] T4.2 RED: `TestGetRunStateSnapshotIsImmutable`.
- [x] T4.3 GREEN: `RunActor.lastSnapshot atomic.Pointer[GetRunStateResp]`,
      `buildRunStateRespLocked`, `cloneGetRunStateResp`.
- [x] T4.4 GREEN: publish in `loadStateLocked` (hit) and at the end of every successful
      `saveStateLocked`.
- [x] T4.5 GREEN: `GetRunState` fast path returns a clone without `a.mu`; locked fallback when nil.

## Verification gates

- [x] V1 `gofmt -l .` prints nothing.
- [x] V2 `go vet ./...` passes.
- [x] V3 `go test ./internal/daprhost/... ./internal/actor/run/... -count=1` passes.
- [x] V4 `go test ./internal/daprhost/... ./internal/actor/run/... -count=1 -race` passes.
- [x] V5 `go test ./... -count=1` passes.

## QC repair round 1

- [x] Q1.1 RED: `TestListDecisionsIncludesCoordinatorHosts` — coordinator-owned cards must appear
      in both the PENDING and the unfiltered listing.
- [x] Q1.2 GREEN: `decisionHostKind` widens the candidate selection to
      `worker|dynamic_worker|serialized_worker` per `contracts/list-decisions.md` step 1; pruning
      stays keyed on status so only `WAITING_HUMAN`/`PAUSED` hosts are queried for `Status=PENDING`.
- [x] Q2.1 RED: `TestDependsOnInjectsModuleRootForDependencyFreeNode` — a child-module root whose
      `Dependencies` list is *empty* (not merely filtered) must still depend on its module host.
- [x] Q2.2 GREEN: `dependsOnForPlanNode` only short-circuits on `p == nil`, so an empty
      `Dependencies` list falls through to the module-root injection.
- [x] Q3 Both regressions were re-confirmed RED against the pre-repair code (nil / missing cards),
      then GREEN after restoring the fixes.

## QC repair round 2

- [x] Q4.1 RED: `TestListDecisionsPropagatesFanOutError` — a `GetNodeState` RPC failure must abort
      the listing and surface the underlying error.
- [x] Q4.2 GREEN: `ListDecisions` returns the `errgroup.Wait()` error instead of discarding it; the
      wrapped error names the failing node address.
- [x] Q4.3 `TestListDecisionsToleratesNilNodeState` pins the invariant that must NOT change: a nil
      `GetNodeStateResp` is "no cards", never a failure (Dapr materializes a never-dispatched
      virtual actor as empty state, so an unfiltered listing must not break on it).
- [x] Q4.4 Confirmed the propagation test RED against the reverted `_ = g.Wait()` code, then GREEN.

## Verification evidence (captured)

- `gofmt -l .` → no output.
- `go vet ./...` → no output (VET_OK).
- `go test ./internal/daprhost/... ./internal/actor/run/... -count=1` →
  `ok internal/daprhost 0.006s`, `ok internal/actor/run 0.839s`.
- `go test ./internal/daprhost/... ./internal/actor/run/... -count=1 -race` →
  `ok internal/daprhost 1.032s`, `ok internal/actor/run 3.231s`.
- `go test ./... -count=1` → 53 packages `ok`, 0 `FAIL`, exit 0.
