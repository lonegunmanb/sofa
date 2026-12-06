# Contract: `/mcp` Streamable HTTP host

## C1 — Route, reservation and mounting

```go
// internal/server/server.go
if s.mcp != nil {
	r.Handle("/mcp", mcpOriginMiddleware(bearerAuthMiddleware(s.cfg.APIToken))(s.mcp))
}

func isReservedPublicPrefix(p string) bool {
	for _, prefix := range []string{"/api", "/actors", "/dapr", "/pubsub", "/mcp"} { … }
}
```

- `r.Handle("/mcp", …)` matches the exact path only, so `/mcp/anything` reaches `NotFound` and is
  answered `404 {"error":"not found"}` with `Content-Type: application/json` even when
  `Config.UIHandler` is set.
- Supported methods are `GET`, `POST`, `DELETE` (stateful Streamable HTTP). Any other method is
  rejected by `mcpOriginMiddleware`/the SDK with `405`.

## C2 — Auth chain and principal

```text
mcpOriginMiddleware( bearerAuthMiddleware(token)( mcpserver.Handler ) )
```

- `mcpOriginMiddleware` (new, `internal/server/auth.go`):
  - for `GET`, `POST`, `DELETE`: `Origin` empty → pass; otherwise `validateSameOriginHeader`
    (`Origin: null` → 403, invalid URL → 403, host mismatch → 403, JSON body);
  - every other method → pass (the SDK answers `405`).
- `bearerAuthMiddleware(token)` (`internal/server/auth.go`):
  - `token != ""`: require `Authorization: Bearer <token>` (constant-time). Failure →
    `401 {"error":"unauthorized"}`.
  - injects `mcpserver.WithPrincipal(ctx, principal)` where
    `principal = mcpserver.TokenPrincipal(token)` = `"token:" + hex(sha256(token))[:16]` when
    `token != ""`, else `mcpserver.DevPrincipal` (`"dev-loopback"`; only reachable because
    `ValidateListenSecurity` restricts tokenless mode to `--dev` loopback).
- `mcpserver.TokenPrincipal` **owns the derivation**: the raw bearer value never reaches the request
  context, the session record or any log. The digest is taken over the exact bytes presented, so
  short tokens leak nothing (a `<= 16` character credential would otherwise have been recorded in
  full by a plain truncation).
- `--dev` tokenless mode therefore requires no header, but is still `Origin`-gated.

## C3 — Session identity and shutdown

- The registry is bound to the **HTTP boundary**, not to the `InitializedHandler` callback, so a
  session is visible as soon as the SDK creates it:
  - `ServeHTTP` wraps the response writer (`sessionCapture`) and registers the session from the
    `Mcp-Session-Id` response header of the `initialize` response — i.e. **before**
    `notifications/initialized` arrives;
  - every subsequent request refreshes `lastSeen` for its `Mcp-Session-Id` (request or response
    header), and a successful `DELETE` (`204`, no response header) drops the entry using the
    *request* header;
  - `reapIdleSessions` drops entries whose `lastSeen` is older than `Config.SessionTimeout`, so a
    session the SDK closed by idle timeout never lingers.
- Every in-flight Streamable HTTP request registers a `context.CancelFunc` under its session id.
  `mcpserver.Handler.Close() error`:
  - idempotent (`closed` flag under a mutex);
  - cancels every in-flight request (this is what actually terminates an open SSE `GET` stream,
    whose handler returns on `req.Context().Done()`), then closes every tracked `*mcp.ServerSession`;
  - for a record with **no** SDK handle — a handshake that never sent `notifications/initialized`, so
    the `InitializedHandler` never ran — reaches the SDK by driving the transport's own `DELETE` path
    (`terminateSession`, addressed at the wrapped `StreamableHTTPHandler` so the 503 shim is bypassed).
    The SDK exposes no close-by-id, so clearing the registry alone would leave that session alive
    inside the SDK and shutdown must not depend on a notification a client may never send;
  - afterwards `ServeHTTP` answers `503 {"error":"mcp server is shutting down"}`.
- `Server.StopPublic(ctx)` and `Server.Stop(ctx)` both call `s.mcp.Close()` before/alongside
  `s.hub.Close()`, so no client keeps a live stream after a graceful stop.
