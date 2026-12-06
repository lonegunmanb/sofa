# Contract: `sofa mcp stdio` CLI command & local authoring tools (Slice 120)

Immutable interface for slice `120`. Anything not listed here is an implementation detail.

## 1. Command surface

```
sofa mcp stdio [flags]
```

| Flag | Env | Default | Source |
| :--- | :--- | :--- | :--- |
| `--server` | `SOFA_SERVER_ADDR` | `http://127.0.0.1:8080` | `bindClientFlags` |
| `--token` | `SOFA_API_TOKEN` | empty | `bindClientFlags` |
| `--local-authoring` | — | `false` | new |
| `--workspace-root` | — | `Options.WorkingDir`, else `os.Getwd` | new |

Constraints:

1. **FR1** `stdio` takes no positional arguments (`cobra.NoArgs`). `--server-url` must not exist.
2. **FR2** `--workspace-root` is resolved with `filepath.Abs` + `realPath` and must be an existing
   directory; failure aborts before any frame is read.
3. There is no `--transport` flag: this command is always stdio-to-Streamable-HTTP.

## 2. Stdio framing

- Input: newline-delimited JSON-RPC 2.0 objects on `stdin`. Blank lines are ignored.
- Output: newline-delimited JSON-RPC 2.0 objects on `stdout`, one object per line, compacted.
- `stdout` carries **only** frames (FR10). Every diagnostic — probe failure, remote handshake
  degradation, planner warning — goes to `stderr`.
- A malformed input line yields `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,…}}` and the loop
  continues.
- EOF on `stdin` (or context cancellation) terminates in-flight event streams and exits `0`.

## 3. Transparent mode (no `--local-authoring`)

| Step | Behaviour |
| :--- | :--- |
| startup | One bounded `HEAD <endpoint>` probe. A connection error, or HTTP `404`, aborts startup with the endpoint in the message. |
| `initialize` | Relayed **synchronously**; the response is the client's response, so `Mcp-Session-Id` and `clientInfo` belong to the client. |
| every subsequent request | Forwarded in its own goroutine so concurrent streams coexist. |
| `tools/list` | Relayed unchanged. **No `sofa_local_*` entry may ever appear** (invariant 3). |
| `notifications/*` | Forwarded asynchronously; the body is drained. |
| response `Content-Type: application/json` | One frame relayed unchanged. |
| response `Content-Type: text/event-stream` | Each `data:` payload relayed as its own frame until the server closes the stream. |
| HTTP failure | A parseable JSON-RPC error body is forwarded; otherwise a synthesized `-32000 transport_error` is emitted with the original id. |

`_meta["io.modelcontextprotocol/subscriptionId"]` is never rewritten, so N concurrent
`events/stream` requests preserve their own subscription ids over the one `stdout`.

## 4. Local-authoring mode (`--local-authoring`)

| Step | Behaviour |
| :--- | :--- |
| startup | **No** remote probe. A completely offline machine still initializes. |
| `initialize` | Answered locally: echoes `params.protocolVersion` (default `2025-06-18`), advertises `tools`, the SEP-3415 events extension, and `serverInfo.name = sofa-local-authoring`. The raw `params` are stored for the lazy remote handshake. |
| `notifications/initialized` | Consumed locally; the remote session receives the bridge's own notification instead. |
| `tools/list` | Proxied, then merged with the local descriptors. Remote reachable → all four; remote down → the first three only (`sofa_local_apply` needs a ticket). |
| `tools/call` with `sofa_local_` prefix | Handled locally by the provider. |
| every other request | Forwarded; the first one triggers `ensureRemote`. |
| remote unavailable on an ordinary call | JSON-RPC error naming the endpoint; the stream stays valid (FR4). |

`ensureRemote` is mutex-guarded and idempotent: it replays the stored client `initialize` params with
a bridge-owned id, records `Mcp-Session-Id` and the negotiated protocol version, sends
`notifications/initialized`, and discards server-initiated frames from the handshake response.

## 5. Tool catalog

### 5.1 `sofa_local_init`

```json
{"type":"object","properties":{"dir":{"type":"string"}},"additionalProperties":false}
```

