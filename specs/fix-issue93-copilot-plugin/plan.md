# Implementation Plan: Fix GitHub Issue #93 Copilot Plugin

**Branch**: `fix-issue93-copilot-plugin` | **Date**: 2026-12-17 | **Spec**: `specs/fix-issue93-copilot-plugin/spec.md`

## Summary

Update the Copilot harness plugin's tool lifecycle tracking, telemetry extraction, and sub-agent isolation in `plugins/sofa-harness-copilot/internal/server/server.go` and `telemetry.go`, with targeted unit tests in `server_test.go`.

## Technical Context

- **Language/Version**: Go 1.27.3 (plugin module `github.com/lonegunmanb/sofa-harness-copilot`)
- **Primary Dependencies**: `github.com/github/copilot-sdk/go v1.0.19`, `github.com/lonegunmanb/sofa/pkg/harnessplugin/v1`
- **Testing**: `cd plugins/sofa-harness-copilot && go test -race -count=1 ./...`
- **Scope**: Only `plugins/sofa-harness-copilot/**` and `specs/fix-issue93-copilot-plugin/**`; shared `nib/session` and `nib/harness/runtime` fixes are already landed upstream.

## Constitution Check

- Spec-first artifacts exist before production edits.
- No `nib/` production files are touched; `[NIB001]`/`[NIB002]`, `hookspurity`, and `git_free_guard_test.go` remain unaffected.
- Root `.golangci.yml` gates apply: keep functions <= 80 lines and cognitive complexity <= 30, handle errors explicitly, and avoid `nolint` unless strictly necessary.
- TDD red/green: add failing unit tests first, then implement minimal production changes.

## Design

### 1. `activeTurn` tool lifecycle registry

- Add canonical JSON argument serialization (`canonicalToolArgs`) using `encoding/json` with sorted map keys and `UseNumber`.
- Replace the simple per-tool FIFO `hookToolCallQueues map[string][]string` with ordered registries protected by `pendingMu`:
  - `pendingStarts []startedToolCall` registered by `fillToolExecutionStart` (`ToolCallID`, normalized toolName, canonicalArgs).
  - `inflightTools []inFlightToolCall` created after an allowed `PreToolUse` (`ToolCallID`, normalized toolName, canonical arg keys for original and host-modified args).
- `claimToolCallID(toolName, args)` scans pending starts FIFO for exact `(toolName, canonicalArgs)` and removes the matched entry; returns empty when not found so `handlePreToolUse` uses `"hook-tc-"+uuid.NewString()`.
- `registerToolStart` is idempotent by `ToolCallID`; if an in-flight reservation already represents that call (late `ToolExecutionStart` after `PreToolUse`), attach the real ID as an alias without mutating the already-sent `PreToolUse` fallback ID.
- `dequeueHookToolCall(toolName, args)` first matches in-flight reservations by exact `(toolName, canonicalArgs)` (older first); only when canonical args are absent does it fall back to FIFO for that tool.
- `handlePostToolUse` / `handlePostToolUseFailure` pass `input.ToolArgs` to reservation lookup and compute `CommandPreview` from `input.ToolArgs`.

### 2. Shell exit code parsing

- Add `extractToolExitCode(result any) (int32, bool)` in `telemetry.go` (or `server.go` helper file section) that JSON-normalizes `input.ToolResult` (supporting `map[string]any` and typed maps/structs) and looks for:
  1. `contents` as a slice of objects with `exitCode` (accept numeric JSON values encoded as float64/json.Number/int variants), and
  2. `toolTelemetry.metrics.exit_code` (numeric, including numeric strings if present).
- In `handlePostToolUse`, when an exit code is present, override `succeeded = code == 0` and forward `HasExitCode: true`, `ExitCode: code`; when absent, keep `Succeeded: true` and `HasExitCode: false`.
- `handlePostToolUseFailure` forwards `Succeeded: false` and extracts `CommandPreview` from `input.ToolArgs` (and can pass `HasExitCode`/`ExitCode` if present in failure result; failure hook input has no ToolResult, so absent).

### 3. Tool classification and command preview

- `classifyCopilotTool`:
  - READ list adds `view_image`, `view_file_chunked`, `web_fetch`, `fetch`, `web_search`, `read_agent`, `list_agents`, `list_bash`, `list_powershell`; `str_replace_editor` is READ only when parsed args `command == "view"`.
  - WRITE list adds `insert`, `str_replace`; `str_replace_editor` otherwise WRITE.
  - EXEC list adds `local_shell`.
- `extractCommandPreview`:
  - Decode JSON into `any` first to handle top-level arrays or objects.
  - Look for `command`, `cmd`, `script` as string or `[]any` strings, then nested `action.command` (string or `[]any`).
  - For `[]any` string arrays, if the array is `["/bin/bash", "-lc", script]` or `["sh", "-c", script]` (also tolerant of other shell paths/`-c`/`-lc`), return `script` verbatim; otherwise join non-empty string elements with spaces.
  - Keep existing 4096-byte UTF-8-safe truncation.

### 4. Sub-agent hook isolation

- Add `func (m *managedSession) isSubagentHook(sessionID string) bool { return sessionID != "" && sessionID != m.id }`.
- Determine read-only calls from `classifyCopilotTool(input.ToolName, argsBytes)` category `READ`.
- In `handlePreToolUse`:
  - If sub-agent hook and category is `READ`, return `allow` locally without sending `PreToolUseRequest` and record the skipped call (by normalized tool name + canonical args and/or real ToolCallID when available) so it does not enter parent reservation queues.
  - For sub-agent WRITE/EXEC/UNSPECIFIED calls, keep forwarding to host gates so safety/mutation boundaries remain enforced (but avoid parent protocol denial forwarding only for internal read-only calls).
- In `handlePostToolUse` / `handlePostToolUseFailure`:
  - If sub-agent hook and the call is read-only/skipped, return empty ack locally without forwarding `PostToolUseRequest` (prevents releasing a parent reservation by alias).
- In `fillToolExecutionStart` / `fillToolExecutionComplete`:
  - Identify sub-agent SDK events via `SessionEvent.AgentID` / raw metadata and skip registry pollution for known sub-agent read-only starts.
  - Suppress `TOOL_EXECUTION_COMPLETE` fallback emission for skipped sub-agent calls by tracking skipped call IDs/keys on the turn/session, so the host's `reconcileToolCompletionEvent` does not treat a skipped sub-agent completion as a parent fallback.
- Track skipped sub-agent calls with a small mutex-protected map on `managedSession` or `activeTurn` (clear on turn end) to avoid unbounded growth; cap/evict oldest if needed.

## Project Structure

```text
plugins/sofa-harness-copilot/internal/server/
├── server.go        # activeTurn registry, hooks, fillToolExecutionStart/Complete
├── telemetry.go     # classifyCopilotTool, extractCommandPreview, exitCode helpers, subagent usage helpers
└── server_test.go   # new unit tests for all Issue #93 requirements
specs/fix-issue93-copilot-plugin/
├── spec.md
├── plan.md
├── tasks.md
└── summary.md
```

## Verification Gates

1. `cd plugins/sofa-harness-copilot && go test -race -count=1 ./...`
2. `cd plugins/sofa-harness-copilot && go vet ./...`
3. `gofmt -l plugins/sofa-harness-copilot`
4. Write concise summary to `specs/fix-issue93-copilot-plugin/summary.md` and `/.sofa/artifacts/summary.md`.
