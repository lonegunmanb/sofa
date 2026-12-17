# Feature Specification: Shared `nib/session` Gate, Read-Budget, and Fact-Ledger Fixes

**Feature Branch**: `fix-issues92-94-nib-gates-and-budget`
**Issues**: GitHub Issues #92 (B.1, B.3), #93 (B.1-B.3), #94 (B.1-B.2)
**Status**: Completed
**Input**: Consolidate shared `nib/session` and `nib/harness/runtime` fixes for event-fallback sibling reservation stealing, advisory delivery and deny folding, failing verifier refill qualification, bounded scratchpad/bookkeeping/UI-progress tool exemptions, read/write tool classification, Gate 1 read exemptions, and fact-ledger path keys.

## User Scenarios & Testing

### User Story 1 - Event fallback never steals an in-flight sibling reservation (Priority: P1)

When concurrent tool calls share a tool family, an `event-*` fallback completion must only release the reservation whose exact `ToolCallID` matches. The authoritative `PostToolUse` arrival must be pre-marked complete before its async settlement goroutine starts so a later event fallback cannot observe a stale completion map. Shell aliases across harnesses remain in one family, including PowerShell and `sh`/`cmd`, without letting fallback events perform alias reconciliation.

**Independent Test**: Concurrent `PreToolUse` reservations for same-family calls followed by an `event-*` fallback with a non-matching call ID leave the sibling reservation and read metadata intact; non-fallback `PostToolUse` alias reconciliation still releases the unique reservation.

### User Story 2 - Pending advisories are not silently swallowed (Priority: P1)

When the harness cannot inject `PostToolUse` context (`supportsPostToolContext == false`), queued advisories remain pending instead of being consumed into an allow response. They are delivered once through the next `sofa_*` host tool response or an inline `PreToolUse` deny reason. When an inline deny carries both `DenyReason` and `AdditionalContext`, blind-deny recording happens first, then `AdditionalContext` is folded onto `DenyReason` once without mutating `AdditionalContext` and without polluting `blindDenyKey()`.

**Independent Test**: Concurrent `PreToolUse` calls consume a queued advisory exactly once under the updated guard; an inline deny records the clean reason for blind-deny deduplication while returning the folded context in `DenyReason` and preserving the original `AdditionalContext`.

### User Story 3 - Failing verifiers qualify for first-time refill (Priority: P1)

Compilation/tests often fail while proving exploration hit the workspace; a non-zero verifier exit other than 126/127 must trigger the first verifier refill at a digest. `Settle` keeps its four-argument signature and delegates to `SettleWithExitCode` with `hasExitCode=false`; the shared `verifierQualifiesForRefill` predicate applies to direct settlement, provisional event-first refill, and reconciliation.

**Independent Test**: `SettleWithExitCode` and `GateController` paths refill on exit code 1, refuse 126/127 and negative/missing exit codes, preserve the first-verifier escape-hatch ordering in `admitAtZeroLocked`, and keep existing `ProbationUsed()==1` expectations green.

### User Story 4 - Bounded scratchpad bookkeeping and UI-progress tools are exempt (Priority: P1)

Claude (`todowrite`, `taskcreate`, `taskupdate`, `tasklist`, `taskget`), Copilot (`report_intent`, `sql`, `store_memory`, `context_board`, `task_complete`), and AGY (`update_focus`, `update_steps`, `task_boundary`) bookkeeping tools are exempt up to 8 calls per workspace digest. Under the cap they do not settle the read bucket, increment `callsSinceLastMutation`, consume probation, decrement handoff grace, trigger forced handoff, or get blocked by Gate 1. Gate 2, Gate 2b, Gate 3, negotiation lock, and read-only boundaries still apply. After the cap they degrade to normal non-protocol accounting. `stop_bash`/`stop_powershell` at zero tokens are allowed without probation while still incrementing `callsSinceLastMutation`.

**Independent Test**: Table-driven tests count calls before and after cap, across a digest change, and with each gate enabled; zero-token stop-tool tests assert calls increment without probation consumption.

### User Story 5 - Accurate read/write classification and fact path keys (Priority: P1)

