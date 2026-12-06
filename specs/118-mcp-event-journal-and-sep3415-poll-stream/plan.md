# Plan: Slice 118 — MCP event journal and SEP-3415 `poll` / `stream`

**Blueprint**: `docs/stage8/118-mcp-event-journal-and-sep3415-poll-stream.md`

## Constitution check

| Gate | Verdict |
| :--- | :--- |
| Pre-task investigation | Done: read `docs/stage8/README.md`, design §4.1–§4.3, slice blueprint, `internal/mcpserver`, `internal/server`, actor patterns, go-sdk v1.8.0 surface. |
| No spec, no code | `spec.md` authored first; RED tests precede production code. |
| Anti-monolith | One actor package, one ingestor, one RPC file, two wiring edits. |
| TDD | Every production task is preceded by a failing test task. |
| `golden` reuse | No HCL/DAG capability is touched or re-implemented. |
| Actor intrusion | `RunActor` / `NodeActor` / `ProcessRegistryActor` untouched. |
| 082–093 | Zero imports, zero references. |

## File plan

| File | Action | Responsibility |
| :--- | :--- | :--- |
| `internal/actor/mcpjournal/types.go` | create | Actor/state constants, `Entry`, `AppendReq/Resp`, `QueryReq/Resp`, cursor codec, journal bounds. |
| `internal/actor/mcpjournal/actor.go` | create | `MCPEventJournalActor`: mutex-guarded append/query over one persisted state key with `SetStateManager` binding. |
| `internal/actor/mcpjournal/client.go` | create | `DaprClient` implementing `JournalClient` through `InvokeActor`. |
| `internal/mcpserver/event_ingestor.go` | create | `JournalPort`, `EventIngestor`: mirror, state-diff derivation, board capture, capacity sampling, poll. |
| `internal/mcpserver/events_rpc.go` | create | Event descriptors, `events/list`, `events/poll`, SSE `events/stream`, `Mcp-Name` validation, cancellation. |
| `internal/mcpserver/server.go` | modify | Accept `Config.Events`, declare extension capabilities, intercept `events/*` before the SDK, track and drain streams in `Close`. |
| `internal/server/ws_hub.go` | modify | Feed `sofa.run.events` snapshots and `kind == "board_message"` frames to the ingestor. |
| `internal/server/server.go` | modify | Build the ingestor from `Config.MCPJournal` + backend + worker lister and expose `MCPEventIngestor()`. |
| `internal/cli/server_cmd.go` | modify | Register `MCPEventJournalActor` and pass the Dapr journal client into `server.Config`. |
| `internal/actor/mcpjournal/actor_test.go` | create | Journal RED/GREEN test. |
| `internal/mcpserver/sep3415_events_test.go` | create | Ingestor + wire-protocol tests. |

## Data flow

```
sofa.run.events ─┐
sofa-events ─────┴─> ws_hub.HandlePubSubEvent ──> EventIngestor.Observe*
WorkerLister ──────────(15s ticker)────────────> EventIngestor.sampleCapacity
                                                     │  derive + dedup EventID
                                                     ▼
                                        JournalPort.Append ──> MCPEventJournalActor("global")
                                                     │
                                        in-process mirror (2048)
                                                     │
events/list / poll / stream ─────────────────────────┘
```

Poll is mirror-first. The actor is consulted only when the mirror is cold or a cursor is ahead of the
mirror tail (cross-instance / restart).

## Decisions

- **D1 — HTTP-layer `events/*`.** go-sdk v1.8.0 exposes no public server→client notification API, so
  `events/stream` cannot be expressed as an SDK tool. The methods are still standard JSON-RPC over
  the same `/mcp` endpoint; the handler dispatches on `method` before the SDK sees the request and
  writes SSE frames itself.
- **D2 — Extension declaration.** `ServerOptions.Capabilities.Extensions` carries the standard
  object; `Experimental` mirrors it for older clients. Delivery modes live on descriptors, not on the
  handshake.
- **D3 — Diff at read time.** `EventIngestor` owns the previous observation per run. `RunActor` is
  never asked to emit events, so no actor code changes and no new RPC.
- **D4 — Journal is consumer-owned.** `mcpserver` defines `JournalPort`; `mcpjournal` supplies the
  Dapr client and an in-memory fallback. `mcpserver` never imports Dapr.
- **D5 — Capacity dedup.** Same `(process_id, alert_kind)` alerts are suppressed for 5 minutes;
  queue blockage is reported under `process_id = "global"` and host failure under the real id.
- **D6 — Shutdown.** `Handler.Close` cancels each stream context and waits (bounded) for the stream
  goroutine to write its final `StreamEventsResult`, so `StopPublic` never blocks on a client.

## Complexity tracking

None. No new dependency, no new process, no schema migration.
