# Implementation Plan: 076a Actor DAG Topology, State Cache, ListDecisions Pruning

**Blueprint**: `docs/stage6/076a-actor-dag-topology-and-state-cache.md`

## Technical Context

- **Backend**: Go (`github.com/lonegunmanb/sofa`), `github.com/dapr/go-sdk@v1.16.0`,
  `github.com/lonegunmanb/golden`.
- **Touched packages**: `internal/daprhost`, `internal/actor/run`.
- **New dependency**: none. `golang.org/x/sync/errgroup` is already a direct dependency.
- **Test tiers**: Tier 1 unit tests (no processes/network/Dapr sidecar). No Tier 2 additions.

## Constitution Check

| Principle | Check |
|---|---|
| I. Spec-driven development | Spec, plan, research, data model, contracts, quickstart, tasks authored before code. |
| II. No monolith | Three narrowly scoped, independently testable goals in two packages. |
| III. Leverage upstream libraries | Reuses `daprclient.Client.GetActorState`/`SaveStateTransactionally`, `plan.NodeSpec.Dependencies`, golden-native `depends_on`, `errgroup`; no SDK capability is re-implemented beyond the documented `StateManagerContext` adapter the repo already owned. |
| IV. TDD | Every story has failing tests authored first (RED) and then green. |
| V. Runtime safety invariants | No new trust in LLM output; topology is derived from frozen plan metadata and persisted state only. |

## 1. Cached State Manager (`internal/daprhost/state_manager.go`)

`NewActorStateManager(actorType, actorID, client)` returns a private `*cachedStateManager`
implementing `actor.StateManagerContext`, or `nil` for a nil client (unchanged contract).

State:

```go
type opKind int
const (opNone opKind = iota; opAdd; opUpdate; opRemove)

type trackedEntry struct {
    kind     opKind
    rawBytes []byte // last known durable/deserialized bytes
    value    any    // staged value for opAdd/opUpdate
    ttl      time.Duration
}

type cachedStateManager struct {
    mu       sync.Mutex
    actorType, actorID string
    client   daprclient.Client
    entries  map[string]*trackedEntry
    absent   map[string]struct{}
}
```

Method semantics are pinned by `contracts/state-manager.md`:

- `Contains`: cache → `(kind != opRemove, nil)`; `absent` → `(false, nil)`; else one
  `GetActorState`; empty `Data` records `absent` without caching, otherwise caches a **clone** of
  the bytes with `opNone` and returns true.
- `Get`: cache with `opRemove` → error; with staged `value` → reflect-assign; otherwise
  `json.Unmarshal(rawBytes, reply)`. On a miss, one `GetActorState`; empty `Data` records
  `absent` and returns an error with **no** zero-value cache write.
- `Add`: requires absence (`absent` or a single `GetActorState` miss); a staged `opRemove`
  downgrades to `opUpdate`.
- `Set`/`SetWithTTL`: `opAdd` for a fresh key, `opUpdate` for a cached key; stores the value.
- `Remove`: drops a staged `opAdd`; otherwise stages `opRemove`.
- `Save`: marshal every `opAdd`/`opUpdate` value with `json.Marshal` into **its own**
  `ActorStateOperation` (`upsert`/`delete`), call `SaveStateTransactionally` once; no changes →
  `nil` and no RPC; on success downgrade to `opNone` and refresh `rawBytes`; on failure leave the
  staging untouched.
- `Flush`: identical to the SDK — drop `opRemove` entries, downgrade the rest to `opNone`.

## 2. DAG Topology Export (`internal/actor/run`)

- `nodeStateRecord.DependsOn []string` (`json:"depends_on,omitempty"`).
- `NodeRunSummary.DependsOn`, `NodeRunSummary.ParentDynamicAddr`.
- Compute edges in `seedPlanNodesRecursive` and `ensureNodeRecord` with a shared helper
  (`dependsOnForPlanNode`) that filters `n.Dependencies` by DAG kind, canonicalizes with the
  module prefix, sorts, dedupes, and injects `[]string{modulePrefix}` for child-module nodes with
  no in-module upstream.
- Dynamic expansion sets `DependsOn: []string{canon}` and keeps `ParentDynamicAddr: canon`.
- Serialized expansion sets `DependsOn` to `[canon]` for `i == 0` and
  `[dynamicInstanceCanon(canon, keys[i-1])]` for `i > 0`.

## 3. Snapshot Publication (`internal/actor/run/run_actor.go`)

- `RunActor.lastSnapshot atomic.Pointer[GetRunStateResp]`.
- `buildRunStateRespLocked(st)` = current `GetRunState` projection body + `attachSerializedSlices`
  + sorting, with a full deep copy of every map/slice, and `TrapDecisions` cloned.
- Publish after a successful `loadStateLocked` hit and after each successful
  `saveStateLocked` (pointer assigned only after the state is durable).
- `GetRunState` reads the pointer without `a.mu`; non-nil → return `cloneGetRunStateResp(snap)`;
  nil → locked fallback.
- `cloneGetRunStateResp` is the single deep-copy routine used for both publication isolation and
  response isolation.

## 4. `ListDecisions` Fan-Out

- Read `runID`, cloned `TrapDecisions`, and candidate addresses under the lock, release it, then
  `errgroup` with `SetLimit(8)` into an index-addressed slice.
- `Status == node.DecisionStatusPending` keeps only `WAITING_HUMAN`/`PAUSED` workers.
- Append trap cards, sort by `(NodeAddr, CardID)`, preserve the `NodeAddr` early-return.

## Complexity Tracking

**`GetRunStateResp` projection snapshot instead of `persistedRunState`.** The blueprint permits
either. Caching the built projection avoids re-running `attachSerializedSlices`, sorting, and the
per-dispatch deep copy on every read while keeping the published value immutable. The trade-off is
that the projection must be rebuilt on every durable transition; `saveStateLocked` is already the
single durable choke point, and `loadStateLocked` covers cold activation, so no publication point
is missed. Deep-copying on return is mandatory because `atomic.Pointer` shares the response struct
with concurrent readers.