- Observables: `SessionCount()` is already `1` after `initialize` and before the initialized
  notification; an open SSE `GET` stream terminates when `Close()` runs; `DELETE` decrements the
  count; afterwards `POST /mcp` is answered `503`. The 503 only proves the wrapper stopped answering,
  so SDK teardown is pinned separately at the transport level: a live handshake-only session answers
  its own `DELETE` with `204`, and after `Close()` the same `DELETE` answers `404 session not found`.

## C4 — Resources

| URI | MIME | Handler |
| :--- | :--- | :--- |
| `sofa://workers/capacity` | `application/json` | `readWorkerCapacity` |
| `sofa://runs/{run_id}/topology` | `application/json` | `readRunTopology` |
| `sofa://runs/{run_id}/nodes/{node_addr}/timeline` | `text/markdown` | `readNodeTimeline` |
| `sofa://runs/{run_id}/artifacts/{artifact_id}` | per case (see data-model) | `readArtifact` |

Result envelope:

```go
&mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
	URI:      req.Params.URI,
	MIMEType: mime,
	Text:     body,
}}}
```

`URI` is always the **request** URI `req.Params.URI`, echoed verbatim on success and on failure
(`mcp.ResourceNotFoundError(req.Params.URI)`); it is never reconstructed from parsed parts, because
the SDK preserves an explicit URI and a client must see the URI it asked for.

The URI is parsed **once**: `url.URL.EscapedPath()` is split on `/` and each segment is decoded
exactly once with `url.PathUnescape`. Splitting the already-unescaped `url.URL.Path` and then
unescaping each segment would decode twice — an encoded separator (`%2F`) would become a real
separator and split a node address, and an encoded literal `%` (`%2525` → `%25`) would surface as an
invalid escape.

## C5 — Artifact content policy (non-negotiable)

1. The HTML gate runs **first, before any size resolution**: if the declared `art.Type`
   (case-insensitive, trimmed, `;`-parameters stripped) is `text/html`, `application/xhtml+xml` or
   `image/svg+xml`, or `path.Ext(relPath)` **or** `path.Ext(name)` is
   `.html`/`.htm`/`.xhtml`/`.svg` → JSON metadata + deeplink, **zero `Stat` and zero `Get`**, and
   never any HTML source — even when `SizeBytes` is unknown. The same extension set is applied to
   *both* fields (a Name-only `.htm`/`.xhtml`/`.svg` must not slip through), and the MIME declaration
   is checked alongside the extensions so a benign filename cannot smuggle markup.
2. `size := art.SizeBytes`; if `size <= 0`, `size = BlobStore.Stat(blobKey).SizeBytes`. A `Stat`
   failure is **fail-closed**: `blob.ErrNotFound` → `mcp.ResourceNotFoundError`, any other error →
   JSON metadata (`reason: "size_unknown"`), and `Get` is never reached with an unknown size.
3. If `size > 16 MiB` → JSON metadata + deeplink, **no `Get`**.
4. Otherwise `Get(ctx, blobKey, art.SHA256)` and read at most `16 MiB + 1` bytes; if the read
   exceeds `16 MiB` → JSON metadata (defence against a lying `SizeBytes`).
5. `zip.NewReader`, and a readable `payload` entry is **required**:
   - invalid archive, or an archive without a `payload` entry → JSON metadata
     (`reason: "unreadable"`); raw archive bytes are never handed to MIME or text detection;
   - `type == "directory"` → `entries` sorted by path, first `200`, `{path, bytes}`;
   - `type == "file"` → `io.LimitReader(entry, 65537)` (bounded decompression, so a zip bomb cannot
     inflate past the contract). The sample is redacted (`redactText(text, RunSensitiveValues(run))`)
     **before** the byte ceiling, because `[redacted]` is longer than the secret it replaces and
     capping first would let the emitted text grow past the ceiling. Truncation is decided on the
     **source sample** (`len(payload) > 65536` or the redacted text exceeding `65536`) so a payload
     that redaction happens to shrink back under the ceiling still reports that it continues; the
     emitting cut is `clampRuneCut(text, 65536-len(marker))` + the marker
     `"\n...[TRUNCATED at 65536 bytes]"`, which is charged **against** the budget. A `65536`-byte
     payload is therefore returned untouched, a `65537`-byte one yields exactly `65536` bytes ending
     in the marker, and a payload whose redaction grows past the ceiling is cut to `65536` bytes
     including the marker — `len(final) <= 65536` always holds;
   - non-UTF-8 content → JSON metadata (`reason: "binary"`). The `65537`-byte lookahead is an
     arbitrary read boundary, not evidence of malformed encoding, so an **incomplete trailing rune**
     at that boundary is trimmed before validation (`trimSeveredRune`) and the payload is still
     returned as text; only malformed bytes inside the sample classify as binary;
   - a payload whose extension-derived type or `http.DetectContentType` result is an HTML MIME type
     → JSON metadata (`reason: "html_preview_only"`), so markup hidden under a benign entry name is
     still never returned as source.
