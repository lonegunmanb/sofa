# Tasks: CLI `sofa mcp stdio` Bridge & `--local-authoring` (Slice 120)

**Feature Branch**: `120-cli-mcp-stdio-bridge-and-local-authoring`
**Input**: `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/cli-mcp-stdio.md`,
`quickstart.md`, `docs/stage8/120-cli-mcp-stdio-bridge-and-local-authoring.md`

Every story lists its **failing test first** (Red), then the implementation that makes it pass
(Green), then the refactor that keeps it green. All tasks are complete.

---

## Phase 1 — RED: the two mandated tests fail to compile

- [x] **T1.1 (Red)** Author `internal/cli/mcp_cmd_test.go` (`package cli_test`) with the exact names
      from the blueprint:
      `TestCLIMCPStdio_RemoteBridgePreservesClientNameAndStreamsEvents` and
      `TestCLIMCPStdio_LocalAuthoringOfflineValidatePlanTicketApplyAndSymlinkGuard`.
      Confirmed RED: `undefined: mcpserver.NewStdioBridge`, `undefined: mcpserver.LocalTool`,
      `unknown command "mcp" for "sofa"`.
- [x] **T1.2 (Red)** Add the pipe harness the tests need: `syncBuffer` (line-oriented stdout sink with
      a mutex, `lines()` drops a trailing partial line), `stdioSession` (`send`, `awaitFrame`,
      `awaitResponse`, idempotent `close` → child exit code), `newStdioServer(t, backend, publicAddr)`,
      `stdioFakeBackend` (`StartRun` log + board messages), `jsonID`/`toolNames`/`structuredContent`/
      `subscriptionID` helpers, and the `localAuthoringPlan` HCL fixture (no `api_key_ref`, so the
      control-plane preflight admits the archive).
- [x] **T1.3 (Red)** Run `go test ./internal/cli/ -run TestCLIMCPStdio`. Confirmed both RED at the
      compile stage.

## Phase 2 — GREEN: bridge transport (`internal/mcpserver/stdio_bridge.go`)

- [x] **T2.1 (Green)** Define the ports: `LocalTool{Name,Title,Description,InputSchema,ReadOnly}`,
      `LocalToolResult{Payload,IsError}`, `RemoteCaller`, `LocalToolProvider`, and
      `InvalidParamsError`/`NewInvalidParamsError` for the `-32602` mapping. `LocalToolResult` (not a
      bare `any`) is what lets a compile failure return `isError: true` **with** diagnostics while a
      fence violation stays a transport error.
- [x] **T2.2 (Green)** `NewStdioBridge`/`StdioBridgeConfig` validate the endpoint is an absolute
      `http(s)` URL, require `In`/`Out`, and require a `Provider` when `LocalAuthoring` is set. The
      default `HTTPClient` deliberately sets `Transport` only — never `Timeout` — so long-lived
      `events/stream` responses are not severed (`research.md` R2).
- [x] **T2.3 (Green)** `Run` pumps `stdin` line by line with an unbounded `readBridgeLine` (a
      `tools/list` response exceeds a default `bufio.Scanner` buffer), ignores blank lines, answers a
      malformed line with `-32700` without dying, and on EOF cancels the run context (which is what
      ends streams the client never closed), drains diagnostics, and waits for forwarders with a 2s
      bound.
- [x] **T2.4 (Green)** `dispatch`: `initialize` → `handleInitialize`; in local-authoring mode
      `notifications/initialized` is consumed, `tools/list` → `handleToolsList`, and
      `tools/call` whose `params.name` has the `sofa_local_` prefix → `handleLocalToolCall`; a frame
      with no `method` is forwarded (client→server response); everything else is forwarded in its own
      goroutine so several streams multiplex over one stdout.
- [x] **T2.5 (Green)** `handleInitialize`: transparent mode relays the frame synchronously so the
      server-issued `Mcp-Session-Id` and the real `clientInfo` belong to the client; local-authoring
      mode synthesizes the handshake locally (echoing `params.protocolVersion`, advertising `tools`
      plus the SEP-3415 events extension, `serverInfo.name = sofa-local-authoring`) and stores the raw
      `params` for the lazy remote handshake.
- [x] **T2.6 (Green)** `handleToolsList` merges the proxied catalogue with the provider descriptors and
      hides `sofa_local_apply` while the remote is unreachable — that tool cannot work without a
      ticket. This is the only merge point, so invariant 3 holds structurally.
