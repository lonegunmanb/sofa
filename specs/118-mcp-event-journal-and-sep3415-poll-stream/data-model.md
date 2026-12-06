# Data model: Slice 118

## Journal actor

```go
type Entry struct {
    Seq       uint64          `json:"seq"`
    EventID   string          `json:"event_id"`
    Name      string          `json:"name"`
    Namespace string          `json:"namespace,omitempty"`
    RunID     string          `json:"run_id,omitempty"`
    NodeAddr  string          `json:"node_addr,omitempty"`
    Timestamp time.Time       `json:"timestamp"`
    Data      json.RawMessage `json:"data"`
}

type persistedJournalState struct {
    JournalEpoch string            `json:"journal_epoch"`
    NextSeq      uint64            `json:"next_seq"`
    Entries      []Entry           `json:"entries"`
    RecentDedup  map[string]uint64 `json:"recent_dedup"`
}
```

- `JournalEpoch`: opaque creation id, stable for the lifetime of the persisted state.
- `NextSeq`: first free sequence, starts at `1`.
- `Entries`: append-ordered, bounded by `MaxJournalEntries = 2048` and `MaxJournalAge = 72h`.
- `RecentDedup`: `EventID → Seq`, pruned in lockstep with evicted entries.

Retention is a **read** bound as well as a write bound: `queryEntries` always applies
`now - MaxJournalAge` (a caller `max_age_ms` may only narrow that window) and `evict` filters expired
records wherever they sit, never assuming producer timestamps are ordered. A record appended after a
fresh one but stamped before the cutoff is dropped along with its dedup record.

A read whose cursor this journal cannot honour — a foreign epoch, a `seq` past the tail, or a gap left
by expired records — answers with the **real tail** cursor and `truncated: true`, never with the
foreign sequence. Echoing the caller's sequence would park it above the tail and hide every future
event.

Append/query DTOs:

| DTO | Fields |
| :--- | :--- |
| `AppendEntry` | `event_id`, `name`, `namespace?`, `run_id?`, `node_addr?`, `timestamp`, `data` |
| `AppendReq` | `entries[]` |
| `AppendResp` | `entries[]`, `cursor`, `journal_epoch` (see append-tail rule below) |
| `QueryReq` | `cursor`, `max_events?`, `max_age_ms?` |
| `QueryResp` | `entries[]`, `cursor`, `truncated`, `has_more`, `journal_epoch` |

Cursor grammar: `v1:<journal_epoch>:<seq>` where `seq` is a `uint64`; `seq = 0` is the pre-first
position.

Atomic-batch rule: `Append` validates the entire batch (`event_id` and `name` required for every
candidate) before mutating anything, in the actor *and* the in-process journal. A rejected batch
therefore leaves `Entries`, `RecentDedup` and `NextSeq` byte-identical and never burns a sequence.

