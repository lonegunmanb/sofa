# Research: CLI `sofa mcp stdio` Bridge & `--local-authoring` (Slice 120)

## R1 — Can the bridge be built on `mcp.StdioTransport`?

The blueprint names `mcp.StdioTransport`, so this was investigated first against
`github.com/modelcontextprotocol/go-sdk@v1.8.0` and the server we actually ship.

- `mcp.NewServer` + `mcp.StdioTransport` gives a *fresh* SDK server whose method table is whatever the
  bridge registers. It cannot forward a method it does not implement.
- Slice `118` deliberately serves `events/list`, `events/poll` and `events/stream` **before** the SDK
  (`Handler.handleEventsRequest`), and slice `119` adds `events/subscribe` / `events/unsubscribe`.
  Those four methods are not in the SDK method table, so a re-registered server would answer
  `-32601 method not found`.
- The remote catalog is 18 tools plus 4 resources. Re-declaring them locally means a second copy of
  every schema that will silently drift from `tools_read.go` / `tools_write.go`.
- `_meta["io.modelcontextprotocol/subscriptionId"]` is produced by the server. An SDK client transport
  re-encodes the envelope, so byte-for-byte preservation would have to be re-tested on every SDK bump.

**Decision**: `StdioBridge` is a **frame-level JSON-RPC proxy**. It reuses `mcp.StdioTransport`'s
framing (newline-delimited JSON on `stdin`/`stdout`, exactly the wire format the SDK transport uses)
but forwards frames to `/mcp` over Streamable HTTP itself. This is what makes invariant 3
("no `sofa_local_*` without the flag") and the `clientInfo.name` passthrough trivially true: the
`initialize` frame the client wrote is the frame the server sees. Deviation recorded in `plan.md` §1.

## R2 — How are the 18 tools and the SSE streams reachable over one `stdout`?

`internal/server/mcp_support.go` mounts the SDK handler on `/mcp`. Responses are
`application/json` for ordinary requests and `text/event-stream` for `events/stream`. The bridge must
therefore dispatch on the response `Content-Type`:

- `application/json` → compact and relay one frame.
- `text/event-stream` → scan `data:` lines and relay each payload as its own frame, so the stream
  stays open until the server closes it.

`events/stream` derives its subscription id from the **request id** (`subscriptionIDFor`), so two
concurrent streams must use distinct JSON-RPC ids. The tests open two streams with ids `101` and `102`
and assert each `notifications/events/active` frame carries its own
`_meta["io.modelcontextprotocol/subscriptionId"]`.

`heartbeatMs` is clamped server-side to `[5000, 30000]`, so the bridge must not impose an HTTP client
timeout; `StdioBridgeConfig.HTTPClient` is used with `Transport` only and no `Timeout`.

## R3 — Where does the remote session id live?

The SDK Streamable HTTP transport returns `Mcp-Session-Id` on the `initialize` response and requires it
on every later request. Because the bridge forwards the client's own `initialize`, it captures the id
from the *client's* response rather than minting its own session.

In `--local-authoring` mode `initialize` is answered locally, so no `Mcp-Session-Id` exists yet. The
first request that actually needs the remote calls `ensureRemote`, which:

1. replays the stored client `initialize` params with a bridge-owned id (`sofa-bridge-N`),
2. stores `Mcp-Session-Id` and the negotiated protocol version,
3. sends `notifications/initialized`,
4. drops any server-initiated notification frames from that handshake response (the client never asked
   for them).

`ensureRemote` is mutex-guarded and idempotent, so the two `tools/call` and `sofa_mint_plan_upload`
paths can race it safely.

## R4 — What is the real shape of `upload_url`?

`internal/server/mcp_support.go` builds it with `planUploadTicketURL`, which emits a **relative** path
`/api/v1/mcp/plan-upload/<token>` when `PublicAddr` is empty, but `host:port/api/v1/...` — **no scheme**
— when `sofa server --public-addr host:port` is set. That is how `sofa server` is normally started.

A naive `url.Parse` + `client.Post` therefore fails with
`parse "127.0.0.1:PORT/api/...": first path segment in URL cannot contain colon`. This was observed as
a real RED failure in `TestCLIMCPStdio_LocalAuthoringOfflineValidatePlanTicketApplyAndSymlinkGuard`
before the fix.

`resolveUploadURL` accepts all three shapes:

| Shape | Handling |
| :--- | :--- |
| `http://…` / `https://…` | returned unchanged |
| `/api/v1/...` | resolved against `--server` |
| `host:port/path` | parsed as `//host:port/path`, scheme borrowed from `--server` |

The result is still never persisted, keeping FR9 satisfied.

## R5 — How are local compiles kept side-effect free and inside the workspace?

`internal/cli/apply_cmd.go` already implements the only correct local compile: it creates a temp state
dir, seeds an existing `plugins.lock.json`, runs `project.Init`, then `config.LoadDirectoryContext` +
`planner` + `plan` packaging. Re-implementing any of that would violate `AGENTS.md` §5.

**Decision**: slice the temp-dir handling out of `compileDirToSofaplanBytes` into
`compileDirToSofaplanArchive`, which returns `{Path, SHA256, NodeCount}` plus a `Close()` that removes
the temp dir. `sofa apply` keeps its existing byte-slice behaviour as a thin wrapper; the three local
tools reuse the archive form so `sofa_local_apply` can `os.Open` + `io.Copy` straight from disk.

Consequence for `sofa_local_validate` / `sofa_local_plan`: because the compile always happens in
`os.MkdirTemp`, `<dir>/.sofa` is never created as a side effect. That is strictly stronger than the
blueprint's "if `<dir>/.sofa` exists, open it", and it is asserted in the test
(`os.Stat(<dir>/.sofa)` must be `os.ErrNotExist` after validate and plan).

## R6 — Which fence implementation actually blocks symlink escapes?

`filepath.EvalSymlinks` fails on a non-existent path, but `out_path` is usually a file that does not
exist yet. `realPath` therefore resolves the **deepest existing ancestor** and re-appends the
non-existent remainder, so a symlinked parent is still resolved. Containment is then checked with
`filepath.Rel(realRoot, realPath)` and rejected when the result is `..` or starts with `../`.

This blocks the three attacks the blueprint names in one predicate: `..` traversal, a symlinked
directory pointing outside the root, and a symlinked directory whose target does not exist yet.

## R7 — Is `internal/cli` → `internal/mcpserver` acyclic?

Yes. `internal/server` imports `internal/mcpserver`; `internal/cli` imports `internal/server`
(indirectly via nothing) — checked with
`go list -deps`. `internal/mcpserver` imports neither `internal/cli` nor `internal/server`, so the new
`internal/cli/mcp_cmd.go` → `internal/mcpserver` edge introduces no cycle. The ports
(`LocalToolProvider`, `RemoteCaller`) are declared in `mcpserver` and implemented in `cli`, which is the
consumer-owns-the-interface convention the constitution requires.

## R8 — Ticket redemption ordering

`sofa_mint_plan_upload` (slice `115b`/`117`) pre-allocates the `run_id` and returns
`{upload_url, run_id, expires_at}`. Redemption `POST`s the archive, and the server then runs
`PreflightCheck` → `BlobStore.Put` → `StartRun` with
`CreatedBy = {Kind: session.CallerKindMCP, ClientName: claims.ClientName}` and `MCPLineageDepth: 1`.

The test asserts exactly that on the fake backend's `StartRun` log, which proves the run is
MCP-authored and not `POST /api/v1/runs`-authored. `claims.ClientName` comes from the bridge's reused
`initialize` params, so this assertion simultaneously proves R3.