`readOnlyHint: false`. Runs `project.Init` on `dir` (default: workspace root), writing
`<dir>/.sofa/plugins.lock.json`.

Success → `{"ok":true,"dir":…,"state_dir":…,"lock_file":…,"initialized":true}`.
Failure → `isError: true` with `{"ok":false,"dir":…,"error":…}`.

### 5.2 `sofa_local_validate`

```json
{"type":"object","properties":{"dir":{…},"var_files":{"type":"array","items":{"type":"string"}},"vars":{"type":"object"}},"additionalProperties":false}
```

`readOnlyHint: true`. Compiles with the exact `sofa apply` pipeline. **No side effects**: the state
directory is an `os.MkdirTemp` seeded from any existing `plugins.lock.json`, so `<dir>/.sofa` is never
created.

Success → `{"ok":true,"dir":…,"node_count":N,"diagnostics":[]}`.
Config error → `isError: true` with `{"ok":false,"dir":…,"diagnostics":[{"severity","summary","detail","file","line"}]}`.

### 5.3 `sofa_local_plan`

Same arguments plus `out_path` (default `<dir>/plan.sofaplan`, fenced).

Success → `{"ok":true,"plan_path":<absolute>,"plan_sha256":<64 hex>,"node_count":N}`; the archive is
written to `plan_path` and is byte-identical to the one `sofa apply` would upload.

### 5.4 `sofa_local_apply`

```json
{"type":"object","properties":{"target_path":{…},"namespace":{…},"var_files":{…},"vars":{…}},"additionalProperties":false}
```

`readOnlyHint: false`. Advertised only when the remote catalogue loaded.

1. `target_path` (default: workspace root). A directory is compiled to a temporary `.sofaplan`; an
   existing `.sofaplan` file is used as-is. `var_files`/`vars` with a prebuilt file is `-32602`.
2. `remote.CallTool("sofa_mint_plan_upload", {namespace?})` on the bridge's own remote session.
3. `resolveUploadURL` normalizes the returned URL (absolute / root-relative / scheme-less authority —
   see `research.md` R4).
4. `os.Open` + `io.Copy` to that URL with `Content-Type: application/octet-stream`,
   `ContentLength` from `Stat`, and **no** `Authorization` header. The archive is never buffered and
   `POST /api/v1/runs` is never used.

Success → `{"ok":true,"run_id":…,"namespace":…,"status":…}`. The created Run has
`CreatedBy.Kind == "mcp"`, `CreatedBy.ClientName` from the desktop `clientInfo.name`, and
`MCPLineageDepth == 1`.

## 6. Workspace fence

Applies to `dir`, `target_path`, `out_path` and every `var_files` entry.

1. Empty → workspace root (for `dir`/`target_path`); for `out_path`, `<dir>/plan.sofaplan`.
2. Relative values resolve against the workspace root; absolute values are used as given.
3. The deepest existing ancestor is resolved with `filepath.EvalSymlinks` and the non-existent
   remainder re-appended, so a symlinked parent counts.
4. `filepath.Rel(realRoot, realPath)` must not be `..` nor start with `../`, else
   `{"code":-32602,"message":"Invalid params: … escape …"}`.

A refused path is **never** created, read or written.

## 7. Error mapping

| Condition | JSON-RPC |
| :--- | :--- |
| fence violation, malformed arguments, unknown tool, `var_files` with a prebuilt archive | `-32602` |
| malformed input line | `-32700` |
| unexpected internal failure, remote transport failure with no parseable body | `-32603` / `-32000` |
| compile/validate failure | success envelope with `isError: true` and diagnostics |

## 8. Package boundaries

| Rule | Enforcement |
| :--- | :--- |
| `internal/mcpserver` never imports `internal/cli` or `internal/server` | `go list -deps` |
| `internal/cli` may import `internal/mcpserver` | new edge, acyclic |
| No `golden` capability is re-implemented (invariant 2) | `sofa_local_validate`/`plan`/`apply` call `compileDirToSofaplanArchive`, the same function `sofa apply` uses |
| No `sofa_local_*` tool without `--local-authoring` (invariant 3) | `dispatch` only intercepts when `b.localAuthoring`, and `handleToolsList` is the only merge point |
