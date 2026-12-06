# Tasks: MCP Control-Plane Write Tools & Cross-Scope Sensitive Variable Fence

**Feature Branch**: `117-mcp-control-plane-write-tools`
**Input**: `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/mcp-write-tools.md`,
`docs/stage8/117-mcp-control-plane-write-tools.md`

Every story lists its **failing test first** (Red), then the implementation that makes it pass
(Green), then the refactor that keeps it green. All tasks are complete.

---

## Phase 1 — Port contract and protocol error carriers (US1–US4 foundation)

- [x] **T1.1 (Red)** Add `internal/mcpserver/types.go` `Service` methods for the eleven write tools
      plus `CallerIdentity`, `MintUploadQuery/Result`, `ForkRunQuery/Result`, `RunLifecycleQuery/Result`,
      `RerunNodeQuery/Result`, `DivergeNodeQuery/Result`, `BoardMessageQuery/Result`,
      `RespondDecisionQuery`, `DecisionResolutionView`, `VarWriteEntry`, `UpsertVarsQuery`,
      `DeleteVarQuery`, `VarsWriteResult`. Extending the interface breaks every existing `Service`
      implementation, which is the compile-level RED for the whole slice.
- [x] **T1.2 (Red)** Author `internal/mcpserver/mcpserver_write_test.go` (`package mcpserver_test`) with a
      `writeFakeService` that records calls. Confirmed RED: `undefined: writeFakeService`,
      `mcpserver.CodeForbidden`, `mcpserver.NewForbiddenError`, … .
- [x] **T1.3 (Green)** Add `internal/mcpserver/errors.go`: `CodeForbidden = -32024`,
      `CodeResourceExhausted = -32025`, `ProtocolError{Code, Message, Data}`, `NewForbiddenError`,
      `NewForbiddenScopeError`, `NewFuseError`, `toJSONRPCError`, `protocolErrorMiddleware`.
- [x] **T1.4 (Green)** Register `server.AddReceivingMiddleware(protocolErrorMiddleware)` in
      `internal/mcpserver/server.go` so a `*ProtocolError` escaping any future handler still becomes a
      top-level JSON-RPC error.

## Phase 2 — Eleven tool registrations (US1–US4)

- [x] **T2.1 (Red)** `TestMCPWriteTools_ProtocolSurface` asserts the catalog is exactly 7 read-only +
      11 writable tools, that no write tool claims `ReadOnlyHint`, that `sofa_delete_run` /
      `sofa_delete_var` claim `DestructiveHint`, and that every input schema sets
      `additionalProperties: false` and requires its identifiers.
- [x] **T2.2 (Green)** Add `internal/mcpserver/tools_write.go`: `registerWriteTools`, the eleven
      `Tool*` name constants, `writeAnnotations`/`idempotentAnnotations`/`openWorldAnnotations`/
      `destructiveAnnotations`, `invalidParams` (a `*jsonrpc.Error` so schema refusals never degrade
      into `IsError` text), `callerIdentity`, `requiredID`, `encodeVariableOverrides`,
      `writableVarScope`, and the eleven handlers. Input structs avoid `json.RawMessage` /
      `*cty.Value` so `mcp.AddTool` schema inference cannot panic.
- [x] **T2.3 (Green)** Call `registerWriteTools(server, h)` and extend the server `Instructions` in
      `internal/mcpserver/server.go`.
- [x] **T2.4 (Refactor)** Update `internal/mcpserver/mcpserver_read_test.go` so the tool-list test
      splits read-only from writable instead of asserting "exactly 7".

## Phase 3 — Server port: orchestration reuse (US1–US4)

- [x] **T3.1 (Red)** `TestMCPWriteTools_LifecycleToolsDelegateAllEleven` drives all eleven tools and
      asserts the fake service received the exact forced arguments (namespace never accepted by
      `sofa_fork_run`, `scope` never `run` for vars).
- [x] **T3.2 (Green)** Extract `Server.ForkRun(ctx, ForkRunInput) (*ForkRunOutcome, *apiError)` from
      `handleForkRun` in `internal/server/vars_handlers.go`, and
      `Server.DivergeNode(ctx, DivergeInput) (*run.DivergeRunResponse, *apiError)` from
      `handleDivergeRun` in `internal/server/diverge_handlers.go`. Both take
      `Caller session.CallerSource` and `NextLineageDepth`; the HTTP wrappers pass the zero source and
      depth `0`.
- [x] **T3.3 (Green)** Add `apiError{Status, Payload, Cause}` plus `runBackendAPIError` /
      `varsBackendAPIError` in `internal/server/handlers.go`.
- [x] **T3.4 (Green)** Add `internal/server/mcp_write_port.go` implementing the eleven `MCP*` methods
      and the `mcpWriteError` mapping (`*MCPQuotaExceededError` → `NewFuseError`,
      `*sensitiveVarScopeError` → `NewForbiddenScopeError`, `*sensitiveVarWriteError` →
      `NewForbiddenError`).

## Phase 4 — Cross-scope sensitive fence and runaway fuse (US2, US4)

- [x] **T4.1 (Red)** `TestMCPWriteTools_ForbiddenAndFuseAreTopLevelJSONRPCErrors` (protocol level) and
      `TestMCPWriteTools_CrossScopeSensitiveVarsRejectedWithJSONRPC32024` (server level) assert that a
      sensitive override, a cross-scope shadow, a sensitive delete and a `sensitive: true` write each
      produce a **top-level** JSON-RPC `-32024`, that the secret survives a refused delete, and that
      an ordinary variable still round-trips.
