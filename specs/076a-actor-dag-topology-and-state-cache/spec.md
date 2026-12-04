# Feature Specification: Actor DAG Topology Export, Single-Read State Cache, and `ListDecisions` Pruning

**Feature Directory**: `specs/076a-actor-dag-topology-and-state-cache/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/076a-actor-dag-topology-and-state-cache.md` (verbatim authority)

**Depends on**: Stage 5 (`055`)

## Goal

Provide the control-plane foundation for the infinite pan/zoom DAG canvas (`076`-`079b`) by:

1. Exporting the persisted DAG edge topology (`depends_on`) and dynamic-instance parentage
   (`parent_dynamic_addr`) plus RunActor-owned trap cards (`trap_decisions`) from `GetRunState`.
2. Replacing the Dapr SDK state manager with an equivalent that performs exactly one
   `GetActorState` RPC per cold key (the SDK's `Contains` + `Get` cold-load path double-reads and
   double-decrypts).
3. Pruning `ListDecisions` to candidates that can actually hold pending cards, fanning out with a
   bounded `errgroup`, and serving `GetRunState` from an immutable in-memory snapshot so reads
   never contend with `Reconcile`-held locks.

The slice changes no actor semantics beyond these three goals.

## User Scenarios & Testing

### User Story 1 - Topology-Ready Run State (Priority: P1)

A UI consumer calls `GetRunState` once and receives, for every DAG node, its normalized upstream
edges and, for expanded instances, the dynamic coordinator that owns them.

**Acceptance Scenarios**:

1. **Given** a plan `worker.a -> dynamic_worker.fanout -> merge.main`, **When** `GetRunState`
   runs, **Then** `merge.main.DependsOn == ["dynamic_worker.fanout"]`,
   `dynamic_worker.fanout.DependsOn == ["worker.a"]`, and every expanded
   `dynamic_worker.fanout[k]` has `ParentDynamicAddr == "dynamic_worker.fanout"` and
   `DependsOn == ["dynamic_worker.fanout"]`.
2. **Given** a nested `module.sub`, **When** `GetRunState` runs, **Then** child-module roots with
   no in-module upstream depend on `module.sub`, and top-level nodes that reference the module
   depend on `module.sub`.
3. **Given** a `serialized_worker`, **When** expanded, **Then** slice `i == 0` depends on the
   coordinator and slice `i > 0` depends on slice `i-1`.
4. **Given** any plan, **Then** no `source`, `sandbox`, `harness`, `model_provider`, `go_tool`,
   `external_tool`, `mcp_server`, `action`, or `trap` address appears in any `DependsOn`.
5. **Given** a parked RunActor-owned trap card on a merge host, **Then** it appears in
   `GetRunStateResp.TrapDecisions`.

### User Story 2 - Single-Read Actor State (Priority: P1)

Every cold actor activation loads its persisted state with exactly one `GetActorState` RPC, and a
missing key never poisons the cache, so the next `Contains` is authoritative.

**Acceptance Scenarios**:

1. **Given** an empty cache, **When** `Contains(ctx, k)` then `Get(ctx, k, &dst)` run, **Then**
   exactly one `GetActorState` is issued and `dst` holds the JSON bytes.
2. **Given** a missing key, **When** `Get` fails, **Then** `Contains` returns `(false, nil)`
   afterwards and no zero value is cached.
3. **Given** staged `Add` / `Set` / `Remove` changes, **When** `Save` runs, **Then** each change
   is JSON-marshalled into its own `upsert`/`delete` operation; a no-change `Save` issues no
   transaction; a failed transaction leaves the staging intact for retry.
4. **Given** a saved key, **When** `Get` runs, **Then** no additional `GetActorState` RPC occurs.

### User Story 3 - Pruned Decision Listing (Priority: P2)

`ListDecisions` only asks nodes that can hold pending human cards and fans out with bounded
concurrency, so a large run never serializes dozens of redundant `GetNodeState` calls.

**Acceptance Scenarios**:

1. **Given** `Status == node.DecisionStatusPending`, **When** `ListDecisions` runs, **Then** only
   `WAITING_HUMAN` and `PAUSED` workers are queried (0 calls for `PENDING`/`RUNNING`/`SUCCEEDED`/
   `FAILED` workers) and the results include the parked cards.
2. **Given** `Status == ""`, **Then** all historical answered cards are still returned.
3. **Given** a `NodeAddr`-scoped request, **Then** the existing early-return path is preserved.
4. **Then** results are sorted deterministically by `(NodeAddr, CardID)`.

### User Story 4 - Lock-Free Run State Reads (Priority: P2)

`GetRunState` returns the last durable snapshot without taking `a.mu`, so a slow git/config I/O
pass inside `Reconcile` never blocks a dashboard read.

**Acceptance Scenarios**:

1. **Given** a persisted run, **When** `Reconcile` blocks 200ms inside `ResolveBranchSHA` under
   `a.mu`, **Then** `GetRunState` returns the last snapshot in < 20ms.
2. **Given** a returned response, **When** the caller mutates `Nodes`/`Outputs`/`TrapDecisions`,
   **Then** a second `GetRunState` is unaffected.

## Frozen Invariants

- `DependsOn` is canonical, sorted, deduplicated, and contains only DAG node kinds
  (`worker`, `dynamic_worker`, `serialized_worker`, `merge`, `module`, `preserve`).
- `ParentDynamicAddr` remains a single field on `nodeStateRecord`; it is only re-exported.
- Exactly one `GetActorState` per cold key in the cached state manager.
- Absent keys never poison the cache.
- `Status == PENDING` pruning only queries `WAITING_HUMAN`/`PAUSED` workers.
- The in-memory snapshot is never handed out or mutated; every response is a deep copy.
- No action, trap, source, sandbox, harness, provider, tool, or MCP address is ever emitted as a
  DAG edge.

## Acceptance Criteria

- `internal/daprhost` implements the cached `actor.StateManagerContext` and all 6 actor types bind
  it unchanged; nil client still yields a nil manager.
- `GetRunStateResp` exposes `depends_on`, `parent_dynamic_addr`, and `trap_decisions` exactly as
  documented in `quickstart.md`.
- `ListDecisionsReq.Status` is an optional filter; empty status keeps historical behavior.
- `go test ./... -race` is clean; `gofmt -l .` and `go vet ./...` are clean.