- [x] **T2.7 (Green)** `handleLocalToolCall` runs the provider in a goroutine (a compile or upload must
      not block the reader) and maps the outcome: `InvalidParamsError` → `-32602`, `context.Canceled` →
      `-32603`, anything else → `isError: true` with the message. `writeToolResult` emits
      `content` + `structuredContent` + `isError`.
- [x] **T2.8 (Green)** `probe` (transparent mode only) issues a bounded `HEAD` and fails startup with
      the endpoint in the message on a connection error or `404`.
- [x] **T2.9 (Green)** `ensureRemote` is mutex-guarded and idempotent: it replays the stored client
      `initialize` with a bridge-owned id (`sofa-bridge-N`), records `Mcp-Session-Id` and the
      negotiated protocol version, sends `notifications/initialized`, and discards server-initiated
      frames from the handshake response. `CallTool` (the `RemoteCaller` implementation) and
      `callRemote` both go through it.
- [x] **T2.10 (Green)** `relay`/`relayStream`: `application/json` is compacted and written as one frame;
      `text/event-stream` is scanned and each `data:` payload becomes its own frame; the body is
      bounded by `maxRelayBodyBytes`; a non-2xx body is forwarded verbatim when it parses as JSON-RPC,
      otherwise a `-32000 transport_error` is synthesized with the original id.
- [x] **T2.11 (Green)** `writeFrame` is the **only** writer of `Out`: `json.Compact`, a `json.Valid`
      gate, one `\n`, all under `outMu`. Diagnostics go through a buffered channel to `Err`, so a slow
      stderr consumer can never block protocol forwarding (FR10).

## Phase 3 — GREEN: CLI command and local tools (`internal/cli/mcp_cmd.go`)

- [x] **T3.1 (Green)** `newMCPCommand` + `newMCPStdioCommand`: `Use: "stdio"`, `Args: cobra.NoArgs`,
      `bindClientFlags(&cf)` for `--server`/`SOFA_SERVER_ADDR` and `--token`/`SOFA_API_TOKEN` (no
      competing `--server-url` — invariant 1), plus `--local-authoring` and `--workspace-root`.
- [x] **T3.2 (Green)** Wire `newMCPCommand(opts)` into the root command in `internal/cli/command.go`.
- [x] **T3.3 (Green)** `newLocalAuthoringTools` resolves the root with `filepath.Abs` + `realPath`,
      requires an existing directory, defaults `opts.WorkingDir` to it, and defaults `stderr` to
      `io.Discard` so a nil writer can never reach `os.Stdout`.
- [x] **T3.4 (Green)** `realPath` resolves the **deepest existing ancestor** with `filepath.EvalSymlinks`
      and re-appends the non-existent remainder, then `fencePath` compares with
      `filepath.Rel(realRoot, realPath)` and rejects `..` / `../*` with
      `mcpserver.NewInvalidParamsError`. This one predicate covers `..` traversal, a symlinked
      directory escaping the root, and a not-yet-existing `out_path` under a symlinked parent
      (`research.md` R6).
- [x] **T3.5 (Green)** `fenceDir` (default root), `fenceOutPath` (default `<dir>/plan.sofaplan`) and
      per-entry `var_files` fencing; a missing or directory `var_files` entry is `-32602`.
- [x] **T3.6 (Green)** `bindings` builds `[]varBinding` in `sofa plan -var/-var-file` order — all
      `var_files` first, then `vars` sorted by name so an explicit literal wins — with
      `literalVariableValue` passing strings through unquoted and JSON-encoding everything else.
- [x] **T3.7 (Green)** `sofa_local_init` fences `dir` and calls `project.Init` with the CLI's
      `Fetch`/`ReleaseFetcher`/`AttestationVerifier`/`LookupEnv`, returning
      `{ok, dir, state_dir, lock_file, initialized}`.
- [x] **T3.8 (Green)** `sofa_local_validate` and `sofa_local_plan` call
      `compileDirToSofaplanArchive` — the same function `sofa apply` uses — and therefore never
      re-implement `golden` syntax/type validation, variable `validation`, `dynamic`/`for_each`, or DAG
      cycle detection (invariant 2). `plan` copies the archive to the fenced `out_path` and returns
      `{plan_path, plan_sha256, node_count}`; `validate` discards it and returns `{ok, node_count,
      diagnostics}`.
- [x] **T3.9 (Green)** `sofa_local_apply` compiles a directory to a temporary archive (or uses the given
      `.sofaplan`), refuses `var_files`/`vars` alongside a prebuilt file, mints via
      `remote.CallTool("sofa_mint_plan_upload", {namespace?})`, resolves the returned URL, and streams
      with `uploadPlan`. Returns `{ok, run_id, namespace, status}`.
