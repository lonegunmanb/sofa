# Data Model: CLI `sofa mcp stdio` Bridge & `--local-authoring` (Slice 120)

All types below are in-process Go structs. Slice `120` adds **no** persisted schema, no new actor
state and no new blob layout; the only durable artefacts it produces are the existing
`<dir>/.sofa/plugins.lock.json`, an on-disk `.sofaplan` archive, and a Run created by the existing
ticket redemption path.

## 1. `mcpserver.LocalTool`

Descriptor merged into the proxied `tools/list`.

| Field | Type | Notes |
| :--- | :--- | :--- |
| `Name` | `string` | Must start with `sofa_local_`; intercepted in `tools/call` |
| `Title` | `string` | Human label shown by the IDE |
| `Description` | `string` | Model-facing guidance |
| `InputSchema` | `map[string]any` | JSON Schema object, `type: object` |
| `ReadOnly` | `bool` | `annotations.readOnlyHint`; `true` for init/validate/plan |

Invariants: a descriptor is only ever produced in `--local-authoring` mode; `sofa_local_apply`
additionally requires the remote catalogue to have loaded (i.e. a reachable `/mcp`).

## 2. `mcpserver.LocalToolResult`

| Field | Type | Notes |
| :--- | :--- | :--- |
| `Payload` | `any` | JSON-serializable `structuredContent` |
| `IsError` | `bool` | Maps to MCP `isError` |

Invariants: a compile/validation failure is `IsError: true` **with** diagnostics in `Payload`, so the
model can read it. Only fence violations and unknown-tool calls become transport-level JSON-RPC
errors.

## 3. `mcpserver.RemoteCaller` (port)

```go
CallTool(ctx context.Context, name string, args map[string]any) (json.RawMessage, error)
```

Implemented by `*mcpserver.StdioBridge`. It is the only way a local tool re-enters the remote session,
which is what keeps `sofa_local_apply` on the single ticket path.

## 4. `mcpserver.LocalToolProvider` (port)

```go
LocalTools() []LocalTool
CallLocalTool(ctx context.Context, name string, args json.RawMessage, remote RemoteCaller) (LocalToolResult, error)
```

Implemented by `*cli.localAuthoringTools`. Declared in `mcpserver` so the dependency arrow stays
`cli → mcpserver`.

## 5. `mcpserver.InvalidParamsError`

| Field | Type | Notes |
| :--- | :--- | :--- |
| `Message` | `string` | Rendered into the JSON-RPC `-32602` message |

Bridge behaviour: `errors.As` matches it and emits `{"code": -32602, "message": …}` instead of a tool
result. Used exclusively by the workspace fence and by malformed-argument detection.

## 6. `mcpserver.StdioBridgeConfig`

| Field | Type | Default |
| :--- | :--- | :--- |
| `Endpoint` | `string` | required; `<server>/mcp` |
| `Token` | `string` | optional bearer |
| `HTTPClient` | `*http.Client` | `&http.Client{Transport: http.DefaultTransport}` (no `Timeout`, so streams survive) |
| `In` / `Out` / `Err` | `io.Reader` / `io.Writer` / `io.Writer` | required / required / `io.Discard` |
| `LocalAuthoring` | `bool` | `false` |
| `Provider` | `LocalToolProvider` | required when `LocalAuthoring`, else ignored |

## 7. `mcpserver.StdioBridge` — runtime state

| Field | Purpose |
| :--- | :--- |
| `endpoint`, `authHeader`, `client`, `in`, `out`, `errOut` | immutable config |
| `outMu` | serializes whole-frame writes; the only writer of `Out` |
| `sessionMu`, `sessionID`, `protocolVersion`, `initResult`, `initParams`, `initialized` | remote session bookkeeping for `ensureRemote` |
| `initFrame` | the client's own `initialize` frame, replayed verbatim for the lazy handshake |
| `bridgeSeq` | monotonic counter for bridge-owned JSON-RPC ids (`sofa-bridge-N`) |
| `forwarders sync.WaitGroup` | shutdown barrier so no goroutine writes after `Run` returns |
| `stopOnce`, `stop` | cancels in-flight relays on EOF |

Lifecycle: `Run` reads lines until EOF or `ctx` cancellation, then `drainNotifications`,
`waitForwarders`, and returns. A line that is not a JSON object is answered with `-32700` and never
kills the loop.

## 8. Local authoring argument envelope (`cli.localAuthoringArgs`)

| JSON field | Type | Tools | Fence |
| :--- | :--- | :--- | :--- |
| `dir` | `string` | init, validate, plan | `fenceDir` (default: workspace root) |
| `target_path` | `string` | apply | `fenceDir` (default: workspace root) |
| `out_path` | `string` | plan | `fenceOutPath` (default: `<dir>/plan.sofaplan`) |
| `namespace` | `string` | apply | passed to `sofa_mint_plan_upload` |
| `var_files` | `[]string` | validate, plan, apply(dir) | `fencePath` each; must exist and not be a dir |
| `vars` | `map[string]any` | validate, plan, apply(dir) | literal values; sorted by name |

Binding order mirrors `sofa plan -var/-var-file`: **all `var_files` first**, then `vars` sorted by
name, so an explicit literal always wins. Strings are passed unquoted (HCL expression), everything
else is JSON-encoded.

## 9. Fence result

| Field | Type | Notes |
| :--- | :--- | :--- |
| resolved path | `string` | absolute, symlink-free |

Legality: `rel, err := filepath.Rel(realRoot, realPath(abs))`; legal iff `err == nil` and `rel` is
neither `..` nor prefixed with `../`. Root itself is legal. Failure → `InvalidParamsError`.

## 10. `cli.compiledSofaplanArchive`

| Field | Type | Notes |
| :--- | :--- | :--- |
| `Path` | `string` | `.sofaplan` inside an `os.MkdirTemp` directory |
| `SHA256` | `string` | hex digest of `Path` |
| `NodeCount` | `int` | compiled DAG size, shared by validate and plan |
| `cleanup` | `func()` | set to `nil` after the first `Close()` |

Invariants: `Close()` is idempotent and nil-safe; callers must `defer archive.Close()`; the archive is
never read into memory by `sofa_local_apply`.

## 11. Tool payloads

`sofa_local_init` →

```json
{"ok": true, "dir": "…", "state_dir": "…/.sofa", "lock_file": "…/.sofa/plugins.lock.json", "initialized": true}
```

`sofa_local_validate` → `{"ok": true, "dir": "…", "node_count": 6, "diagnostics": []}` or
`{"ok": false, "dir": "…", "diagnostics": [{"severity": "error", "summary": "…", "detail": "…", "file": "…", "line": 3}]}`

`sofa_local_plan` → `{"ok": true, "plan_path": "…", "plan_sha256": "<64 hex>", "node_count": 6}`

`sofa_local_apply` → `{"ok": true, "run_id": "<pre-allocated>", "namespace": "default", "status": "…"}`

## 12. Run side effects (unchanged schema, asserted here)

A successful `sofa_local_apply` produces exactly one `StartRun` with:

| Field | Value |
| :--- | :--- |
| `CreatedBy.Kind` | `session.CallerKindMCP` (`"mcp"`) |
| `CreatedBy.ClientName` | the desktop client's `clientInfo.name` |
| `MCPLineageDepth` | `1` |

No `POST /api/v1/runs` call, no multipart body, and no `envs`/`secrets` on the ticket route.
