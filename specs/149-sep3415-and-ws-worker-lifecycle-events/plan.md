# Implementation Plan — Slice 149

Blueprint: `docs/stage9/149-sep3415-and-ws-worker-lifecycle-events.md`
Design: `docs/stage9/worker-taints-tolerations-and-lifecycle-events-design.md` §2.5

## 1. Blueprint deviation (recorded, not silently ignored)

Both the blueprint and the design speak of the catalogue going from *7* to *11* entries
("*10 + 1*"). The shipped catalogue already carries an eighth entry — `sofa.cluster.capacity_alert`
was added by slice `119` — so the pre-existing baseline is **8** descriptors and this slice brings
it to **12**: eleven fine-grained names plus the `sofa.control.event` aggregate. The four new
descriptors are inserted after `sofa.cluster.capacity_alert` and before the aggregate so that
`sofa.control.event` stays the last advertised entry, which is the ordering every client cursor
bootstrap relies on.

## 2. Production changes

### 2.1 `internal/mcpserver/event_ingestor.go`

1. Four constants: `EventWorkerTaskStarted`, `EventWorkerDrained`, `EventWorkerTaintsCleared`,
   `EventWorkerLivenessChanged` — the exact strings frozen in design §2.5.
2. `ProcessObservation.Taints []string`, filled by `capacityFromRegistry` from
   `registry.ProcessRecord.Taints`.
3. `ObserveCapacity`: a tainted worker contributes **zero** free slots, so an idle maintenance
   worker can no longer mask a blocked `PendingQueue`. Non-healthy workers keep emitting
   `worker_offline` exactly as before.
4. `ObserveWorkerEvent(ctx, registry.WorkerLifecycleEvent) error`:
   - rejects an empty `process_id` and any unknown `kind` with a nil error (the journal is a
     best-effort sidecar; a bad frame must never fail the PubSub handler);
   - uses `ev.EventID` when present and otherwise rebuilds the frozen deterministic id
     `evt_wtask_<pid>_<seq>` / `evt_wdrain_…` / `evt_wtclear_…` / `evt_wlive_…`, so a redelivery
     is deduplicated by the journal's `EventID` primary key;
   - projects the flat payload frozen in the design table, always serializing `taints` as `[]`;
   - sets `RunID`/`NodeAddr` on the journal entry only for `task_started`, which is the only kind
     carrying a run scope — this is what keeps `?run_id=` WebSocket scoping and the existing
     `run_id` filter meaningful for cluster-level events.
5. `matchesEventFilter`: a generic `process_id` matcher, a `boolArg` helper, and per-kind cases
   (`task_kinds`/`task_kind`, `reasons`/`reason`, `target_statuses`/`status`). `tainted_only` only
   constrains when it is literally `true`; `false`/absent means "no constraint", which keeps
   `taints_cleared` (`tainted: false`) reachable for `wait-idle`.

### 2.2 `internal/mcpserver/events_rpc.go`

Four `eventDescriptor`s with the frozen `inputSchema` properties, plus `process_id` and
`tainted_only` on the aggregate descriptor.

### 2.3 `internal/server/ws_hub.go`

1. `pubSubSubscriptions()` (extracted from `registerPubSubHandlers` so the table is unit-testable)
   adds `{registry.DefaultWorkerEventsTopic, "/pubsub/sofa-worker-events"}`.
2. `Server.observeForEvents` adds `case registry.DefaultWorkerEventsTopic:` decoding the flat
   payload and calling `s.mcpEvents.ObserveWorkerEvent`.
3. `WSHub.HandlePubSubEvent` gains an explicit worker-topic branch so the envelope contract is
   local to the hub instead of an accident of the generic field decoder. `isDroppableStreamingFrame`
   is untouched: worker frames stay non-droppable under backpressure.

### 2.4 `internal/cli/server_cmd.go`

`daprWorkerEventPublisher` implements `registry.WorkerEventPublisher` over the same
`cpClientProvider` the run actor publishes through, and is injected into
`genregistry.Options.EventPublisher` — one wiring for `--dev` and distributed `daprd`.

## 3. Test matrix (Red first)

| Tier | File | Assertion |
| :--- | :--- | :--- |
| Unit | `internal/mcpserver/sep3415_events_test.go` | catalogue is 12 entries, new names/schemas, aggregate gains `process_id`/`tainted_only` |
| Unit | `internal/mcpserver/sep3415_events_test.go` | poll `sofa.worker.drained` + `tainted_only` matches only the tainted worker; per-kind filters |
| Wire | `internal/mcpserver/sep3415_events_test.go` | `events/stream` on `sofa.control.event` with `process_id` + `event_names` yields the 3 causal frames with advancing cursors; re-feeding identical `(ProcessID, Seq)` leaves poll/mirror unchanged |
| Unit | `internal/mcpserver/event_ingestor_internal_test.go` | a 16-slot idle `HEALTHY` tainted worker with a depth-2 queue still raises `queue_blocked` |
| Integration | `internal/mcpserver/webhook_test.go` | `sofa.worker.drained` subscription receives a signed Standard-Webhooks callback |
| Unit | `internal/server/ws_hub_test.go` | `sofa.worker.events` frame reaches the global topic subscriber, never the `sofa-events` or `?run_id=` subscriber |
| Unit | `internal/server/ws_hub_test.go` | the `/pubsub/sofa-worker-events` subscription both fans out and journals; worker frames are never `isDroppableStreamingFrame` |
| Unit | `internal/server/mcp_event_observation_test.go` | `observeForEvents` appends to the journal; unknown kinds are ignored |

## 4. Verification

```
gofmt -s -w internal/mcpserver internal/server internal/cli
go vet ./...
go test ./internal/mcpserver/... ./internal/server/... ./internal/cli/... -count=1
go run ./scripts/check-go-quality.go
```
