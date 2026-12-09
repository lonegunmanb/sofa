# Feature Specification: SEP-3415 Worker Lifecycle Event Catalogue and WebSocket `sofa.worker.events` Bridge

Feature branch: `149-sep3415-and-ws-worker-lifecycle-events`
Blueprint: `docs/stage9/149-sep3415-and-ws-worker-lifecycle-events.md`
Upstream design: `docs/stage9/worker-taints-tolerations-and-lifecycle-events-design.md` §2.5

## Summary

Slice 145 makes `ProcessRegistryActor("global")` publish four `WorkerLifecycleEvent` payloads to the
Dapr PubSub topic `sofa.worker.events` after a turn commits. This slice delivers those messages to
both control-plane event channels without touching `MCPEventJournalActor`:

1. the SEP-3415 event catalogue (`events/list`, `events/poll`, `events/stream`, webhooks) grows four
   first-class events (8 → 12 descriptors, the aggregate staying last) and one aggregate filter
   extension; and
2. the `/api/v1/ws` hub fans the topic out to dashboard subscribers.

`internal/third_party/wontonsched`, `internal/actor/mcpjournal`, the `ConfigActor`, the
`MCPEventJournalActor` and the suspended Stage 7 Track A (`082`–`093`) IM types are untouched.

## User Stories

### US1 — Worker lifecycle events in the SEP-3415 catalogue (P1)

As an automation client I can subscribe to `sofa.worker.drained` (and the other three lifecycle
events) through the same SEP-3415 cursor protocol I already use for runs, so a `wait-idle` gate
needs no polling loop of its own.

- Four new names are advertised by `events/list` with `"delivery": ["poll", "push", "webhook"]`:
  - `sofa.worker.task_started` — filters `process_id`, `run_id`, `task_kinds`, `tainted_only`
  - `sofa.worker.drained` — filters `process_id`, `reasons`, `tainted_only`
  - `sofa.worker.taints_cleared` — filter `process_id`
  - `sofa.worker.liveness_changed` — filters `process_id`, `target_statuses`
- `sofa.control.event` also accepts `process_id` and `tainted_only`, so a single cursor can watch
  `drained` + `taints_cleared` + `liveness_changed` for one worker with server-side filtering.
- `tainted_only: true` matches strictly `data.tainted == true`; `false` or absent means "no filter".
  `taints_cleared` therefore carries `taints: []` / `tainted: false` and is naturally excluded.
- `EventIngestor.ObserveWorkerEvent` maps one `registry.WorkerLifecycleEvent` onto the matching
  journal entry:
  - deterministic ids `evt_wtask_<pid>_<seq>`, `evt_wdrain_<pid>_<seq>`, `evt_wtclear_<pid>_<seq>`,
    `evt_wlive_<pid>_<seq>`;
  - the flat payload fields frozen by the design (`process_id`, `hostname`, `active_slots`,
    `max_concurrency`, `taints`, `tainted` plus the kind-specific fields);
  - `taints` always serializes as `[]`, never `null`.
- Re-feeding the same `(ProcessID, Seq)` is idempotent: the journal returns the original sequence,
  the read mirror does not grow, and no duplicate occurrence is served.
- `ObserveCapacity` only counts free slots of **untainted** `HEALTHY` workers, so an idle
  maintenance-tainted machine cannot mask a blocked `PendingQueue`. `ProcessObservation.Taints`
  is filled by `capacityFromRegistry`.

### US2 — Live WebSocket fan-out (P1)

As the dashboard I receive worker lifecycle frames on the existing `/api/v1/ws` connection.

- The server subscribes to `registry.DefaultWorkerEventsTopic` on the internal Dapr callback service
  at route `/pubsub/sofa-worker-events`.
- A delivered frame becomes `WSEvent{Topic: "sofa.worker.events", Type: <kind>, RunID, NodeAddr,
  Timestamp, Payload: <raw>}`.
