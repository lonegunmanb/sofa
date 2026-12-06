# Feature Specification: `/mcp` Streamable HTTP Host, MCP Resources & Read-Only Observation Tools

**Feature Branch**: `116-mcp-streamable-http-resources-and-readonly-tools`
**Created**: 2026-12-09
**Status**: Implemented
**Input**: Stage 8 blueprint `docs/stage8/116-mcp-streamable-http-resources-and-readonly-tools.md`; design
`docs/stage8/mcp-and-sep3415-events-design.md` §2.1–§2.2, §3.1–§3.2; `docs/stage8/README.md`
contracts #1/#2/#4/#6.

## 1. Problem Statement

The control plane is observable only through the REST/WebSocket API and the Vue dashboard. An MCP
client (an agent host, an IDE, a chat front end) has no way to inspect a Run, read a node timeline,
tail a node's NDJSON log, or read a published artifact.

Slice `116` introduces the *transport and read surface* only: an official-SDK MCP server mounted at
`/mcp` on the public listener, four read-only Resources, and seven read-only Tools. It never mutates
control-plane state, and it never becomes a second implementation of the REST projection logic: it
consumes the same `internal/server` read models through a narrow, consumer-owned port.

Three things must be true before any write tool (`117`) can be added:

1. `/mcp` is a reserved public prefix with the same security posture as `/api/v1`: bearer auth
   (`SOFA_API_TOKEN`, or `--dev` tokenless loopback), a *per-method* `Origin` gate (GET/POST/DELETE),
   and JSON `404` for unknown `/mcp/*` paths even when the SPA fallback `UIHandler` is configured.
2. Every active MCP stream can be closed during `Server.StopPublic`, so a graceful shutdown never
   leaves a client holding a dead SSE connection.
3. The read surface is genuinely read-only and leak-free: sensitive `outputs` become
   `"<sensitive>"`, a `sensitive = true` input variable is always `value: null`, a decision brief
   never carries `widget_html`, and a `.zip` artifact is never downloaded when it is too large and
   never returns HTML source at all.

## 2. User Stories

### US1 — Connect an MCP client to the control plane over Streamable HTTP

As an MCP client I connect to `https://<control-plane>/mcp` with `Authorization: Bearer <token>` (or
without a token in `--dev` loopback mode) and see four Resources and seven read Tools.

**Acceptance**

- `internal/mcpserver` is a new package (the client package `internal/mcp` is untouched) built on
  `github.com/modelcontextprotocol/go-sdk/mcp`, exposing `mcpserver.New(Config) *Handler` where
  `*Handler` implements `http.Handler` and `Close() error`.
- `internal/server` mounts the handler on exactly `/mcp` (GET/POST/DELETE) and adds `/mcp` to
  `isReservedPublicPrefix`, so `GET /mcp/unknown` returns JSON `404` — never SPA HTML — when
  `UIHandler` is set.
- `mcpOriginMiddleware` runs *before* bearer auth and applies `validateSameOriginHeader` to
  `GET`, `POST` and `DELETE`: a missing `Origin` passes, `Origin: null` and any cross-site origin are
  `403 {"error": ...}` with JSON content type.
- `bearerAuthMiddleware` injects the caller principal into `r.Context()`
  (`token:<sha256Hex[:16]>` when a token is configured, `dev-loopback` otherwise), which
  `mcpserver` exposes via `WithPrincipal`/`PrincipalFromContext`.
- The MCP `initialized` notification binds `session.SanitizeClientName(clientInfo.name)` to the
  server session registry; `Handler.Close()` closes every tracked `*mcp.ServerSession`, and
  `Server.StopPublic`/`Server.Stop` both call it.
- Reusing a session id after `Handler.Close()` is rejected by the SDK (`404 session not found`).

### US2 — Read the four control-plane Resources

As an MCP client I read a Run's topology, a node's interleaved timeline, a published artifact and the
worker fleet capacity.

**Acceptance**

- `sofa://runs/{run_id}/topology` → `application/json` (≤ `256 KiB`) with per-node status,
  `depends_on`, `parent_dynamic_addr`, branch/SHA and the node error summary.
- `sofa://runs/{run_id}/nodes/{node_addr}/timeline` → exactly `text/markdown`, produced by
  `session.FormatInterleavedTimeline` over the complete checkpoint records and the board
  conversation (≤ `256 KiB`).
- `sofa://runs/{run_id}/artifacts/{artifact_id}`:
  - reads the in-memory `PublishedArtifact.SizeBytes` (falling back to `BlobStore.Stat` only when it
    is `0`) *before* touching content;
  - `> 16 MiB` or an `.html`/`text/html` artifact returns JSON metadata plus the preview deep link
    `/runs/{run_id}?node={node_addr}` and never downloads/returns content;
  - otherwise downloads once, verifies SHA-256 through `BlobStore.Get`, and opens the `.zip` with
    `zip.NewReader`: `type == "directory"` returns the first `200` entries (path + bytes), a single
    UTF-8 file is read through `io.LimitReader(entry, 65537)` and truncated at exactly `65536` bytes
    with the literal suffix `\n...[TRUNCATED at 65536 bytes]`, then scrubbed with that Run's
    sensitive variable values;
  - a binary single file returns JSON metadata instead of mojibake.
- `sofa://workers/capacity` → `application/json` with the same whitelist projection as
  `GET /api/v1/workers` (capacity watermarks, GPU health, drain reservation, six-dimension funnel),
  and an explicit `unavailable` payload when no process registry is configured.

### US3 — Inspect Runs, nodes, logs, decisions and variables with the seven read Tools

**Acceptance**

