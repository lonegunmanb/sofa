# Implementation Plan: CLI `sofa mcp stdio` Bridge & `--local-authoring`

**Feature Branch**: `120-cli-mcp-stdio-bridge-and-local-authoring`
**Input**: `spec.md`, `docs/stage8/120-cli-mcp-stdio-bridge-and-local-authoring.md`

## 1. Architecture Decision

The bridge is a **frame-level JSON-RPC proxy**, not an `mcp.Server`. Slice `118` implements
`events/list`, `events/poll` and `events/stream` outside the SDK method table
(`Handler.handleEventsRequest`), and slice `119` adds `events/subscribe`/`events/unsubscribe`. A
re-registered SDK server could not forward those methods, and re-declaring the 18 tools in the bridge
would duplicate the whole catalog. Forwarding raw frames keeps the surface 1:1 and future-proof.

Data path:

```
IDE agent ── stdio JSON lines ──> StdioBridge ── POST /mcp (JSON or SSE) ──> sofa server
                     ^                  │
                     └── NDJSON frames ─┘   (single mutex-guarded stdout writer)
```

- One goroutine reads `stdin` line by line. `initialize` is handled synchronously so the
  `Mcp-Session-Id` is known before any follow-up frame; every other request is forwarded in its own
  goroutine, so two `events/stream` POSTs can both stay open and interleave on one stdout.
- Response bodies are dispatched by media type: `application/json` is relayed as one frame,
  `text/event-stream` is parsed (`data:` payloads) and each event is relayed as one frame. This is
  what preserves `_meta["io.modelcontextprotocol/subscriptionId"]`: the server already put it in the
  frame, and the bridge never rewrites it.
- Transport failures synthesize a JSON-RPC error carrying the original id; the stream stays valid.

`--local-authoring` adds a second interception layer:

- `initialize` is answered locally (after a best-effort remote handshake that reuses the client's
  params verbatim, so `clientInfo.name` reaches the remote session). A failed remote handshake is
  non-fatal.
- `tools/list` is proxied, then merged with the local descriptors (all four when the remote answered,
  the first three when it did not).
- `tools/call` is intercepted only for the `sofa_local_` prefix; everything else is forwarded.
- `sofa_local_apply` receives a `RemoteCaller` view of the bridge so it can invoke
  `sofa_mint_plan_upload` on the same remote session without a second handshake.

## 2. Package Layout

| File | Change | Responsibility |
| :--- | :--- | :--- |
| `internal/mcpserver/stdio_bridge.go` | Create | `StdioBridge`, transport pump, SSE relay, `LocalToolProvider`/`RemoteCaller` ports, session and stdout serialization |
| `internal/cli/mcp_cmd.go` | Create | `sofa mcp stdio`, `--local-authoring`, `--workspace-root`, path fence and the four local tools |
| `internal/cli/command.go` | Modify | Mount `newMCPCommand(opts)` |
| `internal/cli/apply_cmd.go` | Refactor | Extract `compileDirToSofaplanArchive` returning `{path, sha256, nodes}` so `sofa_local_plan`/`sofa_local_apply` reuse it byte-for-byte |
| `internal/cli/mcp_cmd_test.go` | Create | The two mandated end-to-end tests |

Import direction stays acyclic: `internal/cli` newly imports `internal/mcpserver`, and
`internal/mcpserver` never imports `internal/cli` or `internal/server`.

## 3. Bridge Design

### 3.1 Types

```go
type LocalTool struct {
    Name, Title, Description string
    InputSchema map[string]any
    ReadOnly    bool
}

type LocalToolResult struct {
    Payload any   // becomes the MCP structuredContent/tool result payload
    IsError bool  // becomes the MCP `isError` flag
}

type RemoteCaller interface {
    CallTool(ctx context.Context, name string, args map[string]any) (json.RawMessage, error)
}

type LocalToolProvider interface {
    LocalTools() []LocalTool
    CallLocalTool(ctx context.Context, name string, args json.RawMessage, remote RemoteCaller) (LocalToolResult, error)
}

// InvalidParamsError marks a failure that must surface as JSON-RPC -32602.
func NewInvalidParamsError(format string, args ...any) *InvalidParamsError

type StdioBridgeConfig struct {
    Endpoint       string        // http(s)://host/mcp
    Token          string
    HTTPClient     *http.Client
    In             io.Reader
    Out            io.Writer
    Err            io.Writer
    LocalAuthoring bool
    Provider       LocalToolProvider
}

func NewStdioBridge(cfg StdioBridgeConfig) (*StdioBridge, error)
func (b *StdioBridge) Run(ctx context.Context) error
func (b *StdioBridge) CallTool(ctx context.Context, name string, args map[string]any) (json.RawMessage, error)
```