Gate 1 allows explicitly read-category tools and unspecified tools on the pure read allowlist. `isReadOnlyBuiltInTool` adds only pure local workspace read tools and excludes network, MCP, agent, and shell tools to preserve the Stage 11 sidecar security boundary. `isKnownWriteTool` adds structured write tools without adding dual-mode `str_replace_editor`, and zero-token write fallback only applies to write category or unspecified known-write tools. Probation denial still contains `Explicit file-writing shell commands` and mentions structured editors. Fact-ledger path extraction recognizes notebook and directory/search/code path keys.

**Independent Test**: Unit tables pin allowed and forbidden tool names, `str_replace_editor` behavior, denial text, and fact path extraction across the new keys.

## Functional Requirements

- **FR-001**: `startPostToolUse` sets `s.toolCompleted[callID] = true` before starting the async settlement goroutine.
- **FR-002**: `releaseNonHostCompletionLocked` skips `uniqueReservationForToolLocked` for `isEventFallbackPostInput(input)` while preserving non-fallback alias reconciliation.
- **FR-003**: `gateToolFamily` maps `powershell`, `pwsh`, `sh`, and `cmd` to the shell family.
- **FR-004**: `consumePendingForAllowLocked` preserves pending advisories when `!supportsPostToolContext` or `!denyFeedbackMode.EffectiveInline()`.
- **FR-005**: `PreToolUse` inline-denied outputs record the clean `DenyReason` first, then deduplicate-fold `AdditionalContext` onto `DenyReason` while leaving `AdditionalContext` unchanged.
- **FR-006**: `Settle` retains its four-argument signature and delegates to `SettleWithExitCode` with `hasExitCode=false, exitCode=0`; `verifierQualifiesForRefill` returns true for `succeeded` or non-negative exits other than 126/127.
- **FR-007**: Verifier refill qualification is wired through `applyFreshVerifierRefillLocked`, `settleTracked`, `recordProvisionalVerifierRefillLocked`, and `reconcilePostCompletionLocked` without disturbing `admitAtZeroLocked` first-verifier ordering.
- **FR-008**: The bounded scratchpad allowlist permits at most 8 exempt calls per workspace digest; digest changes reset the count; under-cap calls skip read-budget settlement and `callsSinceLastMutation` and bypass probation, handoff grace, forced handoff, and Gate 1; all other gates and `isReadOnlyBuiltInTool` still apply.
- **FR-009**: `stop_bash` and `stop_powershell` are allowed at zero tokens without consuming probation while still incrementing `callsSinceLastMutation`.
- **FR-010**: Gate 1 allows `ToolCategoryRead` and unspecified `isReadOnlyBuiltInTool` inputs.
- **FR-011**: `isReadOnlyBuiltInTool` adds exactly the pure local workspace read tools listed in the issue and never network/MCP/agent/shell tools.
- **FR-012**: `isKnownWriteTool` adds the structured write tools and never `str_replace_editor`; `admitAtZeroLocked` restricts fallback to write category or unspecified known-write tool.
- **FR-013**: `formatProbationLockedDeny` retains `Explicit file-writing shell commands` and mentions structured write tools.
- **FR-014**: `factPathKeys` includes `notebook_path`, `AbsolutePath`, `DirectoryPath`, `SearchPath`, and `CodeFile`.
- **FR-015**: All production code obeys `[NIB001]`/`[NIB002]`, `hookspurity`, `git_free_guard_test.go`, `funlen <= 80`, `gocognit <= 30`, and other root `.golangci.yml` gates.

## Success Criteria

- Focused unit tests in `nib/harness/runtime/client_tool_completion_test.go`, `nib/session/gates_read_budget_test.go`, `nib/session/issues92_94_gates_test.go`, and `nib/session/issues92_94_budget_test.go` cover every functional requirement.
- Existing `internal/session/session_test.go:304`, Stage 11 `sidecar_executor_test`, and `nib/session` issue74/issue82 tests pass.
- `go run ./scripts/check-go-quality.go` passes.
- The human operator explicitly approved updating the stale Scenario 08 expectation in `internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go` so it matches the new `supportsPostToolContext=false` advisory-retention contract.
