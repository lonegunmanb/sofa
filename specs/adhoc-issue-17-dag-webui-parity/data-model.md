# Data Model: Issue #17 Run DAG WebUI parity

Everything here is a **wire** shape. No persisted state is added: `persistedRunState` and
`nodeStateRecord` keep their JSON schema; the event frames are projections of the records that have
already been committed by `saveStateLocked`.

## 1. Go side (`internal/actor/run`)

Two helpers are added next to `syncOperatorAndEvents`. Neither is an Actor RPC, neither mutates
state, and both are called with `a.mu` released.

```go
// topologyAddedNode is one instance a planning pass materialized.
type topologyAddedNode struct {
	NodeAddr string `json:"node_addr"`
	NodeID   string `json:"node_id,omitempty"`
	Kind     string `json:"kind"`
	Parent   string `json:"parent,omitempty"`
}

// topologySnapshot is the immutable description a caller hands to publishTopologyChangedEvent
// after the actor lock is released.
type topologySnapshot struct {
	Reason string
	Epoch  uint64
	Added  []topologyAddedNode
}

// publishNodeStateEvent publishes one node_status frame. `rec` is the post-transition snapshot.
func (a *RunActor) publishNodeStateEvent(
	ctx context.Context,
	runID string,
	rec *nodeStateRecord,
	status node.NodeStatus,
	priorStatus node.NodeStatus,
	errMsg string,
)

// publishTopologyChangedEvent publishes one topology_changed frame.
func (a *RunActor) publishTopologyChangedEvent(
	ctx context.Context,
	runID string,
	snapshot topologySnapshot,
)
```

### 1.1 `node_status` payload (map[string]any sent to `PublishEvent`)

| JSON key | Source | Notes |
|----------|--------|-------|
| `kind` | literal | `"node_status"` |
| `run_id` | `runID` param (falls back to `a.ID()`) | |
| `node_addr` | `rec.Address`, fallback `rec.CanonicalAddress` | plan form `name` / `name[index]` |
| `node_id` | `rec.CanonicalAddress` | only when non-empty |
| `block_kind` | `rec.Kind` | |
| `status` | `status` param | |
| `prior_status` | `priorStatus` param | |
| `epoch` | `int64(rec.CurrentEpoch)` | **always present, `0` included** |
| `error` | `errMsg` | only when the trimmed text is non-empty |
| `ts` | `a.opts.Clock().UTC().Format(time.RFC3339Nano)` | |

Dedupe rule: return early when `priorStatus == status` **and** `priorErr == errMsg`
(trimmed), where `priorErr` is the error captured **before** the transition and `errMsg` is the
post-transition error (`rec.ErrorMessage` at publish time). Comparing the post-transition error with
itself would collapse the rule to `priorStatus == status` and swallow an error-only transition — a
re-failure that keeps its status but changes its message is new information and must be published.
This keeps an unchanged ack a no-op.

### 1.2 `topology_changed` payload

| JSON key | Source |
|----------|--------|
| `kind` | literal `"topology_changed"` |
| `run_id` | `runID` param |
| `reason` | `snapshot.Reason` — one of `dynamic_worker_expanded`, `serialized_worker_expanded`, `merge_candidate_enqueued`, `merge_candidate_result`, `node_event` |
| `added` | `[]map[string]any{{node_addr, node_id?, kind, parent?}}` in snapshot order |
| `epoch` | `int64(snapshot.Epoch)` (always present, `0` included) |
| `ts` | actor clock, `RFC3339Nano` UTC |

### 1.3 Planning-pass capture

`reconcilePlanResult` gains two unexported fields:

```go
topologyAdded []topologyAddedNode
topologyEpoch uint64
```

They are filled only by the `dynamic_worker` expansion branch
(`if !rec.DynamicExpanded { … rec.DynamicExpanded = true … }`), where every
`dynamicInstanceCanon(canon, k)` record is appended with `NodeAddr = inst.Address`,
`NodeID = inst.CanonicalAddress`, `Kind = inst.Kind`, `Parent = canon`. `DynamicExpanded` latches, so
a second planning pass in the same `Reconcile` call cannot re-add the same instances.

Wiring points (all publish **after** `a.mu.Unlock()`):

