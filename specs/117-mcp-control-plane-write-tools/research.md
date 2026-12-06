# Research: MCP Control-Plane Write Tools (Slice 117)

## R1 — How does `go-sdk/mcp` surface a handler error?

Investigated `github.com/modelcontextprotocol/go-sdk@v1.8.0`:

- `mcp.AddTool` installs a *typed* handler wrapper (`mcp/tool.go`). A handler returning `(nil, any,
  err)` is converted to `CallToolResult{IsError: true, Content: [text(err)]}` and the JSON-RPC call
  itself succeeds with HTTP `200`.
- If the returned error is already a `*jsonrpc.Error`, the wrapper returns it unchanged, so the
  transport writes a real top-level JSON-RPC `error` object.
- `Server.AddReceivingMiddleware(middleware ...Middleware)` wraps the *method* handler, i.e. it sits
  outside the typed wrapper. It therefore observes the already-converted result for ordinary errors,
  but it observes a raw `*jsonrpc.Error` bubbled from a non-tool handler (and from a tool handler that
  returns one).

**Decision**: define `internal/mcpserver.ProtocolError`; convert it to `*jsonrpc.Error` at every
write-tool return site, and install `protocolErrorMiddleware` as a receiving middleware so any
sentinel escaping a handler is still mapped. This satisfies the blueprint's "through
`AddReceivingMiddleware`" requirement while remaining robust to the SDK's wrapper ordering. Verified
empirically by the protocol test asserting `*jsonrpc.Error.Code == -32024`.

## R2 — Can `internal/mcpserver` return a `server` error type?

No. `internal/server` imports `internal/mcpserver` to mount `/mcp`, so the reverse import would be a
cycle. The write operations must be added to the consumer-owned `Service` interface, and protocol
errors must be *defined in `mcpserver`* and returned by the `server` implementation (which is allowed
to import `mcpserver`). This keeps `mcpserver` free of `internal/server` and of the actor runtime.

## R3 — Where does `CallerSource` come from during a tool call?

`mcp.CallToolRequest.Session.InitializeParams().ClientInfo.Name` is available on every tool call. The
handshake already sanitizes the name in `onInitialized` (`session.SanitizeClientName`), and
`session.CallerSource.Normalize()` is idempotent, so the tools derive:

```go
session.CallerSource{Kind: session.CallerKindMCP, ClientName: clientInfo.Name}.Normalize()
```

No HTTP-layer plumbing and no bearer-token coupling is needed.

## R4 — Is 115a's `CallerSource` plumbing on the node side complete?

Partially. `session.CallerSource`, `session.HumanInterjection.Source`,
`session.ConversationEntry.Source` and `session.FormatInterjectionForLLM` exist, and
`run.SubmitTrapDecisionReq.Source` exists. However `node.EnqueueInterjectionReq` and
`node.SubmitDecisionReq` do **not** carry `Source`, and `NodeActor` does not persist one.

**Decision**: add the two `Source` fields and persist them on the interjection record, the mirrored
conversation entry and the answered decision card. This is minimal, additive and required by the
blueprint's "自动注入 CallerSource" invariant. Zero value means human, so no historical behaviour
changes.

## R5 — Which existing sensitive classification should fork reuse?

`forkVarSensitivity(entry, resolved, vars, newCustom)` already covers exactly what the blueprint
demands: Plan `variable` schemas, compiled snapshot `SensitiveMark`s, the caller-supplied custom
inputs, and `ResolveVarsForPlanResp.SensitiveNames` (which is the `global` + `namespace` metadata).
The MCP fence therefore inspects only that map — no second classification implementation.

## R6 — How is a `node_addr`-less decision answer resolved?

`Server.locateDecisionOwner(ctx, cardID)` sweeps every non-deleted run's `ListDecisions`; when the
caller supplies a `run_id`, `lookupDecisionCard` first checks `st.TrapDecisions` and then the run's
node cards. The MCP tool uses `lookupDecisionCard(ctx, cardID, runID, nodeAddr)` and reads
`view.NodeAddr`. A card that is already answered still resolves (fallback branch) and the Actor then
returns the authoritative conflict, which is what the blueprint wants ("重提已失效旧 card_id 报错").

## R7 — `base_mode` values

`run.DivergeBaseModeBase = "base"`, `run.DivergeBaseModeWorkHead = "work_head"`. `"original_base"`
never existed. The tool schema exposes exactly the two legal values and the server re-validates with
`parseDivergeBaseMode`.

## R8 — How to exercise real orchestration in tests

`internal/server` already has `memBackend` (`package server_test`) with `StartRun`, `PauseRun`,
`ResumeRun`, `DeleteRun`, `RerunNode`, `SubmitDecision`, `SubmitTrapDecision`, `EnqueueInterjection`,
`ListVars`/`UpsertVars`/`DeleteVar` and call logs, plus `newDivergeTestServer`/`seedDivergeSourceRun`
fixtures. Reusing them gives a truthful lifecycle test without Dapr. The `mcpserver` package keeps a
protocol-level test against a scripted `Service` fake because it cannot import `server_test` helpers.

## R9 — Upload URL construction

`sofa_mint_plan_upload` must return an absolute URL. `Server.PublicAddr()` returns the bound listener
address, and the redeem route is `POST /api/v1/runs/upload-tickets/{ticket}`. The port builds
`http://<PublicAddr>/api/v1/runs/upload-tickets/<ticket>`; TLS termination is the operator's concern
and the URL is informational for the client, which always POSTs the ticket itself.
