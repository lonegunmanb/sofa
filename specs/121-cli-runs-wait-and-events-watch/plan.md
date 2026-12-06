# Plan: Slice 121 — CLI `sofa runs wait` and `sofa events watch`

**Blueprint**: `docs/stage8/121-cli-runs-wait-and-events-watch.md`

## Constitution check

| Gate | Verdict |
| :--- | :--- |
| Pre-task investigation | Done: read `docs/stage8/README.md`, design §5, slice blueprint, `internal/cli/{command,ops_cmd,client}.go`, `internal/mcpserver/events_rpc.go`, `event_ingestor.go`, `internal/server/handlers.go` (`no-cache` passthrough, `RunDetailResponse`). |
| No spec, no code | `spec.md` authored first; tests precede production code. |
| Anti-monolith | One new CLI file plus two wiring edits; no server, actor or frontend change. |
| TDD | Three RED tests land before `events_cmd.go`. |
| `golden` reuse | No HCL/DAG capability touched. |
| Protocol boundary | The CLI speaks standard JSON-RPC `POST /mcp`; no `internal/mcpserver` import. |
| 082–093 | Zero imports, zero references. |

## File plan

| File | Action | Responsibility |
| :--- | :--- | :--- |
| `internal/cli/command.go` | modify | `ExitTimeout = 124`, `timeoutError`, `ExitCode` mapping, mount `newEventsCommand`. |
| `internal/cli/ops_cmd.go` | modify | Mount `sofa runs wait` flags and delegate to `runRunsWait`. |
| `internal/cli/events_cmd.go` | create | Shared SEP-3415 `poll`/`stream` client, SSE reconnect fallback, `runRunsWait`, `sofa events watch`. |
| `internal/cli/events_cmd_test.go` | create | Three named tests over an `httptest` fake `/mcp` + `/api/v1/runs/{id}` server. |

## Data flow

```
sofa runs wait
  │ 1. events/poll(name=sofa.run.state_changed, cursor=null) ──> tail cursor
  │ 2. GET /api/v1/runs/{id} (Cache-Control: no-cache) ──> terminal? emit, exit
  │ 3. events/stream(cursor=tail) ──┐ heartbeat / truncated ──> no-cache snapshot
  │                                 └ disconnect ──> reconnect cursor, else events/poll
  │ 4. terminal / 404 ──> final no-cache snapshot ──> one compact JSON line

sofa events watch
  │ event name(s) validated locally
  │ single fine-grained name ──> subscribe that name
  │ default / multiple / target-state ──> sofa.control.event + event_names
  └ events/stream (one cursor) ──> NDJSON per event; --once/--count exit 0
```

## Decisions

- **D1 — Raw JSON-RPC over `POST /mcp`.** The `events/*` methods are intercepted before the SDK
  transport, so a plain JSON-RPC body with `Accept: text/event-stream` is enough. The CLI does not
  need an `initialize` session for event methods and never imports `internal/mcpserver`.
- **D2 — Separate transport for streams.** `apiClient.httpClient` has a 30 s timeout that would cut
  a long stream. Streaming uses a zero-timeout `http.Client`; cancellation comes from the command
  context (and `--timeout`).
- **D3 — `no-cache` on every snapshot.** Both the startup and final reads set `Cache-Control:
  no-cache`; the server invalidates the cached run projection before reading, eliminating the
  2-second stale window.
- **D4 — Event settles, snapshot completes.** A terminal `sofa.run.state_changed` event ends the
  wait, then one final `no-cache` snapshot supplies the printed `Outputs` (so a cache-stale broker
  view can never hang a settled run); a non-terminal final snapshot keeps the event's status. A
  heartbeat-driven snapshot that is terminal, or a mid-wait `404`, settles the wait on its own.
- **D5 — stdout purity.** Retries, heartbeats and fallbacks write nothing to `stdout`. FAILED and
  DELETED print JSON once, then return an error that `cli.Run` writes once to `stderr`.
- **D6 — Single cursor for aggregations.** Multiple names or a target-state filter subscribe to
  `sofa.control.event` with `event_names`, never to parallel streams.
- **D7 — Refusals are not disconnects.** `events/stream` answers a refused admission or a malformed
  cursor with HTTP 200 plus a JSON-RPC error, so the client checks `Content-Type`, decodes the error,
  fails fast on `-32602`/`-32020`, and switches to `events/poll` for every recoverable refusal.
- **D8 — One cursor, exact checkpoints.** The poll fallback pages with `maxEvents=1` so the page
  cursor belongs to the single emitted event, and `consume` always adopts the last delivered cursor
  before choosing a transport, so no event is replayed or skipped across a disconnect.

## Complexity tracking

None. No new dependency, no server or actor change, no schema migration.
