# Implementation Plan: `173-cli-sofa-runs-ask-streaming-command`

**Branch**: `173-cli-sofa-runs-ask-streaming-command`

**Spec**: [spec.md](./spec.md)

**Blueprint**: `docs/stage11/173-cli-sofa-runs-ask-streaming-command.md`

## Technical Context

- **Language/Version**: Go 1.27 (module `github.com/lonegunmanb/sofa`)
- **Primary deps**: `github.com/spf13/cobra`, `github.com/coder/websocket`, `net/http/httptest`
- **Storage**: none (wire client only)
- **Testing**: Tier 1 `go test ./internal/cli/... -count=1` with `httptest` + a real WebSocket
  `websocket.Accept` handler
- **Constraints**: changes limited to `internal/cli/**` and `specs/173-*`; the control-plane,
  worker, actor, MCP, plugin, and UI trees are untouched

## Constitution Check

- No `golden` HCL capability is re-implemented or bypassed.
- No `os/exec`, Dapr, or container coupling enters `internal/cli`; the CLI stays a plain HTTP/WS wire
  client.
- The CLI duplicates the sidecar topic and event field names on purpose (see the existing SEP-3415
  constant comment in `events_cmd.go`): a CLI wire client must not import server-side packages just
  to share strings, and the sibling `171`/`172` types are not yet merged into this worktree.
- Red → Green → Refactor is followed: `runs_ask_test.go` is authored first and observed failing.

## Phase 0 - Research / Evidence

- `newRunsCommand` currently mounts `list`, `get`, and `wait`; `runsCmd.AddCommand` is the exact
  mounting point required by the blueprint.
- `apiClient.dialWS` already rewrites `http(s)` to `ws(s)`, applies the `SOFA_API_TOKEN` bearer
  header, and accepts a path with a query string, so no transport change is needed.
- `apply_cmd.go` establishes the read-loop pattern (`conn.Read` → `server.WSEvent`); reusing it keeps
  one WebSocket consumer per connection.
- `ExitCode(err)` maps `*usageError` → `2` and `*timeoutError` → `124`; no new exit-code machinery is
  needed.
- `APIError` has no `Code` field and `decodeHTTPError` ignores `{"code": ...}` today.
- No `usageErrorf` helper exists; this slice adds one next to the command.

## Phase 1 - Design

### Files

| File | Change |
| --- | --- |
| `internal/cli/runs_ask.go` | new command, wire DTO mirrors, subscribe-before-send reader, stream renderer, status/close modes, flag validation, error mapping |
| `internal/cli/ops_cmd.go` | mount `newRunsAskCommand(opts)` in `newRunsCommand` |
| `internal/cli/client.go` | `APIError.Code` + parse `json:"code"` in `decodeHTTPError` |
| `internal/cli/runs_ask_test.go` | Red/Green behavioural suite with `httptest` and a real `/api/v1/ws` mock |

### Command surface

```
sofa runs ask <run_id> <node_id> "<question>" [--role work|qc] [--reset] [--reasoning] [--json] [--timeout 5m]
sofa runs ask <run_id> <node_id> --status [--json]
sofa runs ask <run_id> <node_id> --close [--json]
```

### Streaming pipeline

1. `client.dialWS(waitCtx, wsPath)` — exact route with `run_id` and `topics=sofa.node.sidecar`.
2. Start one read goroutine: `conn.Read` → `server.WSEvent` → topic filter → `sidecarEvent` →
   buffered channel (256). Closing the channel signals an early disconnect.
3. `doJSON(POST, ...)` → `202` response carrying `turn_id`.
4. Consume the already-buffered channel; drop events with a different `turn_id`.
5. Render per `kind`; on `turn_completed` backfill `Text[len(printed):]`.
6. On channel close before completion, a single `GET` reconciles the target turn.

### Error mapping

| Source | Error type | Exit |
| --- | --- | --- |
| flag misuse | `*usageError` | 2 |
| `400/404/409/422` coded body | `*usageError` carrying `APIError.Code` | 2 |
| `--timeout` deadline | `*timeoutError` | 124 |
| `turn_failed`, `session_closed`, `503`, transport, WebSocket dial | plain error | 1 |

### Ordering and gates

1. Red: operation-level tests (WS route, no first-packet loss, reasoning silence, suffix backfill,
   NDJSON, status, close, coded errors, timeout, flag conflicts) fail because `runs ask` is unknown.
2. Green: wire DTOs + command → reader/stream loop → `ops_cmd` mount → `APIError.Code`.
3. Refactor: gofmt, targeted tests, full quality gate.

## Phase 2 - Verification

- `gofmt -l internal/cli`
- `go vet ./internal/cli/...`
- `go test ./internal/cli/ -run TestRunsAsk -count=1`
- `go test ./internal/cli/... -count=1`
- `go run ./scripts/check-go-quality.go`
- Write `/.sofa/artifacts/summary.md`

## Complexity Tracking

No violations: one new file, one mount line, one field on `APIError`, and one test file. No new
package, no interface, no dependency. No changes outside `internal/cli/**`.
