# Tasks: Slice 116 — MCP Streamable HTTP, resources and read-only tools

**Feature**: `specs/116-mcp-streamable-http-resources-and-readonly-tools/`
**Blueprint**: `docs/stage8/116-mcp-streamable-http-resources-and-readonly-tools.md`
**TDD order**: every RED task precedes its implementation task.

Legend: `[x]` done in this workspace. The host captures the workspace; no git command was run by the
agent.

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md` (problem statement, US1–US3, FR-001..FR-014, out of scope incl. every
      `082`–`093` IM artefact, success criteria).
- [x] T002 Author `plan.md` (Constitution Check, exact file table, helper signatures, data flow,
      decisions D1–D6, empty Complexity Tracking).
- [x] T003 Author `research.md` (R1–R9: go-sdk surface, route isolation, origin scope, artifact
      egress ladder, redaction source, log-window reuse, decision sort, tool annotation, test seams).
- [x] T004 Author `data-model.md` (transport/session, resource URIs, resource projections, tool
      inputs/outputs, egress limits).
- [x] T005 Author `contracts/mcp-streamable-http.md` (C1–C7).
- [x] T006 Author `quickstart.md`.
- [x] T007 Author `tasks.md` (this file).

## Phase 2 — RED

- [x] T008 Add `TestMCPServer_AuthAllMethodOriginAndSPAIsolation` to
      `internal/mcpserver/mcpserver_read_test.go`: tokenless POST → `401` when `APIToken` is set,
      cross-site/`null` `Origin` → `403` for GET **and** POST **and** DELETE, same-origin token POST
      completes an `initialize` (session id echoed, `SessionCount() == 1`), `--dev` tokenless
      loopback stays Origin-gated, `/mcp` is a reserved JSON-404 prefix that never serves the SPA,
      and `StopPublic` closes live sessions (subsequent POST → `503`).
- [x] T009 Add `TestMCPResources_ZipArtifactDirectoryHTMLAndSizeGuard`: `list_resources`/`read_resource`
      for `sofa://runs/{run_id}/topology`,
      `sofa://runs/{run_id}/nodes/{node_addr}/timeline`,
      `sofa://runs/{run_id}/artifacts/{artifact_id}` and `sofa://workers/capacity`; zip directory
      listing truncated to 200 entries, HTML artifact returns `html_preview_only` with no body,
      `SizeBytes > 16 MiB` returns `size_limit` **without** reading the blob, 70 kB text artifact is
      capped at 64 KiB with a truncation marker, sensitive strings are scrubbed.
- [x] T010 Add `TestMCPReadTools_LogTailCapSensitiveMaskAndDecisionDeeplink`: the 7 read-only tools
      are listed with `ReadOnlyHint`/`IdempotentHint`; `query_node_logs` honours `tail_lines`
      (default 100, clamped to 200) and `event_kind`; `get_run` pins `reveal_sensitive: false` and
      masks the sensitive output; `list_vars` emits `value: null` for `sensitive = true`;
      `list_decisions` returns `P0` before `P1` before `P2`, forces `PENDING`, never carries
      `widget_html`, and `get_decision_brief` returns the exact dashboard deeplink
      `/decisions/{card_id}?run={run_id}&node={node_addr}`.
- [x] T011 Run the focused RED command and record the failure evidence.

RED evidence:

