# Research: Slice 121

## R1 — Existing `no-cache` passthrough

`internal/server/handlers.go` already implements `runStateFreshnessRequested` (accepts
`Cache-Control: no-cache` on any field line, or `?fresh=true`) and `handleGetRun` calls
`s.invalidateRunCache(runID)` **before** the backend read. `?reveal_sensitive=true` is honoured on
the same endpoint. Consequence: the CLI only has to set the header; no server change is needed.

## R2 — Snapshot DTO

`server.RunDetailResponse` is the REST shape (`run_id`, `namespace`, `status`, `outputs`,
`error_message`, …). `status` uses `run.RunStatus`; terminal values are `RunStatusSucceeded`,
`RunStatusFailed`, `RunStatusDeleted`. `Outputs` is `map[string]server.RunOutputView`.

## R3 — SEP-3415 wire shape is available before the SDK

`internal/mcpserver/events_rpc.go` intercepts every `POST /mcp` whose JSON-RPC `method` starts with
`events/` inside `Handler.ServeHTTP`, before the Streamable HTTP SDK. Therefore:

- `events/poll` answers a plain JSON body (`{"jsonrpc","id","result"}`);
- `events/stream` answers `text/event-stream` with `event: message` + `data: <json>` frames;
- the first stream frame is `notifications/events/active` (`cursor`, `truncated`, `heartbeatMs`),
  then `notifications/events/event` (with a per-event `cursor`) and `notifications/events/heartbeat`
  (`cursor`).

No MCP `initialize` session is required for event methods (session id is optional), so the CLI can
speak raw JSON-RPC. Token gating still applies: the CLI passes the standard bearer token.

## R4 — Tail anchor

`EventIngestor.Poll` with an empty/`nil` cursor calls the journal with `cursor: ""`; `queryEntries`
returns `{Entries: [], Cursor: v1:<epoch>:<tail>}`. So the startup poll is exactly the
Subscribe-Before-Snapshot anchor: no replay, only the current tail.

## R5 — Event names

Seven names exist: six fine-grained events plus `sofa.control.event`. The aggregate event's
`arguments.event_names` filters fine-grained names and shares one journal cursor. Known names are
hard-coded in the CLI validator to fail before any network call.

## R6 — Disconnect recovery

The stream server writes a final `StreamEventsResult` frame then closes. A client that treats the
last per-event `cursor` as authoritative can reconnect with that cursor and receive exactly the
missed events because the journal is idempotent per `EventID` and cursor-addressed. If the stream
endpoint is unavailable, `events/poll` with the same cursor is equivalent.

## R7 — Exit code plumbing

`cli.Run` writes a non-nil `err` to `stderr` once and then calls `ExitCode`. It already checks a
cancelled root context first (`ExitInterrupt = 130`). `ExitCode` is the only place to add a
`timeoutError` → `124` mapping; command code must not print the error itself.

## R8 — `stdin` run id

Cobra exposes `command.InOrStdin()`. `runRunsWait` reads one line with a scanner when the argument
is absent or `-`, then accepts either a bare id or a JSON object with `run_id`. Malformed/empty input
is a `usageError` (exit `2`).

## R9 — Output volume

Outputs are a name-keyed map. `--output outputs` marshals only that map. A deleted run has no
outputs, so the command prints `{}` to keep `jq` pipelines valid.

## R10 — Test harness

`internal/cli/command_test.go` already uses `httptest.Server` + `Options.LookupEnv`. The new test
file follows the same pattern with a fake that serves `/mcp` (`events/poll`, SSE `events/stream`) and
`/api/v1/runs/{id}`, and asserts the exact `Cache-Control` header and exit codes.
