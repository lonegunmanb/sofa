# Feature Specification: MCP Control-Plane Write Tools & Cross-Scope Sensitive Variable Fence

**Feature Branch**: `117-mcp-control-plane-write-tools`
**Created**: 2026-12-10
**Status**: Implemented
**Input**: Stage 8 blueprint `docs/stage8/117-mcp-control-plane-write-tools.md`; design
`docs/stage8/mcp-and-sep3415-events-design.md` §2.2–§2.4, §3.2; `docs/stage8/README.md`.

## 1. Problem Statement

Slice `116` mounted a read-only MCP surface at `/mcp`. An MCP client can observe a Run but cannot
drive it, so an agent host still has to fall back to raw REST calls with its own token handling and
its own understanding of the control-plane invariants.

Slice `117` adds the **eleven write Tools** that make `/mcp` a complete control plane. Every tool
delegates to the *same* `internal/server` orchestration the REST handlers use (`Server.ForkRun`,
`Server.DivergeNode`, `Server.RespondDecision`, `Backend.PauseRun`, …). The MCP layer therefore never
re-implements plan compilation, variable precedence, sensitive classification, trap routing, or the
opt-in runaway fuses.

Two safety properties are non-negotiable and are enforced at the **JSON-RPC protocol layer**, not as
`CallToolResult{IsError:true}` business text:

- `-32024 Forbidden` — an MCP client may never write, shadow, or delete a variable that is sensitive
  at the `global` or `namespace` tier, and may never override a sensitive key while forking.
- `-32025 ResourceExhausted` — the opt-in `MCPMaxLineageDepth` / `MCPMaxActiveRuns` fuses return a
  structured `data.limit` payload.

## 2. User Stories

### US1 — Drive the run lifecycle from an MCP client

As an MCP client I can mint an upload ticket, pause, resume, delete, rerun a node, and post a board
message, and each call lands on the exact REST code path.

**Acceptance**

- `sofa_mint_plan_upload(namespace?)` returns `{upload_url, run_id, expires_at}` for a 5-minute
  single-use HMAC ticket after `Server.CheckMCPRunQuota(ctx, 1)` passes.
- `sofa_pause_run(run_id, mode)` accepts exactly `"planned"` (default) and `"immediate"`; an unknown
  mode is an `InvalidParams` error, never a silent default.
- `sofa_resume_run(run_id)`, `sofa_delete_run(run_id)`, `sofa_rerun_node(run_id, node_addr)` delegate
  to `Backend.ResumeRun`, `Backend.DeleteRun` and `Backend.RerunNode`.
- `sofa_post_board_message(run_id, node_addr, message, wait_for_confirmation?)` enqueues the message
  with `Source = CallerSource{Kind: "mcp", ClientName: <handshake client name>}`. When the target
  node is `WAITING_HUMAN` with a pending decision card, the tool refuses and the error names
  `sofa_respond_decision` as the required tool.
- `sofa_mint_plan_upload` is the only path that creates a Run from MCP; the ticket redemption route
  continues to reject `multipart/form-data`.

### US2 — Fork and diverge with lineage accounting

As an MCP client I can fork a Run's variables and diverge a node, and the control plane records the
MCP lineage depth so the opt-in fuse can stop runaway agent fan-out.

**Acceptance**

- `sofa_fork_run(run_id, vars?)` always inherits the parent `namespace`, forces
  `persist_scope = ""` and `new_custom = nil`, and never accepts a caller namespace.
- Before any persistence the fork classifies every override through the existing
  `forkVarSensitivity` (Plan schema + compiled snapshot marks + resolved `global`/`namespace`
  sensitivity). If any supplied `vars` key is sensitive, the call fails with `-32024`.
- The new Run records `CreatedBy.Kind == "mcp"`, `CreatedBy.ClientName` from the handshake, and
  `MCPLineageDepth = parent.MCPLineageDepth + 1` after `CheckMCPRunQuota` passes.
- `sofa_diverge_node(run_id, node_addr, override_mode?, hcl_override?, base_mode?)` accepts
  `override_mode ∈ {"merge" (default), "replace"}` and `base_mode ∈ {"base" (default), "work_head"}`
  only — `"original_base"` does not exist. It records the same MCP provenance and depth.
