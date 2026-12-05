# Contract: `sofa.run.events` run-event frames

Topic: `opts.EventsTopic` (default `sofa.run.events`), pubsub component `opts.PubSubName`
(default `sofa-pubsub`). Publisher: `RunActor`. Consumer: `internal/server` `WSHub.HandlePubSubEvent`
(unchanged) → browser `connectWS(runId)`.

`WSHub` already maps `kind -> WSEvent.type`, `node_addr -> WSEvent.nodeAddr`,
`epoch -> WSEvent.epoch`; no hub change is part of this slice.

## 1. Existing frame (unchanged): run-level

```json
{
  "run_id": "run-...",
  "namespace": "default",
  "status": "RUNNING",
  "error_message": "",
  "updated_at": "2026-12-05T00:00:00Z"
}
```

No `kind` field. Consumers must keep treating a missing `kind` as a run-status frame.

## 2. New frame: `kind = "node_status"`

Emitted on every node state transition wired in `Reconcile` (dispatch loop), `OnNodeEvent`,
`OnMergeCandidateResult` and `OnAfterStepResult`.

```json
{
  "kind": "node_status",
  "run_id": "run-ca64fb18-ce02-4503-b33d-e67ec28adca7",
  "node_addr": "dynamic_worker.implement_slices[01]",
  "node_id": "dynamic_worker.implement_slices[01]",
  "block_kind": "worker",
  "status": "RUNNING",
  "prior_status": "PENDING",
  "epoch": 1,
  "error": "optional failure message",
  "ts": "2026-12-05T00:00:00.123456789Z"
}
```

Field rules:

| Field | Type | Presence | Rule |
|-------|------|----------|------|
| `kind` | string | always | literal `node_status` |
| `run_id` | string | always | actor id / persisted `RunID` |
| `node_addr` | string | always | **plan address form**: `name` or `name[index]` (falls back to the canonical address only when the plan address is empty) |
| `node_id` | string | when present | canonical actor address of the node |
| `block_kind` | string | always | HCL block kind (`worker`, `dynamic_worker`, `serialized_worker`, `merge`, `module`, `action`, …) |
| `status` | string | always | `node.NodeStatus` after the transition |
| `prior_status` | string | always | `node.NodeStatus` before the transition (may equal `status`, see dedupe) |
| `epoch` | number | **always, including `0`** | plain integer, never `omitempty` — `e0` is a legitimate state |
| `error` | string | only when non-empty | failure text |
| `ts` | string | always | `RFC3339Nano`, UTC, from the actor clock |

**Dedupe**: no frame is published when `prior_status == status` and the error text is unchanged, so
a repeated ack of the same terminal status yields exactly one frame.

## 3. New frame: `kind = "topology_changed"`

Emitted when a planning pass materializes `dynamic_worker` or `serialized_worker` instances, when a
merge candidate is enqueued for the merge host, when a merge candidate result advances the merge
lane, and when a node event touches a dynamic topology.

This is a **refresh trigger**, not a graph diff: `added` may be empty (the merge and node-event
reasons never describe instances), and consumers MUST treat `reason` as an opaque label. The frame
means "the run's node list changed; schedule a debounced `getRun`", so a client that does not
recognise a reason must refresh rather than drop the frame.

```json
{
  "kind": "topology_changed",
  "run_id": "run-ca64fb18-ce02-4503-b33d-e67ec28adca7",
  "reason": "dynamic_worker_expanded",
  "added": [
    {
      "node_addr": "dynamic_worker.implement_slices[01]",
      "node_id": "dynamic_worker.implement_slices[01]",
      "kind": "worker",
      "parent": "dynamic_worker.implement_slices"
    }
  ],
  "epoch": 1,
  "ts": "2026-12-05T00:00:00.123456789Z"
}
```

Field rules:

| Field | Type | Presence | Rule |
|-------|------|----------|------|
| `kind` | string | always | literal `topology_changed` |
| `run_id` | string | always | persisted `RunID` |
| `reason` | string | always | `dynamic_worker_expanded` \| `serialized_worker_expanded` \| `merge_candidate_enqueued` \| `merge_candidate_result` \| `node_event` |
| `added` | array | always (may be empty) | `{node_addr, node_id?, kind, parent?}` for every instance the pass added |
| `epoch` | number | always, including `0` | epoch of the topology owner |
| `ts` | string | always | `RFC3339Nano`, UTC |

Declared reasons (the complete set the actor can emit):

| `reason` | Raised by | Meaning |
|----------|-----------|---------|
| `dynamic_worker_expanded` | `Reconcile` planning pass | a `dynamic_worker` slice materialized its instances; `added` lists them |
| `serialized_worker_expanded` | `Reconcile` planning pass | a `serialized_worker` slice materialized its instances; `added` lists them |
| `merge_candidate_enqueued` | `Reconcile` enqueues loop | a merge ticket settled and the merge host moved; `added` is empty |
| `merge_candidate_result` | `OnMergeCandidateResult` | the merge candidate result advanced the merge lane; `added` is empty |
| `node_event` | `OnNodeEvent` | a node event reset, advanced or expanded dynamic topology; `added` is empty |

One `topology_changed` frame is published per expansion: `DynamicExpanded` latches, so a reconcile
pass that re-enters the planning loop cannot re-emit the same `added` list.

## 4. WebSocket behaviour

- The run detail view calls `connectWS(runId, { onEvent, onStatusChange })` **without** a `topics`
  query parameter, so the socket carries both `sofa-events` (node logs) and `sofa.run.events`.
- `RunDetailView` reacts to `node_status` by patching the matching `nodes[]` entry in place
  (matched on `canonical_address` or `address`) with `status` and `epoch`.
- `topology_changed` (or any frame for an unknown node) schedules a debounced `getRun` refresh
  (150 ms tail), never a synchronous refetch per frame.
- A frame whose `epoch` is `0` is still a valid frame; it only means "no epoch advance yet".
