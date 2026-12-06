# Feature Specification: Structured Caller Source Fencing, Lineage Retention & `RunClient.SubmitTrapDecision`

**Feature Branch**: `115a-caller-source-fencing-and-lineage-state`
**Created**: 2026-12-06
**Status**: In Progress (batch of 3 sub-slices)
**Input**: Stage 8 blueprint `docs/stage8/115a-caller-source-fencing-and-lineage-state.md`; design
`docs/stage8/mcp-and-sep3415-events-design.md` §1, §2.3–§2.4; contracts #5 and #6 in
`docs/stage8/README.md`.

## 1. Problem Statement

Stage 8 exposes `sofa` as an asynchronous external device to MCP clients (orchestrator agents,
IDE coding agents, shell pipelines). Those clients can post board messages and answer decision
cards through the same control-plane primitives humans use. Two structural gaps appear:

1. **Trust confusion inside the sandbox.** A board message written by another LLM arrives in the
   worker prompt exactly like an operator's message, so a sandboxed agent may treat automated MCP
   guidance as human authority. Operators also lose provenance in the dashboard because nothing
   records who authored a message.
2. **Derivation heredity.** Nothing records that a Run was produced by an MCP client or how deep
   the MCP fork/diverge chain is, so a default-off runaway fuse cannot be enforced later.

Additionally, the trap-card acknowledgement path is missing a client method, so the future server
layer cannot answer merge-host trap cards through the same client seam as other Run operations.

The slice therefore introduces one structured audit type — `session.CallerSource` — and threads it
through the session prompt assembly, the node actor, and the run actor. The fence is applied **only
when prompt text is assembled for the LLM**; persisted display text stays raw so `GET /messages`
and the dashboard stay clean.

## 2. User Stories

### US1 — Sanitized prompt fencing in session prompt assembly (this sub-slice)

As a worker agent, MCP-authored board guidance must arrive inside an unambiguous
`<mcp_agent_guidance>` fence so I never mistake automated guidance for operator authority.

**Acceptance**

- `session.SanitizeClientName` keeps only `[A-Za-z0-9._-]`, truncates to 64 bytes, and maps an
  empty result to `unknown`.
- `GateController.PreToolUse` renders MCP interjections as
  `<mcp_agent_guidance client="evilscript">…</mcp_agent_guidance>` under a `[Board Interjection]`
  header; human interjections keep the byte-for-byte `[Human Interjection]` header and raw text.
- Pre-turn merging renders `## Latest Board Messages` for an MCP-containing batch and keeps
  `## Latest Human Board Messages` for a human-only batch.
- The `(id) ` prefix and `[WAIT_FOR_CONFIRMATION: …]` marker survive fencing unchanged.

### US2 — Raw-text fidelity contract for the Web UI (node sub-slice)

As an operator, a message I read on the node board must be exactly what was written — no injected
XML, no fence wrappers.

**Acceptance**

- `NodeActor.EnqueueInterjection` persists the caller-supplied sanitized plain text in
  `ConversationEntry.Text`.
- `GET /messages` therefore returns text containing no `<mcp_agent_guidance` substring.
- The interleaved timeline labels MCP entries (`### [MCP: cursor]`) without altering the body.

### US3 — No MCP auto-answer of pending decision cards (node sub-slice)

As an operator, an MCP-only board message must never silently resolve a decision card that is
waiting for a human.

**Acceptance**

- In `WAITING_HUMAN` with a pending `DecisionCard`, an MCP-sourced `EnqueueInterjection` returns
  `ErrInvalidState` and leaves the card intact.
- A human-sourced `EnqueueInterjection` keeps today's auto-answer behaviour.
- An MCP message still increments `PendingUnrepliedHumanCount` so the worker must reply on the
  board via `sofa_post_message`.

### US4 — MCP lineage persistence (run sub-slice)

As the control plane, I must retain `CreatedBy` and `MCPLineageDepth` across state sync so a
default-off runaway fuse can later count MCP-originated active Runs.

**Acceptance**

- `RunSummary`, `StartRunReq` and `GetRunStateResp` carry `CreatedBy session.CallerSource` and
  `MCPLineageDepth uint32`.
- `summaryFromState` reads both fields from `persistedRunState`.
- `OperatorActor.UpsertRun` inherits an existing non-zero `CreatedBy`/`MCPLineageDepth` when a later
  sync presents the zero value, exactly like `PlanSHA256`.
- Human-created Runs persist `0`; MCP-uploaded Runs persist `1`.

### US5 — `RunClient.SubmitTrapDecision` (run sub-slice)

As the server layer, I need one client seam that answers merge-host trap cards for both Dapr and
direct topologies.

**Acceptance**

- `RunClient`, `RunClientStub`, `directRunClient` and `daprRunClient` all expose
  `SubmitTrapDecision(ctx, *SubmitTrapDecisionReq) (*SubmitTrapDecisionResp, error)`.