- A tripped lineage or active-run fuse returns JSON-RPC `-32025` with
  `data = {error, limit, max, current}`.
- An HTTP (human) `POST /api/v1/runs/{id}/fork` still resets `MCPLineageDepth` to `0`.

### US3 — Answer every decision card kind through one tool

As an MCP client I answer any of the four card kinds without knowing which Actor owns the card.

**Acceptance**

- `sofa_respond_decision(run_id, card_id, node_addr?, selected_option?, answer_text?, answers?)`
  resolves `node_addr` from the card when omitted, then routes to `RunActor.SubmitTrapDecision` for
  `merge trap_human` / `merge trap_pr_closed` and to `NodeActor.SubmitDecision` for
  `request_decision`, `pause_for_human` and worker `trap_human`.
- Multi-question cards accept a `answers` map keyed by question id; single-option cards accept
  `selected_option`/`answer_text`.
- Re-submitting an already-resolved `card_id` returns a conflict-class error; no SHA argument exists.
- The resolution records `Source = CallerSource{Kind: "mcp", ClientName}` on the persisted card
  answer and conversation entry so the worker prompt is fenced by `115a`.

### US4 — Maintain non-sensitive variables

As an MCP client I can upsert and delete `global`/`namespace` Input Variables, but never a sensitive
one.

**Acceptance**

- `sofa_upsert_vars(scope, namespace?, entries)` and `sofa_delete_var(scope, namespace?, name)` accept
  only `scope ∈ {"global", "namespace"}`; `run` scope is rejected.
- Both tools read the *`global` and target `namespace`* `ListVars` metadata before writing. An entry
  with `sensitive: true`, or a name already sensitive in either tier, returns `-32024`.
- A non-sensitive variable (`log_level`) upserts and deletes normally.

## 3. Functional Requirements

- **FR-001** `internal/mcpserver` MUST expose exactly eleven new Tools in addition to the seven read
  Tools of `116`: `sofa_mint_plan_upload`, `sofa_fork_run`, `sofa_pause_run`, `sofa_resume_run`,
  `sofa_delete_run`, `sofa_rerun_node`, `sofa_diverge_node`, `sofa_post_board_message`,
  `sofa_respond_decision`, `sofa_upsert_vars`, `sofa_delete_var`.
- **FR-002** Write Tools MUST be annotated non-read-only and MUST mark destructive tools
  (`sofa_delete_run`, `sofa_delete_var`) with `DestructiveHint: true`.
- **FR-003** `internal/mcpserver` MUST NOT import `internal/server`; the write operations are added
  to the consumer-owned `Service` port and implemented in `internal/server`.
- **FR-004** `-32024`/`-32025` MUST be emitted as a top-level JSON-RPC `error` object with structured
  `data`, not as `CallToolResult{IsError:true}` text. A receiving middleware plus typed errors
  guarantees this for every tool.
- **FR-005** `CallerSource` MUST be derived from the MCP handshake (`InitializeParams.ClientInfo.Name`)
  and normalized with `session.CallerSource.Normalize()`; human REST callers keep the zero value.
- **FR-006** `Server.ForkRun` and `Server.DivergeNode` MUST be exported methods taking a
  `session.CallerSource` and an explicit `nextLineageDepth`; HTTP handlers pass the zero source and
  depth `0`.
- **FR-007** No `events/*`, `MCPEventJournalActor`, SEP-3415 or IM-gateway (`082`–`093`) type may be
  referenced.
- **FR-008** All tests MUST be written Red → Green → Refactor and the repository quality gate
  `go run ./scripts/check-go-quality.go` MUST pass.

## 4. Key Entities

- **MCPWriteService** — the consumer-owned port extension implemented by `*server.Server`.
- **ProtocolError** — `{Code, Message, Data}` carrier translated into `*jsonrpc.Error`.
- **ForkRunInput / DivergeInput** — caller source + next lineage depth + request body.
- **VarWriteGuard** — the two-tier sensitive metadata check.

## 5. Out of Scope

- Any new event, webhook, subscription or journal type (`118`–`121`).
- Any IM gateway type or design (`082`–`093`, suspended).
- New HCL blocks, new fuse configuration flags, or changes to the REST route set.
