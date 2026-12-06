# Feature Specification: CLI `sofa mcp stdio` Bridge & `--local-authoring` Local Offline Authoring

**Feature Branch**: `120-cli-mcp-stdio-bridge-and-local-authoring`
**Created**: 2026-12-06
**Status**: Implemented
**Input**: Stage 8 blueprint `docs/stage8/120-cli-mcp-stdio-bridge-and-local-authoring.md`; design
`docs/stage8/mcp-and-sep3415-events-design.md` §1.2, §3.3; `docs/stage8/README.md`.

## 1. Problem Statement

Slice `116`–`119` made `sofa server` a complete MCP Streamable HTTP control plane at `/mcp`
(Resources, 18 Tools, `SEP-3415` events). A desktop IDE coding agent cannot speak Streamable HTTP
directly: it launches a child process and speaks newline-delimited JSON-RPC over `stdin`/`stdout`.
Without a bridge the agent must implement the whole HTTP transport, session handshake, bearer auth,
`Mcp-Session-Id` bookkeeping and SSE frame reassembly itself.

A second gap is authoring. The control plane deliberately never compiles a bare `.sofa.hcl`
directory — only a self-contained `.sofaplan` archive is accepted. An IDE agent editing a local
workspace therefore cannot validate or plan what it just wrote, and cannot upload it without
re-implementing `golden` evaluation, module fetch, plugin-lock seeding and archive packaging.

Slice `120` closes both gaps with one CLI entry point:

- `sofa mcp stdio` is a **transparent bidirectional bridge** between the local stdio transport and
  the remote `/mcp` endpoint. Every resource, tool and `SEP-3415` frame crosses unchanged, including
  `_meta["io.modelcontextprotocol/subscriptionId"]` for multiple concurrent event streams multiplexed
  over one `stdout`.
- `--local-authoring` opts into four **local-only** tools (`sofa_local_init`,
  `sofa_local_validate`, `sofa_local_plan`, `sofa_local_apply`) that reuse the existing
  `internal/planner`/`internal/plan` pipeline. Every caller-supplied path is fenced by
  `filepath.EvalSymlinks` to the `--workspace-root`, and the only upload path is the zero-state
  single-use ticket from slice `115b`/`117`.

## 2. User Stories

### US1 — Desktop IDE agent drives the control plane over stdio

As a desktop IDE agent I can launch `sofa mcp stdio --server <url> --token <token>` and use every
remote resource, tool and event stream exactly as if I spoke Streamable HTTP.

**Acceptance**

- The command reuses `bindClientFlags`: `--server` / `SOFA_SERVER_ADDR` (default
  `http://127.0.0.1:8080`) and `--token` / `SOFA_API_TOKEN`. There is no competing `--server-url`.
- Without `--local-authoring`, startup fails immediately when the remote `/mcp` endpoint is
  unreachable. `tools/list` contains exactly the remote 18 tools and never a `sofa_local_*` tool.
- The local `initialize` `params.clientInfo.name` reaches the remote session unchanged, so an
  MCP-authored board message is persisted with `Source.ClientName == "claude-code"`.
- Two concurrent `events/stream` requests keep their own
  `_meta["io.modelcontextprotocol/subscriptionId"]` frames while sharing one `stdout`; every
  `stdout` line is a complete, valid JSON-RPC JSON document.

### US2 — Offline authoring without an initialized `.sofa`

As an IDE agent I can validate and plan a bare `.sofa.hcl` directory on a machine where
`sofa init` was never run and no server is reachable.

**Acceptance**

- `sofa_local_validate(dir?, var_files?, vars?)` returns structured diagnostics from `golden`
  syntax/type evaluation, variable `validation` and DAG cycle detection.
- `sofa_local_plan(dir?, out_path?, var_files?, vars?)` writes a self-contained `.sofaplan` archive
  and returns `{plan_path, plan_sha256, node_count}`.
- When `<dir>/.sofa` is absent both tools build a throwaway `os.MkdirTemp` state directory seeded
  with any existing `plugins.lock.json`; nothing is written into the workspace except the requested
  archive.
- No remote connection is attempted for these three tools; the bridge still completes a local
  `initialize` when `/mcp` is down.

### US3 — Local apply through the single-use upload ticket

As an IDE agent I can apply a local directory or `.sofaplan` without a multipart REST call, and the
run is recorded as MCP-authored.