- The request carries `Source session.CallerSource`.

## 3. Functional Requirements

- **FR-001** `internal/session` MUST define `CallerKind` with `CallerKindHuman = "human"` and
  `CallerKindMCP = "mcp"`.
- **FR-002** `CallerSource` MUST serialize as `{"kind":"mcp","client_name":"cursor"}` and MUST omit
  empty fields.
- **FR-003** `CallerSource{}.EffectiveKind()` MUST return `CallerKindHuman`; only
  `Kind == CallerKindMCP` is MCP.
- **FR-004** `CallerSource.Normalize()` MUST drop `ClientName` for human sources and sanitize it for
  MCP sources.
- **FR-005** `SanitizeClientName` MUST trim, keep only `A-Z a-z 0-9 . - _`, cap at 64 bytes, and
  return `unknown` when nothing survives.
- **FR-006** `HumanInterjection` and `ConversationEntry` MUST gain
  `Source CallerSource `json:"source,omitempty"``.
- **FR-007** `FormatInterjectionForLLM` MUST return the trimmed raw message for human sources and
  the `<mcp_agent_guidance client="…">` block for MCP sources.
- **FR-008** `formatInterjectionsContext` MUST emit `[Board Interjection]` when any item in the
  batch is MCP and `[Human Interjection]` byte-for-byte otherwise.
- **FR-009** `mergePreTurnInterjections` MUST emit `## Latest Board Messages` when the batch
  contains an MCP item and `## Latest Human Board Messages` otherwise.
- **FR-010** `writeConversationEntry` MUST title MCP human messages `[MCP: <client>]` and MCP
  decision replies `[MCP: <client> Decision Reply]`, and MUST NOT wrap `Text` in XML.
- **FR-011** `mergePendingInterjections` MUST copy `item.Source.Normalize()` into every synthesized
  `ConversationEntry` while keeping identity matching, archived skipping and `TimelineSeq`
  allocation unchanged.
- **FR-012** `NodeActor.EnqueueInterjection` MUST persist raw plain text and `req.Source.Normalize()`.
- **FR-013** Node MCP interjections MUST increment `PendingUnrepliedHumanCount`.
- **FR-014** In `WAITING_HUMAN` with a pending card, MCP `EnqueueInterjection` MUST return
  `ErrInvalidState` without consuming the card.
- **FR-015** `formatDecisionInterjection` and `formatMultiQuestionInterjection` MUST wrap MCP
  answers in `<mcp_agent_decision_response card_id="…" client="…">`.
- **FR-016** `buildDecisionSnapshotLocked` MUST include only human-sourced `RecentHumanContext`
  entries.
- **FR-017** `RunSummary`/`StartRunReq`/`GetRunStateResp` MUST carry `CreatedBy` and
  `MCPLineageDepth`; `summaryFromState` MUST populate them; `OperatorActor.UpsertRun` MUST retain
  non-zero existing values.
- **FR-018** `RunClient` (interface, stub, direct, Dapr) MUST expose `SubmitTrapDecision` with a
  `Source session.CallerSource` request field.

## 4. Scope — Files

### In scope (9 production files across the 3 sub-slices)

| Sub-slice | Production files |
|-----------|------------------|
| 115a-1 | `internal/session/diary.go`, `internal/session/gates.go`, `internal/session/runner.go`, `internal/worker/runner/worker_runner.go` |
| 115a-2 | `internal/actor/node/types.go`, `internal/actor/node/actor.go` |
| 115a-3 | `internal/actor/run/types.go`, `internal/actor/run/run_actor.go`, `internal/actor/run/operator_actor.go` |

### In scope tests

`internal/session/gates_test.go`, `internal/worker/runner/export_test.go`,
`internal/worker/runner/runner_test.go`, `internal/actor/node/node_test.go`,
`internal/actor/run/run_actor_test.go`.

### Out of scope

- `internal/server`, `internal/cli`, `internal/mcpserver`, `internal/mcp`, `web/`.
- Upload tickets, MCP fuses and `Backend.SubmitTrapDecision` (slice `115b`).
- Slices `116`–`121`.
- The suspended Stage 7 IM gateway (`082`–`093`).
- `go.mod` / `go.sum` (no new dependency).

## 5. Success Criteria

- SC-001 `go test ./internal/session/ ./internal/worker/runner/ -count=1` passes.
- SC-002 `go test ./... -count=1` passes with existing `session_test.go`,
  `board_conversation_test.go` and `prompt_contract_test.go` untouched and green.
- SC-003 `gofmt -l .` prints nothing and `go vet ./...` is clean.
- SC-004 Historical JSON without `source` still unmarshals into a zero-value `CallerSource` that
  behaves as human.
- SC-005 No persisted `Text` field contains `<mcp_agent_guidance`.
- SC-006 Only the declared files are modified.