`CallTool` also makes `*StdioBridge` satisfy `RemoteCaller`, which is how `sofa_local_apply`
re-enters the same remote session to mint its upload ticket.

### 3.2 Remote session lifecycle

1. `probeRemote` (non-local mode only): a bounded `HEAD /mcp`; a connection error or `404` fails
   startup with the endpoint in the message.
2. `ensureRemote(ctx)`: idempotent, mutex-guarded. POSTs the captured `initialize` frame with a
   bridge-owned id (`"sofa-bridge-<n>"`), reads the result, stores `Mcp-Session-Id`, forwards
   `notifications/initialized`, and records that server-initiated notifications from that response
   are relayed.
3. Every forwarded request calls `ensureRemote` first; in non-local mode this is already done by the
   forwarded `initialize`, so it is a no-op.

### 3.3 Frame dispatch

```
initialize             → synchronous (or local synthesis when local-authoring)
notifications/*        → forwarded asynchronously, body drained
tools/list (local)     → proxy + merge local descriptors
tools/call (local)     → provider call
anything else          → forward asynchronously
```

`forward` posts `Content-Type: application/json` plus `Accept: application/json, text/event-stream`,
`Authorization: Bearer <token>` and the captured session id. It then:

- relays a JSON body unchanged,
- relays each SSE `data:` payload as its own newline-delimited frame,
- on HTTP error, forwards a JSON-RPC error body when it parses, otherwise synthesizes
  `-32000 transport_error`.

### 3.4 stdout purity

`writeFrame` compacts the payload with `json.Compact`, verifies `json.Valid`, appends `\n` and writes
under `outMu`. Nothing else writes to `Out`. Planner warnings and probe errors go to `Err`.

## 4. Local Authoring Design (`internal/cli/mcp_cmd.go`)

### 4.1 Path fence

```go
func (l *localAuthoringTools) fencePath(raw string) (string, error)    // generic fence
func (l *localAuthoringTools) fenceDir(raw string) (string, error)     // default root, must be a dir
func (l *localAuthoringTools) fenceOutPath(raw, dir string) (string, error) // default <dir>/plan.sofaplan
func realPath(path string) string
```

1. `filepath.Abs(filepath.Join(workspaceRoot, raw))` when relative.
2. Resolve the deepest existing ancestor with `filepath.EvalSymlinks`, re-append the non-existent
   remainder.
3. `filepath.Rel(realRoot, realPath)`; reject `..` or `../*`. The root itself is resolved the same
   way once at construction.

This rejects both `..` traversal and a symlinked directory that points outside the root, including a
symlink whose target does not exist yet (the parent is what resolves).

### 4.2 Tools

- `sofa_local_init(dir?)`: fence `dir` (default root), then `project.Init(ctx, dir, dir/.sofa, …)`
  with the CLI's `Fetch`/`ReleaseFetcher`/`AttestationVerifier`/`LookupEnv` injections.
- `sofa_local_validate(dir?, var_files?, vars?)`: fence inputs, then reuse
  `compileDirToSofaplanArchive` (same pipeline as `sofa apply`), discarding the archive. Returns
  `{ok, diagnostics, node_count}`.
- `sofa_local_plan(dir?, out_path?, var_files?, vars?)`: same compile, then copy the archive to
  `out_path` (default `<dir>/plan.sofaplan`). Returns `{plan_path, plan_sha256, node_count}`.