- Topic filtering is unchanged: `?topics=sofa.worker.events` receives it, `?topics=sofa-events`
  does not. A `?run_id=<id>` connection only receives `task_started` frames whose `run_id` matches;
  cluster-level `drained`/`taints_cleared`/`liveness_changed` frames carry no `run_id` and reach
  only unscoped connections.
- Worker lifecycle frames are low-frequency control-plane state and are **never** classified as
  droppable streaming frames.
- The same frame is forwarded to `EventIngestor.ObserveWorkerEvent` so the journal and the mirror
  stay the single source of truth for poll/stream/webhook subscribers.

### US3 — Production wiring parity (P1)

As an operator I see the events in both `sofa server --dev` and distributed `daprd` mode.

- `server_cmd.go` injects the Dapr `WorkerEventPublisher` into `genregistry.Options.EventPublisher`
  (the same client the run actor publishes through), so the generated registry actor can deliver
  after commit instead of dropping the events.
- The integration test host injects the same publisher shape.

## Non-goals

- No CLI (`150`) or Web UI (`151`) work.
- No `MCPEventJournalActor` change, no `wontonsched` change, no new `git`/sandbox behaviour.
- No new PubSub component: the existing `daprhost.PubSubComponentName` is reused.

## Acceptance Scenarios

1. `events/list` returns the four new descriptors, each with `poll`/`push`/`webhook` and the frozen
   `inputSchema` properties; `sofa.control.event` advertises `process_id` and `tainted_only`.
2. Feeding five events (`task_started` w1, `drained` w1 tainted, `drained` w2 untainted,
   `taints_cleared` w1, `liveness_changed` w1 DEAD) then polling `sofa.worker.drained` with
   `{"tainted_only": true}` returns **only** the `tainted_while_idle` event of `w1`.
3. Streaming `sofa.control.event` with `{"process_id": "w1", "event_names": [...]}` returns
   `drained`, `taints_cleared`, `liveness_changed` in causal order, each with an advancing cursor.
4. Re-feeding an identical `(ProcessID, Seq)` leaves the mirror size and cursor unchanged.
5. A `sofa.worker.drained` webhook subscription receives exactly one signed Standard-Webhooks
   callback whose body carries the deterministic `eventId`; the `webhook-id` header stays the
   delivery-attempt identity the existing dispatcher already owns.
6. With one 16-slot idle `HEALTHY` worker carrying `taints: ["maint"]` and `PendingQueueDepth == 2`,
   `ObserveCapacity` emits `queue_blocked` with `freeSlots == 0`.
7. `WSHub`/`Server.HandlePubSubEvent` on `sofa.worker.events` delivers a frame with
   `Type == "drained"` to a global `?topics=sofa.worker.events` subscriber and to none of a
   `?topics=sofa-events` subscriber or a `?run_id=run-1` subscriber.
8. `Server.observeForEvents("sofa.worker.events", raw)` appends the corresponding SEP-3415 entry.

## Determinism & Safety Invariants

- Event ids are deterministic per `(kind, process_id, seq)`; redelivery is deduplicated by the
  journal's `EventID` primary key.
- A malformed or unknown-kind frame is ignored (nil error) instead of failing the PubSub handler:
  the journal is an observability sidecar, never a control-plane dependency.
- No event payload may contain secrets, lease credentials or sandbox paths.

## Constitution Check

| Principle | Compliance |
| :--- | :--- |
| I Spec-First | This spec, `plan.md`, `tasks.md` precede code. |
| II TDD | Tests precede implementation in every phase below. |
| III Pure core | The ingestor remains a pure projection behind `JournalPort`; the hub is transport-only. |
| IV Runtime enforcement | Filters are evaluated server-side in Go, not by client prose. |
| V Parity | One `ObserveWorkerEvent` path serves poll, stream, webhook, WS and both server modes. |
| VI Surgical scope | Four files of production code (`event_ingestor.go`, `events_rpc.go`, `ws_hub.go`, `server_cmd.go`). |