- [x] **T4.2 (Green)** `sensitiveVarScopes` reads `ListVars` for the `global` **and** target
      `namespace` tiers (global wins on a tie) and refuses before any write; `forkVarSensitivity`
      classifies every override through the Plan schema, the compiled snapshot marks and
      `resolved.SensitiveNames`.
- [x] **T4.3 (Red)** `TestMCPWriteTools_LineageAndActiveRunFuseReturnsJSONRPC32025` sets
      `MCPMaxLineageDepth: 2`, chains two MCP diverges (depth 1, depth 2), and asserts the third
      returns `-32025` with `data = {limit: "mcp_lineage_depth", max: 2, current: 3}`.
- [x] **T4.4 (Green)** `CheckMCPRunQuota(ctx, nextDepth)` is called before any overlay or archive work;
      `mcpBackendError` translates `*MCPQuotaExceededError` into the frozen `NewFuseError` payload.
- [x] **T4.5 (Red)** The same test asserts a human `POST /api/v1/runs/{id}/fork` still succeeds and
      records `CreatedBy.Kind == human` with `MCPLineageDepth == 0` — the fuses are MCP-only.

## Phase 5 — Caller provenance plumbing (US1, US3)

- [x] **T5.1 (Red)** `TestMCPWriteTools_FullLifecycleDivergeAndAllFourDecisionKinds` asserts
      `EnqueueInterjectionReq.Source` and `SubmitDecisionReq.Source` carry
      `{Kind: "mcp", ClientName: "sofa-readonly-test"}`.
- [x] **T5.2 (Green)** Add `Source session.CallerSource` to `node.EnqueueInterjectionReq` and
      `node.SubmitDecisionReq` (`internal/actor/node/types.go`) and to `RespondDecisionRequest`
      (`internal/server/handlers.go`); persist `source.Normalize()` in
      `appendInterjectionLocked` and `appendDecisionResponseEntryLocked`. Rework-originated
      interjections keep the zero source.
- [x] **T5.3 (Green)** `callerSourceFromIdentity` derives the source from the MCP handshake
      (`InitializeParams.ClientInfo.Name`) and normalizes it through `session.CallerSource.Normalize()`.

## Phase 6 — Full lifecycle, decision routing and board gate (US1, US3)

- [x] **T6.1 (Red)** `TestMCPWriteTools_FullLifecycleDivergeAndAllFourDecisionKinds` /
      `mint upload ticket and redeem the plan` posts the fixture `.sofaplan` to the minted
      `upload_url` and asserts `201`, `RunStatus`, `CreatedBy.EffectiveKind() == mcp`,
      `MCPLineageDepth == 1` and `SingleUse == true`.
- [x] **T6.2 (Red)** `/board message is refused while a card is unanswered` asserts the refusal text
      names `sofa_respond_decision`, and that answering the card unblocks the board.
- [x] **T6.3 (Red)** `/all four decision kinds route to the owning actor` seeds
      `request_decision`, `pause_for_human`, worker `trap_human` on the NodeActor and
      `trap_human` + `trap_pr_closed` on the RunActor, then asserts
      `SubmitDecision` is used 3× and `SubmitTrapDecision` 2×, that `node_addr` is resolved from the
      card for the merge gate (`target: "run_trap"`), and that a re-submission is refused.
- [x] **T6.4 (Red)** `/diverge from work_head` asserts `base_mode`, `parent_run_id`,
      `diverged_from_node`, and the derived run's `CreatedBy.Kind == "mcp"` / `MCPLineageDepth == 1`.
- [x] **T6.5 (Red)** `/pause resume rerun delete` asserts the resulting `RunStatus` values and that
      each `Backend` method was hit exactly once.
- [x] **T6.6 (Green)** `MCPPostBoardMessage` consults `pendingRunOwnedTrap` and `pendingNodeDecision`
      before enqueueing; `MCPRespondDecision` resolves the owning node through `lookupDecisionCard`
      and defers all routing to `Server.RespondDecision` (`runTrapOwnsCard` → RunActor trap path).

## Phase 7 — Determinism, scope limits and quality gates

- [x] **T7.1 (Red)** `TestMCPWriteTools_VarsScopeIsLimitedToPersistentTiers` asserts `run`, a missing
      `namespace` and an unknown scope each return `InvalidParams`.
- [x] **T7.2 (Red)** `TestMCPWriteTools_VarsWriteNamesAreSorted` asserts the `names` projection is
      sorted so a client can diff successive responses.
- [x] **T7.3 (Green)** `writableVarScope` / `mcpVarsScope` reject `run` scope and a missing namespace;
      `variableNames` sorts.
- [x] **T7.4 (Refactor)** Split protocol expectations from business refusals with the
      `callToolExpectJSONRPC` / `callToolExpectIsError` / `toolResultText` helpers, documenting that a
      plain handler error becomes `CallToolResult{IsError:true}` while a `*jsonrpc.Error` propagates.
- [x] **T7.5 (Gate)** `gofmt -l .` clean, `go vet ./...` clean,
      `go test ./internal/mcpserver/... ./internal/server/... ./internal/actor/... -count=1` green,
      `go test ./... -count=1` green, `go run ./scripts/check-go-quality.go` passes.
- [x] **T7.6 (Gate)** No `events/*`, `MCPEventJournalActor`, SEP-3415 or IM-gateway (`082`–`093`)
      identifier is referenced by this slice.
