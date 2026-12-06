# Implementation Plan: MCP Control-Plane Write Tools (Slice 117)

**Prerequisite**: `docs/stage8/117-mcp-control-plane-write-tools.md`, `docs/stage8/mcp-and-sep3415-events-design.md`
§2.2–§2.4/§3.2, and completed slices `115a`, `115b`, `116`.

## 1. Architecture

```
MCP client
   │  tools/call
   ▼
internal/mcpserver                       (owns protocol surface only)
   ├── tools_write.go      11 tools, schemas, caller-source derivation
   ├── errors.go           ProtocolError + -32024/-32025 mapping middleware
   └── types.go            Service write port + query/result types
   │  Go interface (no import of internal/server)
   ▼
internal/server                          (owns orchestration)
   ├── mcp_write_port.go   implements the 11 MCP* methods
   ├── vars_handlers.go    exported Server.ForkRun
   ├── diverge_handlers.go exported Server.DivergeNode
   ├── handlers.go         RespondDecision gains Source; board message Source
   └── mcp_support.go      CheckMCPRunQuota / MintPlanUploadTicket (115b)
   │
   ▼
internal/actor/{run,node,config}
```

**Import direction is unchanged**: `internal/server` imports `internal/mcpserver`; the reverse is
forbidden, so all write capability enters through the `Service` interface.

## 2. Phases

### Phase 1 — Protocol error layer (`internal/mcpserver/errors.go`)

- `ProtocolError{Code int64, Message string, Data map[string]any}` implementing `error`.
- `NewForbiddenError(kind, name string)` → `-32024`; `NewFuseError(limit, max, current)` → `-32025`.
- `toJSONRPCError(err) error` converts a `*ProtocolError` into `*jsonrpc.Error` with marshalled
  `Data`; any other error passes through untouched.
- `protocolErrorMiddleware(mcp.MethodHandler) mcp.MethodHandler` is installed with
  `Server.AddReceivingMiddleware` so a sentinel escaping any handler is still delivered as a top-level
  JSON-RPC error. Tool handlers additionally convert at the return site because the SDK's generic
  typed-tool wrapper turns a plain `error` into `CallToolResult{IsError:true}` *before* the
  middleware sees it; the middleware remains the safety net for non-tool methods.

### Phase 2 — Port extension (`internal/mcpserver/types.go`)

Add eleven `MCP*` methods plus a `CallerIdentity` value and the query/result structs. Every write
query carries `Caller CallerIdentity` so the server can build a `session.CallerSource` and reason
about lineage without the mcpserver package ever knowing about `session` internals.

### Phase 3 — Shared orchestration (`internal/server`)

- Extract `Server.ForkRun(ctx, ForkRunInput) (*ForkRunResult, *apiError)` from `handleForkRun`:
  - `ForkRunInput.LockNamespace` forces the parent namespace for MCP.
  - `ForkRunInput.PersistScope` / `NewCustom` are forced empty by the MCP port.
  - MCP callers run the two-tier sensitive check and `CheckMCPRunQuota` before persistence.
  - `StartRunReq` records `CreatedBy` and `MCPLineageDepth`.
- Extract `Server.DivergeNode(ctx, runID, nodeAddr, body, caller, nextDepth)` from
  `handleDivergeRun`; `cloneDivergeRun` records `CreatedBy`/`MCPLineageDepth` on `StartRunReq`.
- `RespondDecisionRequest` gains `Source session.CallerSource`, forwarded to
  `SubmitTrapDecisionReq.Source` and `node.SubmitDecisionReq.Source`.
- `apiError{Status, Payload, Cause}` is the transport-neutral error returned by both extractions; the
  REST handler writes `Status`/`Payload`, the MCP port inspects `Cause` to pick `-32024`/`-32025`.

### Phase 4 — Node `CallerSource` persistence

`node.EnqueueInterjectionReq` and `node.SubmitDecisionReq` gain `Source session.CallerSource`;
`NodeActor` persists it on `HumanInterjection`, the mirrored `ConversationEntry` and the answered
`DecisionCard`. Zero value keeps every historical record and every human write byte-identical.

### Phase 5 — Tools (`internal/mcpserver/tools_write.go`)

`registerWriteTools(server, h)` registers the eleven tools with JSON schemas and annotations, then
`server.go` calls it and installs the middleware.

### Phase 6 — Tests

- `internal/mcpserver/mcpserver_write_test.go` — protocol layer against a scripted `Service` fake:
  tool catalog/annotations, `CallerSource` injection, `-32024`/`-32025` top-level JSON-RPC errors with
  structured data, `base_mode` pass-through, and four-kind decision routing requests.
- `internal/server/mcp_write_tools_test.go` — real orchestration over `memBackend`: full lifecycle,
  cross-scope sensitive fence, and the lineage fuse with a human HTTP fork resetting depth to `0`.

## 3. Error mapping table

| Server condition | REST | MCP |
| --- | --- | --- |
| sensitive `global`/`namespace` write or fork override | `403` | `-32024 Forbidden` + `data{scope,name}` |
| `MCPQuotaExceededError` | `429` | `-32025 ResourceExhausted` + `data{limit,max,current}` |
| `run.ErrRunNotFound` | `404` | `InvalidParams` (`-32602`) |
| `run.ErrRunConflict` / `node.ErrInvalidDecision` | `409` | `InvalidParams` with guidance text |
| backend unavailable | `503` | plain error text |

## 4. Risks & Mitigations

- **SDK error wrapping** — the typed tool wrapper hides handler errors. Mitigation: convert at the
  return site *and* keep the middleware; both paths are asserted by tests.
- **HTTP regression** — extractions are mechanical and every existing REST test must stay green.
- **Scope creep** — no new config flag, no `events/*`, no IM gateway.

## 5. Quality Gates

`gofmt -l`, `go vet ./...`, `go test ./internal/mcpserver/... ./internal/server/... -count=1`, then
`go test ./... -count=1`, then `go run ./scripts/check-go-quality.go`.