```text
$ GOFLAGS=-mod=mod GOPROXY=off go test ./internal/mcpserver/ -count=1
--- FAIL: TestMCPServer_AuthAllMethodOriginAndSPAIsolation (0.01s)
    --- FAIL: TestMCPServer_AuthAllMethodOriginAndSPAIsolation/token_is_required_when_APIToken_is_configured
        mcpserver_read_test.go:466: expected: 401 actual: 200
        mcpserver_read_test.go:469: "<!doctype html><html><body>sofa dashboard</body></html>" does not contain "unauthorized"
    --- FAIL: TestMCPServer_AuthAllMethodOriginAndSPAIsolation/every_method_rejects_a_cross-site_or_null_Origin
        mcpserver_read_test.go:486: GET with Origin "https://evil.example" must be rejected: expected 403 actual 200
    --- FAIL: TestMCPServer_AuthAllMethodOriginAndSPAIsolation/same-origin_token_request_initializes_a_session
    --- FAIL: TestMCPServer_AuthAllMethodOriginAndSPAIsolation/dev_loopback_mode_is_tokenless_but_still_Origin_gated
    --- FAIL: TestMCPServer_AuthAllMethodOriginAndSPAIsolation/the_reserved_prefix_never_serves_the_SPA
    --- FAIL: TestMCPServer_AuthAllMethodOriginAndSPAIsolation/StopPublic_closes_live_MCP_sessions
--- FAIL: TestMCPResources_ZipArtifactDirectoryHTMLAndSizeGuard (0.00s)
--- FAIL: TestMCPReadTools_LogTailCapSensitiveMaskAndDecisionDeeplink (0.00s)
FAIL	github.com/lonegunmanb/sofa/internal/mcpserver	0.023s
FAIL
```

Every one of the 23 assertion failures had a single root cause: `/mcp` was not mounted, so
tokenless and cross-origin requests fell through to the SPA handler and answered `200` with the
dashboard HTML instead of `401`/`403`. That is the intended RED signal for a slice that adds an
endpoint rather than changing existing behaviour.

## Phase 3 — GREEN (`internal/mcpserver`)

- [x] T012 `internal/mcpserver/types.go`: package doc, the 10-method `MCP*`-prefixed `Service` port
      (`MCPListRuns`, `MCPRunDetail`, `MCPNodeDetail`, `MCPNodeLogs`, `MCPDecisions`,
      `MCPDecisionBrief`, `MCPListVars`, `MCPFindArtifact`, `MCPSensitiveValues`,
      `MCPWorkerCapacity`), the query DTOs, `RunProjection`/`NodeProjection`/`DecisionView`/
      `NodeLogsPage`/`ArtifactProjection`, and the `ServerName`/`DevPrincipal`/
      `TokenPrincipalPrefix`/`sensitiveMaskLiteral` constants.
- [x] T013 `internal/mcpserver/server.go`: `Config{Service, BlobStore}`, `Handler`, `New`,
      `onInitialized` session tracking, `ServeHTTP` (`503` once closed), `Close`, `SessionCount`,
      `WithPrincipal`/`PrincipalFromContext`/`TokenPrincipal`, `writeJSONError`, `jsonText`,
      `requireService`. `mcp.NewStreamableHTTPHandler` is used verbatim from the official SDK.
- [x] T014 `internal/mcpserver/resources.go`: `registerResources` (the static
      `sofa://workers/capacity` resource plus 3 `ResourceTemplate`s) and `sofaURIPath` manual
      `url.PathUnescape`; topology projection with a node-by-node 256 KiB budget truncation, the
      interleaved timeline at 256 KiB, and the artifact egress ladder in exactly this order:
      declared `SizeBytes`/`Stat` → `> 16 MiB` returns `size_limit` **before** any `Get`, HTML →
      `html_preview_only`, directory → first 200 sorted `tree/`-stripped entries, single file →
      64 KiB cap plus `redact.New(secrets).Scrub`, binary → `binary`.
- [x] T015 `internal/mcpserver/tools_read.go`: `registerReadTools` with exactly the 7 read-only tools,
      every one carrying `ReadOnlyHint` + `IdempotentHint`; `clampLimit` (50 default / 200 max for
      list tools) and the `tail_lines` 100-default / 200-max echo for `query_node_logs`; per-line
      4096-byte log clamping plus secret scrubbing; `list_vars` always emitting `value` (`null` when
      `sensitive = true`); `list_decisions` forcing `PENDING` and `ExcludeWidgets`; and
      `decisionDeeplink` producing `/runs/{run_id}?node={node}&decision={card}`.

## Phase 4 — GREEN (`internal/server` mount and port)

- [x] T016 `internal/server/mcp_port.go`: the 10 `MCP*` methods delegating to the same helpers the
      REST handlers use (`maskedOutputValue`, `sanitizeMCPCards`, `buildNodeHCL`,
      `toMCPDecisionView`, `degradedWorkerCapacity`, `errMCPBackendUnavailable`).