1. `Reconcile` — planning pass: one `topology_changed{reason: "dynamic_worker_expanded"}` when a
   `dynamic_worker` slice expanded, and one `topology_changed{reason: "serialized_worker_expanded"}`
   when a `serialized_worker` slice expanded (each carries its own `added` instances).
2. `Reconcile` — dispatch loop: one `node_status` per mutated record (`priorStatus` captured before
   the mutation), skipped when `failedRun`.
3. `Reconcile` — enqueues loop: `topology_changed{reason: "merge_candidate_enqueued"}` when a merge
   track transitioned (topology only — the enqueues loop never publishes `node_status`).
4. `OnNodeEvent` — one `node_status` for the notified node, plus `topology_changed{reason:
   "node_event"}` when `len(resetActs) > 0 || advanceAct != nil || rec.ParentDynamicAddr != ""`.
5. `OnMergeCandidateResult` — one `node_status` for the merge record, plus
   `topology_changed{reason: "merge_candidate_result"}`.
6. `OnAfterStepResult` (after_chain.go) — one `node_status` for the host node in both the failure and
   the success branch.

## 2. TypeScript mirror (`web/src/views/RunDetailView.vue` + `web/src/lib/dagLayout.ts`)

These are local interfaces; `web/src/api/types.ts` is owned by another slice and is NOT touched.

```ts
/** `sofa.run.events` frame kind. */
export type RunEventKind = 'node_status' | 'topology_changed'

export interface NodeStatusRunEvent {
  kind: 'node_status'
  run_id: string
  node_addr: string
  node_id?: string
  block_kind: string
  status: string
  prior_status: string
  epoch: number
  error?: string
  ts: string
}

export interface TopologyChangedRunEvent {
  kind: 'topology_changed'
  run_id: string
  reason:
    | 'dynamic_worker_expanded'
    | 'serialized_worker_expanded'
    | 'merge_candidate_enqueued'
    | 'merge_candidate_result'
    | 'node_event'
  added: Array<{ node_addr: string; node_id?: string; kind: string; parent?: string }>
  epoch: number
  ts: string
}
```

`RunDetailView` reads the frame defensively (`Record<string, unknown>`): a missing `epoch` must fall
back to `ev.epoch` and then to the node's current epoch, and `epoch === 0` is a valid value that must
be rendered as `e0` on the card (NFR-4).

## 3. DAG layout additions (`web/src/lib/dagLayout.ts`)

```ts
/** How an edge is drawn: the source block kind decides the style family. */
export type DagEdgeKind = 'plain' | 'dynamic_worker' | 'serialized_worker'

/** The painted stroke style, resolved from BOTH endpoints. */
export type DagEdgeState = 'pending' | 'waiting' | 'done' | 'failed'

export interface DagEdgePaint {
  state: DagEdgeState
  /** A live inflow (started producer → running consumer) drawn on the animated layer. */
  running: boolean
}

export function inferEdgeState(
  sourceStatus?: string | null,
  targetStatus?: string | null
): DagEdgePaint

export function inferEdgeStates(
  edges: ReadonlyArray<Pick<DagLayoutEdge, 'key' | 'sourceStatus' | 'targetStatus'>>
): Map<string, DagEdgePaint>

export function edgeKindOf(kind: string | undefined): DagEdgeKind
```

Classification table (`inferEdgeState`, evaluated in this order — the canvas contract from blueprint
Step 4.1, and the single rule set the canvas paints from):

| Order | Condition | `state` |
|-------|-----------|---------|
| 1 | `source === SUCCEEDED && target === SUCCEEDED` | `done` |
| 2 | `source === FAILED`, or `target === FAILED` / `FALLBACK_TRIGGERED` | `failed` |
| 3 | `target === WAITING_HUMAN` / `ARMED` | `waiting` |
| 4 | anything else, including empty/unknown/`PENDING`/`QUEUED_SLOT` | `pending` |

`running` is orthogonal to `state`: it is true only when `target === RUNNING` **and**
`source === SUCCEEDED || source === RUNNING`, so a live consumer whose producer never started is
not painted as flowing. `FAILED` on the source is never `done`, and `CANCELLED` is not treated as
success.

The map returned by `inferEdgeStates` is keyed by `DagLayoutEdge.key`, has one entry per edge (so
`size === edges.length`), and never mutates its inputs.
