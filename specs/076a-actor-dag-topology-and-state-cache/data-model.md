# Data Model: 076a

## 1. `internal/daprhost` — cached state manager

```go
type opKind int

const (
    opNone opKind = iota
    opAdd
    opUpdate
    opRemove
)

type trackedEntry struct {
    kind     opKind
    rawBytes []byte      // last durable value bytes (nil until read or saved)
    value    any         // staged value for opAdd/opUpdate
    ttl      time.Duration
}

type cachedStateManager struct {
    mu        sync.Mutex
    actorType string
    actorID   string
    client    daprclient.Client
    entries   map[string]*trackedEntry // key -> tracked change/cache entry
    absent    map[string]struct{}      // keys confirmed absent (no zero-value poison)
}
```

Invariants:

- `entries[k].kind ∈ {opNone, opAdd, opUpdate, opRemove}`.
- `rawBytes` is only interpreted for kinds `opNone`/`opAdd`/`opUpdate`; a removed entry has no
  readable value.
- `absent` is cleared for a key as soon as it is staged with `opAdd`/`opUpdate`.
- A successful `Save` refreshes `rawBytes` from the marshalled value and downgrades `opNone`.

## 2. `nodeStateRecord.DependsOn`

```go
type nodeStateRecord struct {
    // ... existing fields ...
    ParentDynamicAddr string   `json:"parent_dynamic_addr,omitempty"`
    DependsOn         []string `json:"depends_on,omitempty"`
}
```

`DependsOn` is canonical, sorted, deduplicated, and restricted to the DAG kinds
`worker|dynamic_worker|serialized_worker|merge|module|preserve`.

```mermaid
graph LR
  A[worker.a] --> D[dynamic_worker.fanout]
  D --> M[merge.main]
  D --> I0["dynamic_worker.fanout[k]"]
  S0["serialized_worker.chain[0]"] --> S1["serialized_worker.chain[1]"]
  MOD[module.sub] --> R[module.sub.worker.root]
```

Serialized edges: `i == 0` → `[coordinator]`; `i > 0` → `[instance(i-1)]`. Dynamic instances:
`[coordinator]`. Child-module roots with no in-module upstream: `[modulePrefix]`.

## 3. `NodeRunSummary` additions

```go
type NodeRunSummary struct {
    // ... existing fields ...
    DependsOn         []string `json:"depends_on,omitempty"`
    ParentDynamicAddr string   `json:"parent_dynamic_addr,omitempty"`
}
```

## 4. `GetRunStateResp.TrapDecisions`

```go
type GetRunStateResp struct {
    // ... existing fields ...
    TrapDecisions []node.DecisionCard `json:"trap_decisions,omitempty"`
}
```

Holds the RunActor-owned cards (merge hosts) so a single `GetRunState` exposes every parked human
gate.

## 5. `ListDecisionsReq.Status`

```go
type ListDecisionsReq struct {
    NodeAddr string                   `json:"node_addr,omitempty"`
    Status   node.DecisionCardStatus  `json:"status,omitempty"`
}
```

`Status == node.DecisionStatusPending` (`"PENDING"`) prunes to `WAITING_HUMAN`/`PAUSED` workers;
empty keeps historical behavior.

## 6. `RunActor.lastSnapshot`

```go
type RunActor struct {
    // ... existing fields ...
    lastSnapshot atomic.Pointer[GetRunStateResp]
}
```

Published only after a durable `saveStateLocked` or a successful `loadStateLocked` hit. Every
`GetRunState` return is `cloneGetRunStateResp(snapshot)`.
