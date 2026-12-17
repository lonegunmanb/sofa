# Tasks: Fix GitHub Issue #93 Copilot Plugin

**Feature**: `fix-issue93-copilot-plugin`

**Input**: Spec and plan under `specs/fix-issue93-copilot-plugin/`

## Phase 1: Foundation and Characterization

- [x] T001 Add unit tests in `plugins/sofa-harness-copilot/internal/server/server_test.go` for parallel mixed `bash`/`powershell` out-of-order completion without reservation stealing, asserting real `ToolCallId` propagation and `CommandPreview`.
- [x] T002 Add unit tests for `handlePostToolUse` exit-code parsing (`contents[*].exitCode=1` -> `HasExitCode: true`, `ExitCode: 1`, `Succeeded: false`; `toolTelemetry.metrics.exit_code=0` -> `HasExitCode: true`, `ExitCode: 0`, `Succeeded: true`; absent -> `Succeeded: true`, `HasExitCode: false`).
- [x] T003 Add table-driven tests for `classifyCopilotTool` additions (`insert`, `str_replace`, `str_replace_editor` view vs `str_replace`, all new READ/EXEC tools) and `extractCommandPreview` for `[]any` arrays, `action.command`, `["/bin/bash", "-lc", script]`, and `["sh", "-c", script]`.
- [x] T004 Add tests for sub-agent `SessionID` isolation proving read-only calls are not forwarded to parent Pre/Post hooks or emitted as `TOOL_EXECUTION_COMPLETE` fallback events, while sub-agent write/exec calls still enforce host boundaries.
- [x] T005 Run targeted tests to confirm the new tests fail for the expected pre-fix reasons.

## Phase 2: Implementation

- [x] T006 Add canonical tool argument serialization and `activeTurn` start/in-flight registries; register starts from `fillToolExecutionStart`.
- [x] T007 Update `handlePreToolUse` to claim the real `ToolCallID` by `(toolName, canonicalArgs)` and fall back to `"hook-tc-"+uuid` only when unmatched.
- [x] T008 Update `handlePostToolUse` / `handlePostToolUseFailure` to match in-flight reservations by `(toolName, canonicalArgs)` (FIFO only for arg-less fallback) and forward `CommandPreview` from `input.ToolArgs`.
- [x] T009 Implement exit-code extraction from `input.ToolResult` and report `Succeeded`, `HasExitCode`, and `ExitCode` on `PostToolUseRequest`.
- [x] T010 Expand `classifyCopilotTool` and `extractCommandPreview` per FR-006 through FR-009.
- [x] T011 Implement sub-agent `SessionID` isolation for read-only hooks, skipped-call tracking, and suppression of `TOOL_EXECUTION_COMPLETE` fallback events for skipped sub-agent calls.

## Phase 3: Verification and Artifacts

- [x] T012 Run `cd plugins/sofa-harness-copilot && go test -race -count=1 ./...` and fix any failures until 100% pass.
- [x] T013 Run `cd plugins/sofa-harness-copilot && go vet ./...` and `gofmt -l` checks.
- [x] T014 Tick all tasks in `specs/fix-issue93-copilot-plugin/tasks.md` and write concise change summary to `specs/fix-issue93-copilot-plugin/summary.md` and `/.sofa/artifacts/summary.md`.