- [x] T017 `internal/server/handlers.go`: extract `nodeLogTailWindow` out of `writeNodeLogTail` so
      REST and `query_node_logs` share one epoch-window algorithm and one truncation report.
- [x] T018 `internal/server/handlers.go`: extract `decisionQuery` + `buildDecisionViews` out of
      `handleListDecisions` so the REST list and the MCP decision tools cannot drift.
- [x] T019 `internal/server/server.go`: `mcp *mcpserver.Handler` field built in `New` only when
      `cfg.Backend != nil`, the exact-match `/mcp` route, `/mcp` added to `isReservedPublicPrefix`,
      `mcpHandler()` 503 shim, and `closeMCP()` invoked from both `StopPublic` and `Stop`.
- [x] T020 `internal/server/auth.go`: `bearerAuthMiddleware` stamps the authenticated principal
      (truncated token SHA-256 or `DevPrincipal`) onto the request context and never leaks the raw
      token; new `mcpOriginMiddleware` applies `validateSameOriginHeader` to GET, POST **and**
      DELETE rather than reusing the mutating-route `requiresOriginCheck`.
- [x] T021 `go.mod`/`go.sum`: `github.com/modelcontextprotocol/go-sdk v1.8.0` plus the indirect
      `github.com/segmentio/asm v1.2.1` the offline module cache can satisfy.

## Phase 5 — Verify

- [x] T022 `gofmt -l` clean on every touched file.
- [x] T023 `GOFLAGS=-mod=mod GOPROXY=off go vet ./internal/mcpserver/ ./internal/server/ ./cmd/...`
      clean.
- [x] T024 `GOFLAGS=-mod=mod GOPROXY=off go test ./internal/mcpserver/ -count=1` → `ok`.
      `GOFLAGS=-mod=mod GOPROXY=off go test ./internal/server/ -count=1` → `ok` (7.05 s).
- [x] T025 `go run ./scripts/check-go-quality.go`.
- [x] T026 Write `/.sofa/artifacts/summary.md` and tick every task box.

## Phase 6 — QC rework round 1 (one accepted blocker)

- [x] T027 QC-001 RED: `TestMCPResources_ZipArtifactDirectoryHTMLAndSizeGuard` gained two subtests.
      `declared text/html artifact never leaks source` uses `Type = "text/html; charset=utf-8"` with
      a benign `notes.txt`/`notes` filename; `html payload under a benign name never leaks source`
      uses `Type = "file"`, `RelPath = "notes.txt"` and a `payload` entry containing
      `<!doctype html><script>alert('pwned')</script>`. RED (guard temporarily removed):
      `expected: "application/json" actual: "text/plain; charset=utf-8"` plus
      `"<!doctype html><script>alert('pwned')</script>" should not contain "<script"`.
- [x] T028 QC-001 GREEN: new `isHTMLMIMEType` normalizes case, whitespace and `;`-parameters and
      matches `text/html`, `application/xhtml+xml` and `image/svg+xml`. `isHTMLArtifact` now checks
      `art.Type` **first**, keeping the MIME judgement in the same pre-`Stat`/pre-`Get` position as
      the extension checks (so the oversized path still performs zero content access).
      `readArtifactFile` additionally rejects a payload whose extension-derived type or
      `http.DetectContentType` result is an HTML MIME type, and the four duplicated omission
      renderings collapsed into `artifactOmissionResult`.
- [x] T029 QC-001 evidence: the declared-MIME subtest also asserts `BlobStore.Get` was never called
      (`f.store.totalOpened()` unchanged), the response is `application/json`, the
      `/runs/{run_id}?node={node_addr}` deeplink is present, and neither `<script` nor `alert(`
      appears.
- [x] T030 Re-verify: `gofmt -l`, `go vet ./internal/mcpserver/`,
      `go test ./internal/mcpserver/ -count=3 -race`, `go test ./internal/server/ -count=1`,
      `go run ./scripts/check-go-quality.go`.

