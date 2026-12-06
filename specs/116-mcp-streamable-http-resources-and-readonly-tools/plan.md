# Implementation Plan: Slice 116 — `/mcp` Streamable HTTP host, Resources & read-only Tools

**Feature**: `specs/116-mcp-streamable-http-resources-and-readonly-tools/`
**Blueprint**: `docs/stage8/116-mcp-streamable-http-resources-and-readonly-tools.md`
**Upstream design**: `docs/stage8/mcp-and-sep3415-events-design.md` §2.1–§2.2, §3.1–§3.2
**Prerequisite slice**: `115b` (shared server ops, upload tickets, fuses)

## Constitution Check

| Principle | Gate | Result |
| :--- | :--- | :--- |
| I. Spec-First Delivery | `specs/116-*` exists with spec/plan/research/data-model/contracts/quickstart/tasks before production code | PASS — authored first, tasks ticked only after verification |
| II. Strict TDD | failing test first, then minimal implementation, then refactor | PASS — `mcpserver_read_test.go` is committed as the RED baseline; evidence recorded in `tasks.md` |
| III. Pure Core & Real-Dependency Boundaries | `internal/mcpserver` has no Dapr/`os/exec` coupling; it consumes consumer-owned interfaces and `blob.Store` | PASS — `Service` port + `blob.Store` only; the test uses a real `blob.LocalStore` over `t.TempDir()` and a real `.zip` |
| IV. Runtime Enforcement Over Prompt Trust | masking/size/HTML gates are code, never prompt instructions | PASS — `SizeBytes > 16 MiB`, `.html` MIME, `sensitive` masking and line caps are unconditional branches |
| V. Single-Node & Distributed Parity | identical behaviour in dev and distributed modes | PASS — the mount lives in `buildPublicRouter`, shared by both modes; the only difference is token vs `dev-loopback` principal |
| VI. Research-First & Surgical Sizing | single-purpose slice, no bundling | PASS — 3 production packages, 4 Resources, 7 read Tools, zero write paths |

No violations. Complexity Tracking is intentionally empty.

## File table

| Layer | Path | Operation | Responsibility |
| :--- | :--- | :--- | :--- |
| Dependency | `go.mod`, `go.sum` | Modify | add `github.com/modelcontextprotocol/go-sdk v1.8.0` |
| MCP core | `internal/mcpserver/server.go` | Create | `Config`, `Service` port + DTOs, `Handler`, principal context, session registry, `Close()` |
| MCP resources | `internal/mcpserver/resources.go` | Create | topology, timeline, artifact and worker-capacity readers plus `.zip`/redaction helpers |
| MCP tools | `internal/mcpserver/tools_read.go` | Create | the seven read-only tools and their projection masking |
| Server port | `internal/server/handlers.go` | Modify | exported `MCP*` projection methods + helper extractions (`buildRunDetail`, `buildNodeDetail`, `buildDecisionViews`, `nodeLogTailWindow`, `resolveNodeLogTarget`) |
| Server wiring | `internal/server/server.go` | Modify | `mcp` field, `mcpserver.New` in `New`, exact `/mcp` mount, `/mcp` reserved prefix, `Close()` in `StopPublic`/`Stop` |
| Server auth | `internal/server/auth.go` | Modify | `principal` injection in `bearerAuthMiddleware`, `mcpOriginMiddleware` |
| Server HCL reuse | `internal/server/diverge_handlers.go` | Modify | extract `buildNodeHCL` so `include_hcl` reuses the diverge editor export |
| Test | `internal/mcpserver/mcpserver_read_test.go` | Create | the three mandatory RED cases |

`internal/server/diverge_handlers.go` is the only file outside the blueprint's list. It is required
because `sofa_get_node(include_hcl=true)` must return exactly the HCL the diverge editor shows; the
alternatonly would be copying the archive-load/export pipeline into a second package.

## Helper signatures added to `internal/server`

```go
func (s *Server) buildRunDetail(ctx context.Context, runID string, reveal bool) (RunDetailResponse, error)
func (s *Server) buildNodeDetail(ctx context.Context, runID, nodeAddr string, reveal, boardOnly bool) (NodeDetailResponse, error)
func (s *Server) buildDecisionViews(ctx context.Context, q decisionQuery) ([]decisionCardView, error)
func (s *Server) nodeLogTailWindow(ctx context.Context, runID, nodeAddr string, currentEpoch uint64, tailLines int) ([]string, bool, error)
func (s *Server) resolveNodeLogTarget(ctx context.Context, runID, nodeAddr string) (string, uint64, error)
func (s *Server) buildNodeHCL(ctx context.Context, state *run.GetRunStateResp, summary *run.NodeRunSummary) (run.NodeHCLResponse, error)
```

The existing handlers become thin wrappers (`handleGetRun`, `handleGetNode`, `handleListDecisions`,
`writeNodeLogTail`, `handleNodeHCL`) so the REST behaviour is bit-identical while MCP reuses them.

## Data flow

```text
MCP client (Streamable HTTP)
  └─ chi route "/mcp"
       ├─ mcpOriginMiddleware        (GET/POST/DELETE, Origin: null / cross-site => 403 JSON)
       ├─ bearerAuthMiddleware       (401 when token set and missing; injects principal)
       └─ mcpserver.Handler
            ├─ mcp.Server (official go-sdk)  -> Resources + read Tools
            └─ Service port -> *server.Server (buildRunDetail/buildNodeDetail/...)
                                 └─ Backend (RunActor/NodeActor/ConfigActor stubs) + blob.Store
```

## Key decisions

- **D1 — No import cycle.** `internal/server` imports `internal/mcpserver` (to mount the handler), so
  `internal/mcpserver` defines the `Service` port and all DTOs; `*server.Server` implements them with
  exported `MCP*` methods. Tests live in `package mcpserver_test` and may import `internal/server`.
- **D2 — Masking is duplicated on purpose.** The REST projection already masks, but `mcpserver`
  re-masks `Sensitive` outputs, forces `value: null` for sensitive variables and clears
  `WidgetHTML`/`WidgetBlobKey`. A future projection regression must not be able to leak through MCP.
- **D3 — Exact route, reserved prefix.** `r.Handle("/mcp", ...)` matches only `/mcp`; every other
  `/mcp*` path falls through to `NotFound`, which `isReservedPublicPrefix` turns into JSON `404`, so
  the SPA fallback can never serve HTML to an MCP client.
- **D4 — Artifacts are always ZIPs.** `artifact.Service.Publish` packs both `file` and `directory`
  declarations into `runs/<run>/artifacts/<id>.zip`, so the resource always uses `zip.NewReader`
  after the `16 MiB` gate; `type == "file"` reads the single entry.
- **D5 — Session lifecycle.** The SDK's `StreamableHTTPHandler` has no exported close, so
  `mcpserver` tracks `*mcp.ServerSession` from `InitializedHandler` and closes each one; the SDK
  removes closed sessions from its own map, which makes the post-shutdown `404 session not found`
  observable.
- **D6 — Log tailing reuses the ring window.** `nodeLogTailWindow` is extracted from
  `writeNodeLogTail` verbatim (newest-shard-first, bounded window, `hasNodeLogRecordsBefore`), so MCP
  and REST can never disagree about truncation.
