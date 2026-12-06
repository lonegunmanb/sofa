# Research: Slice 116 — MCP transport, Resources and read-only Tools

## R1 — Which SDK, and which transport

`docs/stage8/README.md` contract #1 freezes the official
`github.com/modelcontextprotocol/go-sdk/mcp`. `v1.8.0` is the version already present in the module
cache and it provides:

- `mcp.NewServer(&mcp.Implementation{...}, &mcp.ServerOptions{InitializedHandler, Instructions})`
- `mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server, *mcp.StreamableHTTPOptions)` which
  implements `http.Handler` and serves stateful `GET`/`POST`/`DELETE` on the same path.
- `mcp.AddTool[In, Out]`, `Server.AddResource`, `Server.AddResourceTemplate`.

`StreamableHTTPOptions.Stateless` is rejected for this slice: `StopPublic` must be able to close
live streams, which only exist in stateful mode (`GET /mcp` requires `Mcp-Session-Id`).

## R2 — No import cycle between `server` and `mcpserver`

The blueprint requires `internal/server/server.go` to mount `mcpserver.Handler`, so `server` imports
`mcpserver`. `mcpserver` therefore cannot import `server`. Consequence: `mcpserver` declares a
consumer-owned port:

```go
type Service interface {
	ListRuns(ctx context.Context, q RunListQuery) ([]run.RunSummary, error)
	RunDetail(ctx context.Context, runID string) (RunProjection, error)
	NodeDetail(ctx context.Context, q NodeDetailQuery) (NodeProjection, error)
	NodeLogs(ctx context.Context, q NodeLogsQuery) (NodeLogsPage, error)
	Decisions(ctx context.Context, q DecisionsQuery) ([]DecisionProjection, error)
	DecisionBrief(ctx context.Context, q DecisionBriefQuery) (DecisionProjection, error)
	ListVars(ctx context.Context, q ScopeVarsQuery) ([]config.VarEntryView, error)
	RunVars(ctx context.Context, runID string) ([]config.VarEntryView, error)
	FindArtifact(ctx context.Context, runID, artifactID string) (ArtifactProjection, error)
	SensitiveValues(ctx context.Context, runID string) ([]string, error)
	WorkerCapacity(ctx context.Context) (json.RawMessage, error)
}
```

`*server.Server` satisfies it structurally through exported `MCP*` methods appended to
`internal/server/handlers.go`; no registration and no `server` type is referenced from `mcpserver`.
The test lives in `package mcpserver_test`, so it *may* import `internal/server` and mount the real
public router.

## R3 — Reuse instead of re-implementation

Investigated and reused as-is:

| Need | Existing code |
| :--- | :--- |
| Run projection | `handleGetRun` body (`formatRunOutputs`, `sanitizeSummaryAfterSteps`) |
| Node projection | `handleGetNode` body (worker config, checkpoints, conversation, trap merge) |
| Decision board | `handleListDecisions` body (`buildDecisionTopology`, `priorityFor`, `decideBlastRadius`) |
| Single decision | `lookupDecisionCard` + `decisionTopology.view` |
| Log tail | `writeNodeLogTail` ring window + `hasNodeLogRecordsBefore` |
| Editable HCL | `handleNodeHCL` export pipeline (extracted as `buildNodeHCL`) |
| Worker capacity | `buildWorkersResponse` |
| Sensitive values | `ResolveVarsForPlan` + `collectStringLeaves` |
| Redaction | `redact.New(secrets).Scrub` (placeholder `[redacted]`) |

`config.ListVars` already strips `Sensitive` values actor-side; the MCP tool strips them a second
time (defence in depth) and emits `"value": null` explicitly, because `config.VarEntryView.Value`
is `json:"value,omitempty"` and would otherwise drop the key.

## R4 — Artifact storage shape

`internal/artifact/service.go` `Publish` always writes one ZIP per declared artifact, including
`type == "file"`:

```go
blobKey := fmt.Sprintf("runs/%s/artifacts/%s.zip", runID, id)
meta, err := s.packAndPut(ctx, root, blobKey, entries)
```

and directory entries are stored under a `tree/` prefix (`extractArtifactPreviewContent` maps the
`entry` query onto `"tree/" + rel`). Therefore:

- the resource always opens `zip.NewReader(bytes.NewReader(download))`;
- `type == "directory"` lists stored names (which already carry `tree/`);
- `type == "file"` reads the first entry.

`artifact.DefaultMaxSingleFileBytes` is `32 MiB`, i.e. *larger* than the MCP ceiling, so the 16 MiB
check must be explicit and must happen before `BlobStore.Get`.

## R5 — Content-size probing without a download

`PublishedArtifact.SizeBytes` is written from `BlobStore.Put` metadata, so it is authoritative for
every artifact this run published. It is `0` only for a legacy/hand-built artifact, in which case
`BlobStore.Stat` supplies the size without reading content. Both paths precede any `Get`.

## R6 — Log records and `event_kind`

Node logs are NDJSON archives at `daemon.NodeLogBlobKey(run, node, epoch)`, one JSON object per line
with a `kind` field (`internal/worker/daemon/daemon.go:293`). `event_kind` therefore filters on the
decoded `kind`, case-insensitively, while returning the original line text (so `[redacted]` from the
write-side redactor is preserved byte-for-byte).

## R7 — Session close semantics

`mcp.ServerSession.Close()` triggers the transport's `onClose`, which deletes the session from
`StreamableHTTPHandler.sessions`; a later request carrying that `Mcp-Session-Id` is answered
`404 session not found` (`streamable.go:564`). This is exactly the observable behaviour required from
`StopPublic`, so tracking sessions from `InitializedHandler` is sufficient and no SDK fork is needed.

## R8 — `Origin` coverage

`requiresOriginCheck` only covers the mutating `/api/v1` methods plus `GET /api/v1/ws`. MCP uses
`GET` (standalone SSE), `POST` (JSON-RPC) and `DELETE` (session teardown), so a dedicated
`mcpOriginMiddleware` calls `validateSameOriginHeader` unconditionally and reuses the existing
`Origin: null` / cross-site rejection text.

## R9 — Test strategy

- Real `blob.LocalStore` over `t.TempDir()` and real `archive/zip` fixtures (no mocks of storage).
- Real `httptest.NewServer(srv.PublicHandler())` for auth/origin/SPA isolation.
- Real MCP client (`mcp.NewClient` + `StreamableClientTransport`) for Resources and Tools, so the
  JSON-RPC envelope, schema generation and content marshalling are all exercised.
- A `server.Backend` fake with 22 methods (most returning "not implemented") because
  `internal/server`'s own `memBackend` lives in `package server_test` and is not importable.
