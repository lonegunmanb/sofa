# Feature Specification: Fix GitHub Issue #93 Copilot Plugin Tool Lifecycle, Exit Codes, Classification, and Sub-Agent Isolation

**Feature Branch**: `fix-issue93-copilot-plugin`

**Created**: 2026-12-17

**Status**: Draft

**Input**: User description: "Implement GitHub Issue #93 Part A & C (`plugins/sofa-harness-copilot` plugin-side fixes; the shared `nib/session` and `nib/harness/runtime` fixes are already landed in the upstream branch)."

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Parallel tool calls keep their real Copilot `ToolCallID` (Priority: P1)

As an agent running under the Copilot harness, parallel tool calls (for example a mixed `bash`/`powershell` batch completing out of order) must keep the real Copilot `ToolCallID` from `ToolExecutionStart` through `PreToolUse`, `PostToolUse`, and `PostToolUseFailure`, so the host releases the correct reservation instead of stealing another call's reservation.

**Why this priority**: Reservation stealing causes phantom in-flight tools, blocks `sofa_checkpoint`/handoff, and misattributes quota, read-budget, and exit-code outcomes.

**Independent Test**: Emit `ToolExecutionStart` events for parallel calls, invoke `PreToolUse` hooks, complete the calls out of order with `PostToolUse`/`PostToolUseFailure`, and assert every pre/post pair carries its own real `ToolCallID` and command preview.

**Acceptance Scenarios**:

1. **Given** a `ToolExecutionStart` with `(ToolCallID, ToolName, Arguments)`, **When** the matching `PreToolUse` hook arrives with the same `(ToolName, ToolArgs)`, **Then** `PreToolUseRequest.ToolCallId` uses the real `ToolCallID`.
2. **Given** no matching registered start record, **When** `PreToolUse` runs, **Then** the plugin falls back to `"hook-tc-"+uuid` only for that unmatched call.
3. **Given** parallel `bash` and `powershell` calls, **When** they complete out of order, **Then** each `PostToolUseRequest.ToolCallId` and `CommandPreview` matches its own call without stealing.
4. **Given** a `PostToolUse` hook with no tool arguments, **When** an in-flight reservation exists, **Then** FIFO matching is used only as the arg-less fallback.

### User Story 2 - Shell exit codes are reported truthfully (Priority: P1)

As the host gate controller, I need the Copilot plugin to report real shell exit codes from `PostToolUse` so failed verification commands roll back quota/read budget and successful verifiers earn refill credit.

**Why this priority**: Reporting every shell command as `Succeeded: true` hides non-zero exits and misleads the host's read-budget and fact-ledger accounting.

**Independent Test**: Invoke `PostToolUse` with `input.ToolResult` containing `contents[*].exitCode` and with `toolTelemetry.metrics.exit_code`, and assert `HasExitCode`, `ExitCode`, and `Succeeded` on the forwarded `PostToolUseRequest`; invoke without an exit code and assert `Succeeded: true` with `HasExitCode: false`.

**Acceptance Scenarios**:

1. **Given** `input.ToolResult` has `contents[*].exitCode = 1`, **When** `PostToolUse` runs, **Then** the request reports `HasExitCode: true`, `ExitCode: 1`, `Succeeded: false`.
2. **Given** `input.ToolResult` has `toolTelemetry.metrics.exit_code = 0`, **When** `PostToolUse` runs, **Then** the request reports `HasExitCode: true`, `ExitCode: 0`, `Succeeded: true`.
3. **Given** no exit code in `input.ToolResult`, **When** `PostToolUse` runs, **Then** the request keeps `Succeeded: true` and `HasExitCode: false`.

### User Story 3 - Complete tool classification, `[]any` `/ action.command` previews, and sub-agent isolation (Priority: P1)

As a Copilot operator, I need accurate built-in tool classification and command previews, and sub-agent internal read-only calls must not trigger the parent's `checkpointPending` / `HANDOFF_DRAINING` protocol denials or emit fallback completion events.

**Why this priority**: Misclassified tools and sub-agent read calls can be denied by parent protocol gates and break multi-agent exploration; incorrect command previews break pure-read vs write classification.

**Independent Test**: Exercise `classifyCopilotTool` and `extractCommandPreview` for all listed tools, `str_replace_editor` view/write variants, `[]any` string arrays, `action.command`, and `bash -lc`/`sh -c` array wrappers; run sub-agent hooks with a non-parent `SessionID` and assert read-only calls are not forwarded while write/exec calls still enforce host safety gates and skipped calls emit no `TOOL_EXECUTION_COMPLETE` fallback.

**Acceptance Scenarios**:

1. **Given** `str_replace_editor` with `command: "view"`, **When** classified, **Then** it is `READ`; any other command is `WRITE`.
2. **Given** `insert`, `str_replace`, `view_image`, `view_file_chunked`, `web_fetch`, `fetch`, `web_search`, `read_agent`, `list_agents`, `list_bash`, `list_powershell`, and `local_shell`, **When** classified, **Then** each maps to the required `WRITE`/`READ`/`EXEC` category.
3. **Given** command arguments as a `[]any` string array, `action.command`, `["/bin/bash", "-lc", script]`, or `["sh", "-c", script]`, **When** extracting the preview, **Then** the script text is returned verbatim (or the array is joined when not a shell wrapper).
4. **Given** a sub-agent hook (`input.SessionID != "" && input.SessionID != m.id`), **When** it is an internal read-only call, **Then** the call is locally allowed without forwarding to the parent's PreToolUse/PostToolUse protocol gates and without emitting its `TOOL_EXECUTION_COMPLETE` fallback event.
5. **Given** a sub-agent hook that is not read-only (write/exec/unspecified), **When** it runs, **Then** it is still forwarded so read-only/safety boundaries remain enforced.

## Functional Requirements *(mandatory)*

- **FR-001**: `fillToolExecutionStart` MUST register `(ToolCallID, toolName, canonicalArgs)` from `ToolExecutionStartData` on the active turn.
- **FR-002**: `handlePreToolUse` MUST preferentially claim the real `ToolCallID` by `(toolName, canonicalArgs)`, falling back to `"hook-tc-"+uuid` only when no matching registered start exists.
- **FR-003**: `handlePostToolUse` and `handlePostToolUseFailure` MUST preferentially match the in-flight reservation by `(toolName, canonicalArgs)`; FIFO matching MUST be used only as an arg-less fallback.
- **FR-004**: `PostToolUseRequest` MUST forward `CommandPreview` extracted from `input.ToolArgs` for shell/exec calls.
- **FR-005**: `handlePostToolUse` MUST parse `contents[*].exitCode` and `toolTelemetry.metrics.exit_code` from `input.ToolResult`; when present, set `HasExitCode: true`, `ExitCode: int32(code)`, and `Succeeded: code == 0`; when absent, keep `Succeeded: true` and `HasExitCode: false`.
- **FR-006**: `classifyCopilotTool` MUST classify `WRITE`: existing write tools plus `insert`, `str_replace`, and `str_replace_editor` unless `args["command"] == "view"` (which is `READ`).
- **FR-007**: `classifyCopilotTool` MUST classify `READ`: existing read tools plus `view_image`, `view_file_chunked`, `web_fetch`, `fetch`, `web_search`, `read_agent`, `list_agents`, `list_bash`, `list_powershell`.
- **FR-008**: `classifyCopilotTool` MUST classify `EXEC`: existing exec tools plus `local_shell`.
- **FR-009**: `extractCommandPreview` MUST support string `command`/`cmd`/`script`, `[]any` string arrays (including top-level arrays), `action.command`, and shell wrapper arrays `["/bin/bash", "-lc", script]` / `["sh", "-c", script]` extracting `script` verbatim; previews remain UTF-8-safe and truncated to 4096 bytes.
- **FR-010**: For sub-agent hooks (`input.SessionID != "" && input.SessionID != m.id`), internal read-only calls MUST NOT be forwarded to parent `PreToolUse`/`PostToolUse` gates, MUST NOT emit `TOOL_EXECUTION_COMPLETE` fallback events, and non-read-only calls MUST remain enforced through host safety gates.
- **FR-011**: All production changes MUST remain inside `plugins/sofa-harness-copilot/**`; only `server.go`, `telemetry.go`, and tests are modified.

## Success Criteria *(mandatory)*

- **SC-001**: Parallel mixed `bash`/`powershell` calls completing out of order keep their own real `ToolCallID` and `CommandPreview` without reservation stealing.
- **SC-002**: Non-zero shell exit codes are reported with `HasExitCode: true`, matching `ExitCode`, and `Succeeded: false`; absent exit codes remain `Succeeded: true`.
- **SC-003**: Every required tool classification and `str_replace_editor` view/write distinction passes unit tests.
- **SC-004**: `[]any` arrays and `action.command` previews extract wrapper scripts verbatim.
- **SC-005**: Sub-agent read-only isolation tests prove no parent protocol denial forwarding and no fallback completion emission, while sub-agent write/exec boundaries remain enforced.
- **SC-006**: `cd plugins/sofa-harness-copilot && go test -race -count=1 ./...` passes 100%.