6. `deeplink` is always `/runs/{run_id}?node={node_addr}`.

Every byte ceiling in this slice is an **emitted-response** ceiling, not a per-item budget:
`capText`/`clampLogLine` reserve `len(marker)` from the limit and cut on a UTF-8 rune boundary, so
`len(result) <= limit` always holds (including the marker), and the empty/omitted payload path is
subject to the same accounting.

## C6 — Tools (read-only)

| Name | Input schema | Invariants |
| :--- | :--- | :--- |
| `sofa_list_runs` | `namespace? string`, `status? string`, `limit? int` | `limit` default `50`, clamped to `200`, `1` floor |
| `sofa_get_run` | `run_id string` (required) | no reveal flag; `Sensitive` outputs → `"<sensitive>"` |
| `sofa_get_node` | `run_id`, `node_addr`, `include_hcl? bool` | merges state + sanitized worker config + optional editable HCL (failure → `hcl_error`); `worker_config` is always populated, falling back to the static plan-level config for an undispatched node |
| `sofa_query_node_logs` | `run_id`, `node_addr`, `epoch? uint`, `event_kind? string`, `tail_lines? int` | `tail_lines` default `100`, hard clamp `200` (newest 200, in order); per-line cap `4096` bytes **including** the clamp marker; `[redacted]` preserved; shard tailing is streamed in `32 KiB` chunks and never retains more than `64 KiB` of any single record — a longer record is clipped to its `64 KiB` head and reported as `truncated`, so memory is bounded by `tail_lines × 64 KiB` regardless of shard or record size |
| `sofa_list_decisions` | `namespace? string`, `run_id? string` | order `P0 > P1 > P2`, then blocking count desc, then `created_at` asc; the `PENDING` scope is pushed down and re-checked locally |
| `sofa_get_decision_brief` | `run_id`, `card_id`, `node_addr?` | exact deeplink `/decisions/{card_id}?run={run_id}&node={node_addr}`; returns the `DecisionContextSnapshot` (`snapshot`) and never `widget_html` |
| `sofa_list_vars` | `scope? string`, `namespace? string`, `run_id? string` | `sensitive = true` → `value: null` (key present) |

All seven tools are annotated read-only in their description text and perform zero writes: no
`StartRun`, `PauseRun`, `ResumeRun`, `RerunNode`, `RespondDecision`, `UpsertVars` call exists in
`internal/mcpserver`.

## C7 — Non-goals enforced by review

- No `internal/mcp` (client) change.
- No `ConfigActor` plaintext-secret read: sensitive values only come from the existing
  `ResolveVarsForPlan` projection.
- No Stage 7 IM (`082`–`093`) type, actor or design reference.

## C8 — Shared projections with the REST surface

The MCP tools are adapters over the existing REST projections; they must not fork them.

- **HCL export**: `internal/server/diverge_handlers.go` exposes one
  `projectNodeHCL(ctx, runID, nodeAddr) (*nodeHCLProjection, error)` carrying the diagnostics, the
  resolved node and the work-head projection, with a typed `nodeHCLFailure` for each failure class
  (no plan archive, unknown node, backend unavailable, invalid override). `handleNodeHCL` (REST
  `GET /runs/{run_id}/nodes/{node_addr}/hcl`) and `MCPNodeDetail(include_hcl: true)` both call it;
  the REST handler keeps its exact `503`/`404`/`500`/`422` mapping and diagnostics serialization,
  and the MCP tool maps the same sentinels onto `hcl_error` instead of an RPC failure.
- **Decision lists**: `buildDecisionViews(ctx, query)` performs the run-scoped/unscoped resolution
  for both `GET /decisions` and `sofa_list_decisions`. `handleListDecisions` must handle the
  returned error in **both** modes: run-scoped through `decodeRunBackendError` (unchanged
  `404`/`500`), unscoped through `writeJSONError(w, 500, ...)`. A `ListRuns` failure may never
  surface as `200 {"decisions": []}` (nor `200 {"count": 0}` with `count_only=true`).
- A run-scoped listing never calls `ListRuns`.