## Phase 7 — QC rework round 2 (eight accepted blockers)

- [x] T031 QC-002 `MCP-PRINCIPAL-USES-RAW-TOKEN`: `mcpserver.TokenPrincipal` now derives
      `"token:" + hex(sha256(token))[:16]` itself, so no caller can bind raw credential bytes.
      RED: `TestMCPPrincipal_TokenDigestNeverRawCredential` failed against the truncating
      implementation (`principal == "token:"+token[:16]`); GREEN after the digest. The test asserts
      the exact token principal, the exact `DevPrincipal` in tokenless mode, and that neither the
      raw token nor any 16-byte prefix of it appears in the recorded session metadata.
- [x] T032 QC-003 `MCP-SESSION-LIFETIME`: the registry moved from the `InitializedHandler` callback
      to the HTTP boundary — `ServeHTTP` captures the `Mcp-Session-Id` response header of the
      `initialize` response, refreshes `lastSeen` per request, drops the entry on a successful
      `DELETE` (using the request header), reaps idle entries via `Config.SessionTimeout`, and keeps
      a per-request `context.CancelFunc` so `Close()` aborts in-flight SSE `GET` streams.
      RED: `TestMCPSessionLifecycle_HandshakeDeleteShutdownAndStream` — the pre-notification
      `SessionCount()` was `0`, DELETE left the entry behind, and the open stream survived `Close()`.
      GREEN after the boundary registry.
- [x] T033 QC-004 `MCP-ARTIFACT-ARCHIVE-BOUNDS`: `artifactPayload` now requires a readable
      `payload` entry (invalid archive or missing entry → `errArtifactPayloadUnreadable` →
      `omit("unreadable")`), decompression is bounded with `io.LimitReader(rc, 65536+1)`, the
      truncation guard is `len(text) > 65536` with `clampRuneCut(text, 65536-len(marker))`, the HTML
      extension set applies to `RelPath` **and** `Name`, and an unestablished size fails closed
      (`size_unknown`, or `ResourceNotFoundError` for `blob.ErrNotFound`) instead of falling through
      to `Get`. RED proven with five independent mutations (16 MiB inflate limit, `>=` guard,
      raw-blob fallback on a missing payload, Name arm removed, `Stat` branch disabled), each
      producing a distinct failure; GREEN after restore.
- [x] T034 QC-005 `MCP-RESPONSE-BYTE-CAPS`: topology budgets the **serialized envelope**
      (`budget = 256 KiB - len(envelope measured with Truncated:true)`) and re-measures after
      shedding trailing nodes; `capText`/`clampLogLine` reserve `len(marker)` from the budget and cut
      on a UTF-8 rune boundary (`<= limit` including the marker); the empty-payload timeline path is
      subject to the same accounting. RED proven by three mutations (marker outside the budget,
      per-node-only topology budget, shedding loop disabled) — `262181 > 262144` on the timeline,
      `262162 > 262144` on the single-near-limit topology node; GREEN after restore.
- [x] T035 QC-006 `MCP-REQUIRED-PROJECTIONS-DROPPED`: `getNodeOut` serializes
      `NodeProjection.WorkerConfig` and `MCPNodeDetail` fills the static plan-level
      `resolveStaticWorkerConfig` fallback for undispatched nodes; `cardOut` serializes the
      `DecisionContextSnapshot` as `snapshot` while still never emitting `widget_html`.
      RED over a real MCP client: `worker_config` and `snapshot` were absent.
- [x] T036 QC-007 `MCP-DUPLICATES-HCL-EXPORT`: the duplicated `buildNodeHCL` in `mcp_port.go` is
      deleted; `projectNodeHCL` + `nodeHCLFailure` + `writeNodeHCLFailure` now serve both
      `handleNodeHCL` and `MCPNodeDetail`. RED: a table test driving the REST `GET .../hcl` and the
      MCP `sofa_get_node(include_hcl)` against the same fixtures saw divergent diagnostics/content.
      GREEN: identical diagnostics and content, REST status codes unchanged.