- [x] **T3.10 (Green)** `uploadPlan` uses `os.Open` + `Stat`-derived `ContentLength` + `io.Copy` with
      `application/octet-stream` and **no** `Authorization` header. The archive is never buffered and
      `POST /api/v1/runs` is never called.
- [x] **T3.11 (Green)** `diagnosticsFromError` decomposes the compile error (including
      `hcl.Diagnostics`) into `{severity, summary, detail, file, line}` so the IDE can render positions;
      a config failure is `isError: true`, not a transport error.

## Phase 4 — RED→GREEN defect: `upload_url` shape

- [x] **T4.1 (Red)** `TestCLIMCPStdio_LocalAuthoringOfflineValidatePlanTicketApplyAndSymlinkGuard`
      first failed with `401 Unauthorized` (the harness was not passing `--token`), then with
      `parse "127.0.0.1:PORT/api/v1/…": first path segment in URL cannot contain colon`.
- [x] **T4.2 (Green)** Root-caused: `sofa server` publishes `PublicAddr` as a bare `host:port`, so
      `planUploadTicketURL` emits a scheme-less `host:port/path`. Added `resolveUploadURL`, which
      accepts an absolute `http(s)` URL, a root-relative `/api/v1/...` path (resolved against
      `--server`), and the authority form (parsed as `//host:port/path` with the base scheme borrowed).
      Fixed as a production defect, not by weakening the test (`research.md` R4).
- [x] **T4.3 (Green)** `newStdioServer(t, backend, addr)` now takes the advertised `publicAddr`
      explicitly and the test passes the bare `host:port`, exactly like a real `sofa server`, so the
      scheme-less branch is exercised by CI rather than by accident.

## Phase 5 — REFACTOR

- [x] **T5.1 (Refactor)** Extract `compiledSofaplanArchive{Path,SHA256,NodeCount,cleanup}` + idempotent
      nil-safe `Close()`, `compileDirToSofaplanArchive` and `hashFileSHA256` out of
      `internal/cli/apply_cmd.go`; `compileDirToSofaplanBytes` becomes a thin wrapper, so `sofa apply`
      behaviour is byte-for-byte unchanged while the local tools can hash and stream from disk.
- [x] **T5.2 (Refactor)** Extract `realPath` so the fence and the workspace-root resolution share one
      symlink-resolution implementation.
- [x] **T5.3 (Refactor)** Drop the duplicated `soha_local_*` typo in the command `Long` text; all four
      names are the `localTool*` constants, which the bridge matches with a single
      `sofa_local_` prefix check.
- [x] **T5.4 (Refactor)** Remove the unused `net/http` import and a shadowing `session` local in the
      test, and assert `NodeAddr`/`InterjectionStatusPending` (the real field names) so the fake
      backend compiles against the current actor types.

## Phase 6 — Verification

- [x] **T6.1** `gofmt -l internal/cli internal/mcpserver` → clean.
- [x] **T6.2** `go build ./...` → exit 0.
- [x] **T6.3** `go vet ./internal/cli/` → clean.
- [x] **T6.4** `go test ./internal/cli/ -count=1 -run TestCLIMCPStdio` → `ok`.
- [x] **T6.5** `go test ./internal/cli/ ./internal/mcpserver/ -count=1` → both `ok`.
- [x] **T6.6** `go run ./scripts/check-go-quality.go` → passes.
- [x] **T6.7** `go list -deps ./internal/mcpserver | grep internal/cli` → empty (`research.md` R7).
- [x] **T6.8** Confirm the new code, tests and spec artifacts touch only CLI and MCP control-plane
      surfaces, with no IM gateway coupling.

## Phase 7 — Blueprint invariants re-checked

- [x] **T7.1** Invariant 1: the only connection flags are `bindClientFlags`' `--server`/`--token`; no
      `--server-url` exists.
- [x] **T7.2** Invariant 2: `sofa_local_validate`/`plan`/`apply` call `compileDirToSofaplanArchive`;
      no `golden` capability is re-implemented.
- [x] **T7.3** Invariant 3: without `--local-authoring`, `dispatch` never intercepts `tools/call` and
      `handleToolsList` never runs, so no `sofa_local_*` tool can be listed — asserted in test 1.
- [x] **T7.4** Blueprint §1.3 (`stdout` purity) is asserted in **both** tests: every stdout line must
      unmarshal as a JSON-RPC 2.0 frame.