**Acceptance**

- `sofa_local_apply(target_path?, namespace?, var_files?, vars?)` compiles a directory to a temporary
  `.sofaplan`, calls `sofa_mint_plan_upload` over the bridge's remote MCP session, then streams the
  archive with `os.Open` + `io.Copy` to the returned `upload_url`.
- The archive is never read fully into memory and `POST /api/v1/runs` is never called.
- The created Run carries `CreatedBy.Kind == "mcp"` and `MCPLineageDepth == 1` (the server-side
  ticket redemption semantics), and the tool returns `{run_id, namespace, status}`.

### US4 — Workspace symlink fence and stdout purity

As an operator I can trust that a local-authoring agent cannot read or write outside the workspace,
and that the bridge never corrupts the JSON-RPC stream.

**Acceptance**

- `dir`, `target_path`, `out_path` and every `var_files` entry are normalized with `filepath.Abs` and
  `filepath.EvalSymlinks` (for a not-yet-existing target, its nearest existing parent is resolved)
  and rejected unless the real path is inside `--workspace-root`. `..` traversal and symlinked
  directories that escape the root are refused with JSON-RPC `-32602 Invalid params`.
- Every planner/compile helper invoked by a local tool writes diagnostics to `io.Discard` or the
  bridge's `stderr`; `stdout` carries protocol frames only.

## 3. Functional Requirements

- **FR1** `sofa mcp` mounts a first-class `stdio` subcommand; no positional arguments.
- **FR2** `--workspace-root` defaults to the CLI working directory (`Options.WorkingDir`, else
  `os.Getwd`).
- **FR3** `--local-authoring` is the only switch that registers `sofa_local_*`; absent, the tool
  catalog is exactly the remote catalog.
- **FR4** In local-authoring mode, a remote outage during `initialize` degrades to a locally
  synthesized handshake; remote tools and `sofa_local_apply` then fail on demand with a JSON-RPC
  error, never a crash or a polluted stream.
- **FR5** Remote `initialize` uses the client's own `params` verbatim, preserving `clientInfo` and
  protocol version; `notifications/initialized` is forwarded once per remote session.
- **FR6** `tools/list` in local-authoring mode merges the remote catalog with the local descriptors:
  all four when the remote is reachable, the first three (`init`, `validate`, `plan`) when offline.
- **FR7** `sofa_local_init` reuses `internal/project.Init` and writes `<dir>/.sofa/plugins.lock.json`.
- **FR8** `sofa_local_validate`/`sofa_local_plan` reuse `internal/config` + `internal/planner` and
  never re-implement `golden` meta-attributes, variables or DAG traversal.
- **FR9** `sofa_local_apply` resolves the upload URL from `sofa_mint_plan_upload` at call time and
  never persists it.
- **FR10** Diagnostics and warnings go to the bridge's `stderr`; `stdout` frames are serialized by a
  single writer guarded by a mutex.

## 4. Key Entities

- **Bridge session**: remote `Mcp-Session-Id`, captured `initialize` response, pending request map and
  one stdout writer.
- **Local tool descriptor**: name, title, description, JSON input schema and read-only hint.
- **Path fence result**: resolved absolute real path inside `--workspace-root` or an error.
- **Compiled archive**: temporary `.sofaplan` path, SHA-256, node count.
- **Mint envelope**: `{upload_url, run_id, expires_at}` returned by `sofa_mint_plan_upload`.
- **Apply envelope**: `{run_id, namespace, status}` returned to the caller.

## 5. Out of Scope

- Remote compilation of a bare `.sofa.hcl` directory (still forbidden by the architecture contract).
- Multipart uploads, `envs`/`secrets` injection on the ticket route, or any alternate submit path.
- Multi-level RBAC / OAuth (first release reuses `SOFA_API_TOKEN` and `--dev` loopback).
- Any IM gateway integration; this slice is a CLI/MCP feature only.

## 6. Success Criteria

- `go run ./scripts/check-go-quality.go` passes (gofmt, `go vet ./...`, `go test ./... -count=1`).
- `TestCLIMCPStdio_RemoteBridgePreservesClientNameAndStreamsEvents` passes.
- `TestCLIMCPStdio_LocalAuthoringOfflineValidatePlanTicketApplyAndSymlinkGuard` passes.
- No `sofa_local_*` tool is ever listed without `--local-authoring`.