- [x] T037 QC-008 `REST-DECISION-LIST-SWALLOWS-ERROR`: `handleListDecisions` handles the
      `buildDecisionViews` error in both modes (run-scoped → `decodeRunBackendError`, unscoped →
      `writeJSONError(w, 500, ...)`). RED: `TestListDecisionsSurfacesUnscopedListRunsFailure` saw
      `200 {"decisions": []}` / `200 {"count": 0}` where a `500` was required. GREEN after the fix.
- [x] T038 QC-009 `MCP-CONTRACT-ASSERTIONS-MISSING`: the fixtures became real-transport,
      request-aware probes — `trackedStore` counts `Stat` and `Get` (`totalOpened`, `openedKeys`),
      `mcpFakeBackend` logs every `ListRuns`/`ListDecisions` request, `stubWorkerLister` returns a
      positive capacity snapshot, and the log fixture grew to 250 records. Assertions now cover the
      newest 200 records in order (zero `checkpoint` records), `[redacted]` survival, the exact
      `4096`-byte clamp, the epoch shard key at the store boundary, exact `65536`/`65537` artifact
      boundaries, invalid/missing-payload archives, Name-only `.htm`/`.xhtml`/`.svg` with zero
      `Get`+`Stat`, size-unknown fail-closed, topology/timeline envelope ceilings including markers,
      `PENDING` pushdown at the backend boundary, and a live SSE `GET` stream that terminates on
      `StopPublic` with `MCPSessionCount() == 0` and a subsequent `503`.
- [x] T039 Re-verify: `gofmt -l internal/`, `go vet ./internal/mcpserver/ ./internal/server/`,
      `go test ./internal/mcpserver/ ./internal/server/ -count=3 -race`,
      `go run ./scripts/check-go-quality.go`.
### Phase 8 — QC round 3 (negotiation round 2 rework)

- [x] T040 QC-010 `MCP-RESOURCE-REQUEST-URI` (C4): `sofaURIPath` now splits `url.URL.EscapedPath()`
      and `url.PathUnescape`s each segment exactly once, and `Contents[0].URI` — plus the
      `ResourceNotFoundError` payload — is the request URI threaded down from
      `readRunResource`/`readNodeResource`, with `resourceForRun`/`resourceTimelineURI` deleted.
      RED: `TestSOFAURIPathDecodesEachSegmentExactlyOnce` (5 cases) and
      `TestMCPResources_RequestURIEchoAndEscapedNodeAddress` (`worker%2Fdeep%25node%20alpha`) failed
      against `parsed.Path`. GREEN after the fix.
- [x] T041 QC-004 `MCP-ARTIFACT-ARCHIVE-BOUNDS` (C5): the HTML gate (`isHTMLArtifact`: declared MIME
      **or** the `.html`/`.htm`/`.xhtml`/`.svg` set on `RelPath` *and* `Name`) runs before size
      resolution, so a declared-HTML artifact performs zero `Stat` and zero `Get` even with
      `SizeBytes == 0`; a missing `payload` entry, an invalid archive and an unknown size are
      fail-closed (`unreadable` / `not_found` / `size_unknown`). RED: moving the gate below the size
      gate made `TestMCPResources_HTMLGatePrecedesSizeResolution` fail with
      `expected: 0 / actual: 1` ("a declared HTML artifact must not be Stat-ed").
- [x] T042 QC-005 `MCP-RESPONSE-BYTE-CAPS` (C5/C8): when shedding topology nodes is not enough, the
      free-form metadata (`namespace`, then `run_id`, then `status`) is clipped with `clampRuneCut`
      against the remaining 256 KiB budget and `truncated: true` is kept, so a metadata-only
      envelope can no longer exceed the ceiling. RED: disabling the clamp yielded
      `"307306" is not less than or equal to "262144"` in
      `TestMCPResources_TopologyMetadataEnvelopeBound`.