- `sofa_local_apply(target_path?, namespace?, var_files?, vars?)`:
  1. If `target_path` is a directory, compile to a temp `.sofaplan`; else fence and use the file.
  2. `remote.CallTool(ctx, "sofa_mint_plan_upload", {"namespace": ns})`.
  3. `os.Open` + `http.NewRequest` + `io.Copy` to `upload_url` (`application/octet-stream`,
     `ContentLength` from `Stat`). No Authorization header: the ticket is the authority.
  4. Decode `{run_id, namespace, status}` and return it.

Variable bindings are built from `vars` (sorted by name) and `var_files` (fenced), so the compile is
deterministic and no caller path escapes.

### 4.3 Error mapping

- Path fence violation → JSON-RPC `-32602` via `mcpserver.NewInvalidParamsError`, which the bridge
  recognizes with `errors.As` and never wraps in an `isError` tool result.
- Compile/validate failure → tool result `{isError: true}` carrying the diagnostics text, preserving
  the full `hcl.Diagnostics` list so the IDE can render positions.
- Remote unavailable during apply/mint → JSON-RPC `-32000` with a message naming `/mcp`.

## 5. Test Strategy (Red → Green → Refactor)

### T1 — `TestCLIMCPStdio_RemoteBridgePreservesClientNameAndStreamsEvents`

Fake `mcpserver.Service` + real `mcpserver.Handler` on `httptest`. Drive `cli.Run` through in-memory
pipes:

1. `initialize` with `clientInfo.name = "claude-code"` → response.
2. `tools/list` → assert no `sofa_local_` name.
3. `tools/call sofa_post_board_message` → fake records `Caller.ClientName == "claude-code"`.
4. Two `events/stream` requests → collect `notifications/events/active` frames and assert each
   carries its own `subscriptionId`; assert every stdout line is valid JSON.
5. Also assert the local-authoring run keeps stdout JSON-only, so planner/golden diagnostics can
   only reach stderr.

### T2 — `TestCLIMCPStdio_LocalAuthoringOfflineValidatePlanTicketApplyAndSymlinkGuard`

1. Reserve a loopback port, close it (connection refused = "no server"), start the bridge with
   `--local-authoring`.
2. `initialize` succeeds locally; `tools/list` returns exactly `sofa_local_init/validate/plan`.
3. `sofa_local_validate` and `sofa_local_plan` succeed on a bare `.sofa.hcl` directory with no `.sofa`,
   and leave no `<dir>/.sofa` behind (side-effect-free compilation).
4. `sofa_local_init` then creates `<dir>/.sofa/plugins.lock.json`.
5. Create `workspace/escape -> outside-temp-dir` and assert `sofa_local_plan` is refused with
   `-32602`; assert `out_path: "../escaped.sofaplan"` is refused too and never written.
6. Start the real `server.Server` (fake `Backend`, local `BlobStore`) on the reserved port, call
   `sofa_local_apply`, and assert the fake `StartRun` observed `CreatedBy.Kind == "mcp"` and
   `MCPLineageDepth == 1`, and that the response carries the pre-allocated `run_id`.

RED is the compile failure of the new test against missing `mcpserver.NewStdioBridge` and the missing
`mcp` command; GREEN is the production files; REFACTOR extracts the shared archive compiler and the
frame writer.

## 6. Verification

- `gofmt -l internal/cli internal/mcpserver`
- `go vet ./...`
- `go test ./internal/cli ./internal/mcpserver -count=1`
- `go run ./scripts/check-go-quality.go`

## 7. Risks & Mitigations

| Risk | Mitigation |
| :--- | :--- |
| SSE frame splitting corrupts stdout | `json.Compact` + `json.Valid` gate every write; drop non-JSON payloads |
| Concurrent stream writes interleave bytes | single mutex-guarded writer, whole-frame writes |
| Lazy remote init races with the first forwarded request | `ensureRemote` is mutex-guarded and idempotent |
| `..`/symlink escape | `EvalSymlinks` on the nearest existing ancestor + `filepath.Rel` containment |
| Whole-archive memory spike | `os.Open` + `io.Copy` with `ContentLength` from `Stat` |
| Bridge drift from the 18-tool catalog | catalog is never re-declared; frames are forwarded |
