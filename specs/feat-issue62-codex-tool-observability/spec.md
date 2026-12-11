# Feature Specification — Issue #62: Codex Tool Observability

**Feature directory**: `specs/feat-issue62-codex-tool-observability/`
**Status**: Implemented
**Input**: GitHub Issue #62 — make `sofa-harness-codex` emit readable tool
arguments/commands and live shell output that the existing `LogEvent` / WebUI
`LogTable` pipeline can render, matching `sofa-harness-copilot` observability.

## 1. Summary

The codex harness currently emits `TOOL_EXECUTION_START` and
`TOOL_EXECUTION_COMPLETE` with mostly raw JSON. The host `LogEvent` schema does
not carry `arguments_json`, so the WebUI `LogTable` can only show `tool_name`
and `text`. Operators therefore see empty or opaque rows for `shell`,
`apply_patch`, and `mcpToolCall` tool calls, and never see command output while
a turn is running.

This slice keeps the wire protocol unchanged and fills the existing observable
fields:

- `commandExecution` (`shell`) items render a readable command (including
  string, array, and object `command` shapes plus `cwd`) in `text` and carry a
  normalized argument snapshot in `arguments_json`.
- `fileChange` (`apply_patch`) items render a scrubbed summary of changed file
  paths and change kinds on start and completion.
- `mcpToolCall` items render a scrubbed, deterministic argument summary on
  start.
- `item/commandExecution/outputDelta` and `item/fileChange/outputDelta` become
  scrubbed `TOOL_SHELL_OUTPUT` events carrying `tool_call_id` and `tool_name`.
- Completion reports `exitCode` / failure status and falls back to
  `aggregatedOutput` only when no live delta was streamed, avoiding duplicate
  output rows.

## 2. User Stories

- **US-1 (P1)**: As an operator watching a run, I can see the real shell command
  and its working directory in the WebUI log table when codex starts a tool.
- **US-2 (P1)**: As an operator, I can watch command output arrive live instead
  of waiting for the turn to finish or for an opaque completion row.
- **US-3 (P1)**: As an operator, I can tell what `apply_patch` changed and which
  files an MCP call targeted without opening raw JSON.
- **US-4 (P1)**: As a security reviewer, I know credential-shaped values and
  registered provider secrets are scrubbed before command text, arguments, or
  output cross the harness boundary.

## 3. Functional Requirements

- **FR-001 Command rendering**: On `item/started` for `commandExecution`, parse
  `command` as a string, array of arguments, or object containing the command
  plus `cwd`/`workdir`/`dir`, and emit `TOOL_EXECUTION_START` with scrubbed
  readable `text` and populated `arguments_json` containing the normalized
  command and working directory.
- **FR-002 File change summary**: Parse `changes` entries for file paths and
  operation/change kinds, tolerating string kinds and `{type: ...}` kinds, and
  emit a scrubbed path summary on both start and completion.
- **FR-003 MCP arguments**: On `item/started` for `mcpToolCall`, emit a stable,
  bounded, scrubbed summary of the arguments in `text` while preserving a
  scrubbed argument snapshot.
- **FR-004 Live output**: Convert `item/commandExecution/outputDelta` and
  `item/fileChange/outputDelta` notifications into `TOOL_SHELL_OUTPUT` events
  with `tool_call_id`, `tool_name`, and scrubbed `text`.
- **FR-005 Completion reporting**: On completion parse `exitCode` from the item
  or the legacy `output` object, surface nonzero exits and failed statuses via
  clean text/`error_message`, and emit `aggregatedOutput` as shell output only
  when no delta was observed for that call.
- **FR-006 Secret scrubbing**: Registered literal secrets (provider API keys,
  bearer tokens, credential-bearing harness env values) and common
  credential-shaped tokens (`sk-*`, `sk-ant-*`, `ghp_*`, `github_pat_*`,
  `Bearer <token>`) are replaced with `[REDACTED]` in all new observable text,
  argument snapshots, result snapshots, and error messages.
- **FR-007 Host pipeline compatibility**: The existing runtime and daemon
  projection of `TOOL_EXECUTION_START`, `TOOL_SHELL_OUTPUT`, and
  `TOOL_EXECUTION_COMPLETE` already forwards `text`, `tool_name`, and
  `tool_call_id`; no host-side schema or WebUI change is required.

## 4. Acceptance Scenarios

1. **Given** a codex `commandExecution` item with an array command and `cwd`,
   **When** `item/started` is handled, **Then** the start event's `text` shows a
   readable shell command and cwd, and `arguments_json` contains the normalized
   command plus cwd.
2. **Given** string and object command shapes, **When** the item starts,
   **Then** the same readable rendering and normalized arguments are produced.
3. **Given** a `commandExecution/outputDelta`, **When** it is handled, **Then**
   a `TOOL_SHELL_OUTPUT` event carrying the item id and `shell` tool name is
   emitted with scrubbed text.
4. **Given** deltas were streamed and completion carries `aggregatedOutput`,
   **When** completion is handled, **Then** no duplicate shell-output row is
   emitted and the completion reports the exit code.
5. **Given** no delta was streamed and completion carries `aggregatedOutput`,
   **When** completion is handled, **Then** the aggregated output is emitted
   once as shell output before completion.
6. **Given** a file-change item, **When** start and completion are handled,
   **Then** both rows summarize the changed paths and kinds.
7. **Given** an MCP tool call whose arguments contain a registered secret,
   **When** start is handled, **Then** the visible summary is readable and the
   secret is replaced with `[REDACTED]`.
8. **Given** credential-shaped tokens in command output, **When** output is
   forwarded, **Then** token patterns are scrubbed before emission.

## 5. Non-Goals

- No protobuf, REST, WebSocket, or WebUI schema changes.
- No `internal/worker/runner` behavioral changes unless verification finds a
  real projection gap; the daemon's `LogEvent` intentionally has no argument
  field.
- No changes to suspended Stage 7 Track A IM types or unrelated actors.
