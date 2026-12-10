# Feature Specification: CLI `sofa runs ask` Streaming Sidecar Command (`173-cli-sofa-runs-ask-streaming-command`)

**Feature Branch**: `173-cli-sofa-runs-ask-streaming-command`

**Created**: 2026-12-10

**Status**: Approved

**Input**: `docs/stage11/README.md`, `docs/stage11/sidecar-ask-native-fork-design.md` (D8), `docs/stage11/173-cli-sofa-runs-ask-streaming-command.md`, `internal/cli/{ops_cmd,client,events_cmd}.go`, `docs/stage11/171-worker-daemon-sidecar-manager-and-rpc.md`, `docs/stage11/172-control-plane-rest-and-websocket-sidecar-api.md`.

## Scope

Slice 173 adds the operator-facing CLI entry point for Stage 11 Sidecar Ask. It only touches
`internal/cli/**` and this spec directory. It does **not** implement the control-plane REST routes
(slice 172), the Worker sidecar manager (slice 171), the MCP tools (slice 174), or any UI.

Because slices 170-172 are delivered by parallel workers and are not merged into this worktree, the
CLI mirrors the frozen wire contract (`SidecarEventsTopic`, `SidecarEvent`, `SidecarAskRequest`,
`SidecarAskResponse`) as unexported wire types. JSON field names, the topic string
`sofa.node.sidecar`, and the REST paths are byte-for-byte the frozen contract, so the command works
unchanged once the control plane lands.

### User Story 1 - Subscribe-Before-Send Streaming Ask (Priority: P1)

`sofa runs ask <run_id> <node_id> "<question>" [--role work|qc] [--reset] [--reasoning] [--json] [--timeout 5m]`
opens `/api/v1/ws?run_id=<escaped>&topics=sofa.node.sidecar` **before** it POSTs
`/api/v1/runs/{run_id}/nodes/{node_id}/sidecar-ask`.

- The background reader unwraps the outer `server.WSEvent` envelope and then the inner
  `SidecarEvent`, and buffers events before the POST is issued, so a `sidecar.delta` that the server
  emits before the `202 Accepted` is never lost.
- Only events whose `turn_id` matches the `202` response are rendered.
- `sidecar.delta` streams to stdout; `sidecar.tool_start` / `sidecar.tool_complete` progress goes to
  stderr; `sidecar.reasoning_delta` is silent unless `--reasoning` is set.
- On `sidecar.turn_completed` the CLI prints any missing answer suffix when deltas were dropped by
  WebSocket backpressure, then exits `0`.
- If the WebSocket closes early, the CLI performs a single `GET .../sidecar-ask` reconciliation for
  the target `turn_id`.

**Independent Test**: A mock `httptest` server pushes the first delta before the POST handler
returns `202`; the CLI still prints the full answer.

### User Story 2 - Status and Close Modes (Priority: P1)

`sofa runs ask <run_id> <node_id> --status [--json]` calls `GET .../sidecar-ask` and prints the
capability/history view. `sofa runs ask <run_id> <node_id> --close` calls `DELETE .../sidecar-ask`
and prints `closed=true|false`.

**Independent Test**: Both modes hit the exact REST paths and exit `0`.

### User Story 3 - Strict Flag Mutual Exclusion (Priority: P1)

Exactly one of the positional question, `--status`, or `--close` must be supplied. `--status` and
`--close` are rejected together with `--reset` or `--role`. Invalid `--role` values are rejected.
Every violation is a `*usageError` (exit `2`).

**Independent Test**: Table-driven CLI runs assert exit `2` and that no HTTP request was issued.

### User Story 4 - Frozen Exit-Code Mapping (Priority: P1)

- `0`: `sidecar.turn_completed`, `--status`, `--close`.
- `2`: argument misuse, `400`, `404` (`RUN_NOT_FOUND`/`NODE_NOT_FOUND`/`SESSION_NOT_FOUND`), `409`
  (`SIDECAR_BUSY`/`NODE_NOT_RUNNING`), `422` (`UNSUPPORTED_CAPABILITY`); the coded API code is
  included in the message.
- `124`: `--timeout` elapsed.
- `1`: `sidecar.turn_failed`, `sidecar.session_closed`, `503`, or any other transport error.

**Independent Test**: `cli.ExitCode(err)` is exercised through `cli.Run` for every code.

## Requirements

- **FR-001**: Mount `ask` under `newRunsCommand` via `newRunsAskCommand(opts)`.
- **FR-002**: Use the real WebSocket route `/api/v1/ws?run_id=<QueryEscape>&topics=sofa.node.sidecar`.
- **FR-003**: Buffer and unwrap two envelopes before POST to eliminate the first-packet race.
- **FR-004**: Filter streamed events by the `202` `turn_id`.
- **FR-005**: `--json` emits matching events as NDJSON on stdout.
- **FR-006**: Reasoning defaults to silent; `--reasoning` mirrors it to stderr.
- **FR-007**: `turn_completed` backfills the answer suffix from `Text`.
- **FR-008**: Early WebSocket close reconciles once through `GET .../sidecar-ask`.
- **FR-009**: `APIError` gains `Code string`, parsed from the server `{"code": ...}` envelope.
- **FR-010**: Coded `400/404/409/422` map to `*usageError` (exit `2`); `503` and transport errors
  exit `1`; `--timeout` maps to `*timeoutError` (exit `124`).
- **FR-011**: `--status` and `--close` are mutually exclusive with a question, `--reset`, and `--role`.

## Forbidden Areas

`internal/server/**`, `internal/worker/**`, `internal/actor/**`, `internal/mcpserver/**`,
`plugins/**`, `web/**`, `contracts/actors/**`, `internal/actor/gen/**`, `verification/tla/**`,
`wontonsched`, `NodeContainerSpec`, and suspended Stage 7 Track A IM types (`082`-`093`).

## Success Criteria

- `go test ./internal/cli/... -count=1` passes, including the new behavioural suite.
- `go run ./scripts/check-go-quality.go` passes (gofmt, `go vet ./...`, `go test ./... -p 1`).