- [x] T043 QC-012 `MCP-ARTIFACT-TEXT-FINAL-BOUNDS` (C5): the bounded lookahead is validated with
      `utf8.Valid(trimSeveredRune(sample))`, so a valid payload cut mid-rune is text while malformed
      bytes are still `binary`; the sample is scrubbed **before** the emitting cap, truncation is
      decided on the source sample length, and the marker is charged inside the budget.
      RED twice: restoring `utf8.Valid(payload)` made the severed-rune case answer `application/json`;
      truncating before scrubbing made the growth case emit `65542` bytes.
- [x] T044 QC-011 `MCP-LOG-TAIL-BUFFERS-SHARDS` (C6): new `internal/server/log_window.go`
      (`tailRecordWindow`) streams shards in 32 KiB chunks and retains only the bound; both the
      explicit-epoch and default MCP log branches and the REST `nodeLogTailWindow` now share it, and
      `recordRing` allocates slots lazily so `tail_lines` can never size an allocation. RED: with
      `io.ReadAll` restored the 33.6 MB shard test allocated 137 MB.
- [x] T045 QC-003 `MCP-SESSION-LIFETIME` (C3): `Handler.Close()` reaches the SDK for records with no
      `*mcp.ServerSession` handle by driving the transport's own `DELETE` path through the wrapped
      `StreamableHTTPHandler` (`terminateSession`, `MCPEndpointPath`), instead of only clearing the
      registry. RED: without the teardown,
      `TestCloseReleasesHandshakeOnlySessionInTransport/Close_releases_the_transport-side_session`
      failed with `expected 404 / actual 204`. GREEN: the transport answers `204` while the session
      is live and `404 session not found` after `Close()`, proving the SDK released it.
- [x] T046 QC-009 residual assertions: the pre-notification shutdown subtest now documents that the
      wrapper's `503` is not the proof and points at the transport-level session test; the artifact
      directory fixture grew `art_dir_big` (250 entries, non-monotonic sizes) and is paired with the
      3-entry `art_dir` case, pinning the first-200 slice, ascending path order, `entry_count`,
      `truncated`, and the exact per-entry `bytes` (and that a small listing is not truncated).
- [x] T047 Re-verify: `gofmt -l internal/`, `go vet ./...`,
      `go test ./internal/mcpserver/ ./internal/server/ -count=3 -race`,
      `go run ./scripts/check-go-quality.go`.

## Phase 9 — QC round 4 (QC-013 `MCP-LOG-RECORD-MEMORY-BOUND`)

- [x] T048 QC-013 (C6): `tailRecordWindow` now bounds *retained record bytes*, not just the shard
      read size. `internal/server/log_window.go` adds `tailWindowMaxRecordBytes` (`64 KiB`, exported
      as `TailWindowMaxRecordBytes`); `appendBounded` truncates each segment to the remaining
      allowance, marks the record clipped and discards the overflow, and `tailRecordWindow` returns
      `(records, total, clipped, err)`. `clipped` is threaded through `tailNodeLogShard`,
      `nodeLogTailWindow` (`truncated := readRecords > len(window) || clipped`), and the explicit
      epoch `MCPNodeLogs` branch (`Truncated: shardRecords > len(lines) || clipped`), so a clipped
      record is reported instead of being silently shortened.
- [x] T049 QC-013 regressions: `TestTailRecordWindowBoundsSingleOversizedRecord` drives one `8 MiB`
      newline-free record, one `8 MiB` newline-terminated record (bounded allocation measured with
      `runtime.MemStats`, prefix-not-tail retention), and a record exactly at the ceiling (kept
      whole, `clipped == false`); the MCP end-to-end subtest seeds an epoch-3 shard holding one
      `8 MiB` record and asserts exactly one line of exactly `4096` bytes ending in `...[clamped]`,
      with `truncated: true`. RED: with the plain `append` restored, the reader tests fail on
      retained length/allocation (`Should be true`) and the MCP subtest fails with
      `expected: bool(true) / actual: <nil>` because the clip was never reported.
- [x] T050 Re-verify: `gofmt -l internal/`, `go vet ./...`,
      `go test ./internal/mcpserver/ ./internal/server/ -count=3 -race`, `go test ./... -count=1`,
      `go run ./scripts/check-go-quality.go`.