Append-tail rule: `AppendResp.cursor` is always the **current log tail** (`epoch`, `NextSeq-1`), never
the sequence of the last element of `entries[]`. A batch whose entries all dedup to older sequences
would otherwise move a client's cursor backwards, and an empty batch (`entries == nil` or `entries
== []`) has no element to index at all. A zero-entry append is therefore a valid no-op that reports
the existing tail, mutates no entries, and persists nothing unless it had to normalize a
never-written state (epoch/`NextSeq` initialization); the in-process mirror behaves identically.

## Event occurrence

Wire shape inside `events/poll`:

```json
{"eventId": "evt_run_run_1_3", "name": "sofa.run.state_changed", "timestamp": "2026-07-28T10:00:00Z", "data": {"run_id": "run_1"}}
```

`cursor` MUST NOT be serialized here. Inside `notifications/events/event` the same occurrence carries
`cursor: "v1:<epoch>:<seq>"`.

## Observation snapshots (`EventIngestor`)

```go
type RunObservation struct {
    RunID     string
    Namespace string
    Status    string
    PlanSHA   string
    Nodes     []NodeObservation
    Decisions []DecisionObservation
}
type NodeObservation struct { NodeAddr string; Status string; Epoch uint64; ReworkCount int; QCOpenBlockers int }
type DecisionObservation struct { CardID, NodeAddr, Kind, Category string; Tags []string; HasWidget bool; Status string }
```

Diff rules:

| Condition | Event |
| :--- | :--- |
| `prev.Status != cur.Status` (first observation never emits) | `sofa.run.state_changed` |
| card `PENDING` absent from previous snapshot | `sofa.decision.requested` |
| card `PENDING` → `ANSWERED` / `INVALIDATED` | `sofa.decision.resolved` |
| node enters `FAILED` / `FALLBACK_TRIGGERED`, or `Epoch > prev.Epoch` | `sofa.node.attention_needed` |
| `kind == "board_message"` | `sofa.node.board_replied` |
| capacity snapshot change, cooldown elapsed | `sofa.cluster.capacity_alert` |

## Event catalogue

| Name | Arguments | Data |
| :--- | :--- | :--- |
| `sofa.run.state_changed` | `namespace?`, `run_id?`, `target_states?[]` | `run_id, namespace, prev_status, status, plan_sha256, failed_node_addrs[]` |
| `sofa.decision.requested` | `namespace?`, `run_id?`, `categories?[]`, `decision_kinds?[]` | `card_id, run_id, node_addr, namespace, decision_kind, category, tags[], has_widget, deeplink` |
| `sofa.decision.resolved` | `namespace?`, `run_id?` | `card_id, run_id, node_addr, namespace, resolution, resolved_by` (empty when the Run snapshot carries no principal, which is the current shape) |
| `sofa.node.attention_needed` | `namespace?`, `run_id?`, `reasons?[]` | `run_id, namespace, node_addr, epoch, reason, rework_count, qc_open_blockers` |
| `sofa.node.board_replied` | `namespace?`, `run_id?`, `node_addr?` | `run_id, namespace, node_addr, epoch, timeline_seq, entry_id, wait_for_confirmation` |
| `sofa.cluster.capacity_alert` | `alert_kinds?[]` | `process_id, hostname, alert_kind, unhealthy_gpu_ids[], pending_queue_depth` |
| `sofa.control.event` | `event_names?[]`, `namespace?`, `run_id?`, `target_states?[]` | `event_name` + underlying fields |

## Capacity sampling

`capacitySnapshot` holds `{ProcessID, Hostname, Healthy bool, UnhealthyGPUIDs []string, PendingDepth int}`.
Comparison emits `worker_offline` when a known process disappears or reports `offline`, and
`queue_blocked` when `PendingDepth >= MaxConcurrency*2` with no healthy process. Cooldown key is
`process_id + "/" + alert_kind`, window `5m`.

## Read mirror

`EventIngestor` keeps an in-process mirror of the journal so a poll or a stream tick does not cost an
Actor round trip. The mirror is an **immutable snapshot** published through an `atomic.Pointer`, so a
reader never takes the mutex a producer holds across `Journal.Append`:

```go
type mirrorSnapshot struct {
    epoch       string
    entries     []Entry // contiguous, ascending, epoch-current
    tail        uint64
    firstSeq    uint64
    validatedAt time.Time
}
```

- A snapshot is served only when the cursor's epoch matches, the cursor sits at or behind the tail,
  and `cursor+1 >= firstSeq`; otherwise the poll falls through to `Journal.Query`.
- A producer that observes a hole (`fresh[0].Seq != tail+1`) or an epoch change rebuilds the snapshot
  from `v1:<epoch>:0` instead of appending to a discontinuous view.
- `validatedAt` bounds trust: after `mirrorTrustWindow` (`30s`) a snapshot is renewed with one
  entry-free `Query` (no events delivered), and rebuilt when the epoch rotated. A warm replica can
  therefore never serve pre-rotation entries.

## Capacity snapshot

```go
type CapacitySnapshot struct {
    Processes        []ProcessObservation
    PendingQueueDepth int
}
```

The registry's `PendingQueue` is a **global** depth. It is projected once per snapshot, never copied
into every `ProcessObservation`, so `queue_blocked` reports the real backlog and still fires when a
nonempty queue has zero healthy workers (available capacity `0`).
