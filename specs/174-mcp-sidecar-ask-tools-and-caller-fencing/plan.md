# Implementation Plan — Slice 174: MCP sidecar tools + caller fencing

**Branch**: `174-mcp-sidecar-ask-tools-and-caller-fencing`

**Depends on**: `172` (REST + `Backend.Sidecar*` + `resolveSidecarTarget`), `171` (daemon DTOs).

## Architecture

```
MCP client
   │  tools/call sofa_sidecar_ask
   ▼
internal/mcpserver/tools_sidecar.go     (tool schema, annotations, wait loop)
   │  Service.MCPSidecarAsk / Get / Reset   ← consumer-owned port (types.go)
   ▼
internal/server/mcp_port.go             (resolveSidecarTarget + daemon.Sidecar*Request)
   │  Backend.SidecarAsk/Get/Reset         ← slice 172 boundary
   ▼
worker daemon sidecar_* Dapr RPC (slice 171)
```

The prompt fence is pure session-package logic:

```
raw question ──▶ session.FormatSidecarQuestionForLLM(question, CallerSource{mcp, client})
                     │ escape every (?i)</mcp_agent_  →  <\/mcp_agent_
                     ▼
                <mcp_agent_question client="claude-desktop"> … </mcp_agent_question>
```

`SidecarAskQuery.Question` keeps the raw text; `SidecarAskQuery.LLMQuestion` carries the fence. The
port forwards both to the daemon, exactly like the REST handler's `question` / `llm_question` fields.

## Design decisions

1. **Package-local port payloads.** `mcpserver` must never import `internal/server` (cycle) and stays
   free of `internal/worker/**`; the port payload types (`SidecarAskQuery`, `SidecarAskResult`,
   `SidecarGetQuery`, `SidecarStatusView` + `SidecarRoleView`/`SidecarTurnView`,
   `SidecarResetQuery`, `SidecarResetResult`, `SidecarError`) are plain structs mirroring the daemon
   DTO projection. `internal/server/mcp_port.go` converts.
2. **Reuse `resolveSidecarTarget`.** The MCP port calls the slice-172 resolver so run/node/non-worker
   /liveness precedence and canonical addressing are identical on both surfaces.
3. **Structured refusal code `-32026`.** The MCP range `-32000…-32099` is implementation-defined.
   `-32024` (Forbidden) and `-32025` (ResourceExhausted) are already taken by Stage 8 semantics, so
   sidecar refusals use `-32026` with `data.code` holding the frozen `INVALID_ARGUMENT` /
   `SESSION_NOT_FOUND` / `NODE_NOT_RUNNING` / `SIDECAR_BUSY` / `UNSUPPORTED_CAPABILITY` /
   `WORKER_UNAVAILABLE` / `SIDECAR_SESSION_CLOSED` / `SIDECAR_TIMEOUT` strings. A client branches on
   `data.code` exactly like the CLI branches on the REST envelope.
4. **Immediate first probe + 250ms poll timer.** The first `MCPSidecarGet` runs before any sleep, so
   a turn that completes instantly (or a node that already died) is answered without a tick delay;
   the timer is shortened to the remaining budget and honours context cancellation.
5. **Terminal-turn precedence.** A `completed`/`failed` record wins over a concurrent liveness error:
   the answer already exists in the worker's memory history, so losing it to a race would be wrong.
6. **Fast-fail predicate.** `!Running` → `NODE_NOT_RUNNING`; `session_id` mismatch **and** the target
   turn absent → `SIDECAR_SESSION_CLOSED`. A mismatched session with the turn still present keeps
   polling (defensive against a projection race in a fake/worker).
7. **No main-line pollution.** Tools only touch the sidecar RPCs; they never publish to
   `nodeLogPipeline`, `TimelineSeq`, `diary-messages` or the MCP event journal.

## Files

| Op | Path | Change |
| :-: | :--- | :--- |
| Modify | `internal/session/diary.go` | `FormatSidecarQuestionForLLM` + closure-tag regexp |
| Create | `internal/session/diary_test.go` | escape/fence/human passthrough tests |
| Modify | `internal/mcpserver/types.go` | port payload types + `SidecarError` + 3 `Service` methods |
| Modify | `internal/server/mcp_port.go` | 3 port methods + error mapping helpers |
| Create | `internal/mcpserver/tools_sidecar.go` | 3 tool registrations + wait loop |
| Modify | `internal/mcpserver/server.go` | `registerSidecarTools(server, h)` |
| Modify | `internal/mcpserver/mcpserver_write_test.go` | stubs on `writeFakeReadService` |
| Create | `internal/mcpserver/tools_sidecar_test.go` | catalog, fence, fast-fail, timeout, error map |
| Modify | `internal/mcpserver/mcpserver_read_test.go` | catalog lists learn the 3 new tools |

Forbidden (unchanged): `internal/actor/**`, `internal/worker/**`, `internal/cli/**`, `plugins/**`,
`web/**`, `contracts/actors/**`, `internal/actor/gen/**`, `verification/tla/**`, `wontonsched`,
`NodeContainerSpec`.

## TDD sequence

1. Red: `internal/session/diary_test.go` (`FormatSidecarQuestionForLLM` undefined).
2. Red: `internal/mcpserver/tools_sidecar_test.go` (`Service` methods / tool names undefined) and the
   stub additions that let the package compile.
3. Green: implement `diary.go`, `types.go`, `tools_sidecar.go`, `server.go`, `mcp_port.go`.
4. Refactor: shared error conversion helpers, clamp constants, comments.

## Risks

- **Fake-service pacing**: the timeout test uses `timeout_seconds: 1` to keep the suite fast while
  still proving the deadline path; the fast-fail tests assert `< 1s`.
- **Catalog test coupling**: two existing read/write catalog assertions enumerate tools; they must be
  updated in the same slice or the suite fails.
- **JSON-RPC error shape**: the SDK's typed tool wrapper hides ordinary errors inside
  `CallToolResult{IsError:true}`, so the handler must return a `*jsonrpc.Error` directly.

## Verification

```
gofmt -l internal/session internal/mcpserver internal/server
go vet ./...
go test ./internal/session/... ./internal/mcpserver/... ./internal/server/... -count=1
go run ./scripts/check-go-quality.go
```