- `sofa_list_runs(namespace?, status?, limit?)`, `limit` defaults to `50`, hard cap `200`.
- `sofa_get_run(run_id)` — the reveal flag does not exist for MCP and any sensitive output is
  `"<sensitive>"`.
- `sofa_get_node(run_id, node_addr, include_hcl?)` — merges node state, the slice-113 sanitized
  worker configuration projection and, when `include_hcl` is true, the `diverge`-editable HCL
  (best effort: an export failure is reported as a field, never as a tool failure).
- `sofa_query_node_logs(run_id, node_addr, epoch?, event_kind?, tail_lines?)` — `tail_lines`
  defaults to `100` and is clamped to `200` (a client-supplied `5000` yields the newest 200 records),
  `epoch` selects one shard, `event_kind` filters on the NDJSON `kind` field, and each returned line
  is capped at `4 KiB`. Write-side `redact.Placeholder` (`[redacted]`) markers survive untouched.
- `sofa_list_decisions(namespace?, run_id?)` — ordered `P0 > P1 > P2`, then by blocking count, then
  by creation time.
- `sofa_get_decision_brief(run_id, card_id, node_addr?)` — returns question, option hints,
  `DecisionContextSnapshot`, category/tags/priority and the exact deep link
  `/decisions/{card_id}?run={run_id}&node={node_addr}`; `widget_html` is never present.
- `sofa_list_vars(scope?, namespace?, run_id?)` — a `sensitive = true` entry is emitted with the key
  `value` present and JSON `null`.

## 3. Functional Requirements

- **FR-001** `internal/mcpserver` owns the consumer-side `Service` port (11 methods) and its DTOs; it
  MUST NOT import `internal/server` (that import would be a cycle, because `internal/server` mounts
  `mcpserver.Handler`).
- **FR-002** `mcpserver.WithPrincipal`/`PrincipalFromContext` and `DevPrincipal = "dev-loopback"`;
  `bearerAuthMiddleware` injects the principal on every authenticated call.
- **FR-003** `mcpOriginMiddleware` checks `GET`, `POST` and `DELETE` (never the legacy
  `requiresOriginCheck`, which only covers mutating `/api/v1` methods and `GET /api/v1/ws`).
- **FR-004** `/mcp` is mounted as an exact route and added to `isReservedPublicPrefix`; the bearer
  middleware wraps the MCP handler, and `mcpOriginMiddleware` wraps the bearer middleware.
- **FR-005** `Handler.Close()` is idempotent, closes tracked sessions, and makes the handler answer
  `503 {"error":"mcp server is shutting down"}`; both `StopPublic` and `Stop` call it.
- **FR-006** The `initialized` handler records `SanitizeClientName(req.ClientInfo().Name)` and the
  request principal for the session id.
- **FR-007** The artifact resource never calls `BlobStore.Get` when `SizeBytes > 16 MiB` or the
  artifact is HTML, and never calls `io.ReadAll` on an unbounded reader (download capped at
  `16 MiB + 1`).
- **FR-008** Directory listings are sorted by path, capped at `200` entries, and report total entry
  count plus `truncated`.
- **FR-009** Single-file text is redacted with the Run's sensitive values obtained from the existing
  `ResolveVarsForPlan` projection; no `ConfigActor` plaintext secret read is added.
- **FR-010** `sofa_list_vars` masks any `Sensitive` entry defensively, even if the underlying
  projection regressed.
- **FR-011** Decision projections always clear `WidgetHTML`/`WidgetBlobKey` and are built from the
  existing `decisionTopology` priority logic (no duplicated blast-radius math).
- **FR-012** `sofa_query_node_logs` clamps `tail_lines` to `[1,200]` and truncates every line to
  `4096` bytes without splitting UTF-8.
- **FR-013** `internal/server` exports read-only projection methods (`MCPListRuns`, `MCPRunDetail`,
  `MCPNodeDetail`, `MCPNodeLogs`, `MCPDecisions`, `MCPDecisionBrief`, `MCPListVars`, `MCPRunVars`,
  `MCPFindArtifact`, `MCPSensitiveValues`, `MCPWorkerCapacity`) that reuse the same helpers as the
  REST handlers.
- **FR-014** `gofmt`, `go vet ./...`, `go test ./... -count=1` and `go run ./scripts/check-go-quality.go`
  pass.

## 4. Out of Scope

- All eleven write Tools, the `-32024` cross-scope sensitive-variable block and the `-32025` fuse
  error (slice `117`).
- The MCP event journal, SEP-3415 `events/*` methods and webhooks (slices `118`–`119`).
- `sofa mcp stdio` and CLI event pipes (slices `120`–`121`).
- Any prompt-visible mutation of a Run (`pause`, `resume`, `rerun`, `diverge`, `fork`).
- Any `082`–`093` IM gateway type, actor or design (Stage 7 Track A stays suspended).

## 5. Success Criteria

- `go test ./internal/mcpserver/ -count=1` passes
  `TestMCPServer_AuthAllMethodOriginAndSPAIsolation`,
  `TestMCPResources_ZipArtifactDirectoryHTMLAndSizeGuard` and
  `TestMCPReadTools_LogTailCapSensitiveMaskAndDecisionDeeplink`.
- The 20 MiB artifact case performs zero `BlobStore.Get`/`Stat` calls (asserted through a store
  wrapper that fails the test on any content read).
- `resources/read` on the timeline URI returns `MIMEType == "text/markdown"`.
- `Server.StopPublic` closes an initialized session: a follow-up request with that session id is
  rejected.
- `go run ./scripts/check-go-quality.go` passes.
