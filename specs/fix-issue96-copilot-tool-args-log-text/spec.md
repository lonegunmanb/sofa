# Feature Specification: Readable Tool Argument Summaries for `tool_execution_start` Logs

**Feature Branch**: `fix-issue96-copilot-tool-args-log-text`
**Status**: Implemented
**Input**: GitHub Issue #96 — `fix(copilot,logs): populate readable tool argument summary in tool_execution_start log text`

## Problem Statement

`tool_execution_start` events currently carry `arguments_json`, but their human-facing
`text` can be empty. Copilot sessions therefore show a bare tool name in WebUI and API
logs, and harness plugins that do not populate `SessionEvent.text` have the same gap even
though they supply structured arguments. Operators cannot tell which command or file a
tool call is targeting without opening raw JSON.

## User Stories

### US1 — Copilot tool starts show readable arguments (P1)

As an operator viewing Copilot logs, I want every `tool_execution_start` row to show a
concise summary of the tool arguments so I can identify the command, path, query, or other
input immediately.

**Acceptance Scenarios**

1. **Given** a Copilot shell tool such as `bash` with `{"command":"go test ./..."}`, **when**
   `fillToolExecutionStart` projects the event, **then** `Text` is `$ go test ./...`.
2. **Given** a Copilot shell argument object with a working directory, **when** the event is
   projected, **then** the summary includes `(cwd: ...)` using Codex-compatible rendering.
3. **Given** a file, search, or other tool with object arguments, **when** the event is
   projected, **then** `Text` contains a compact, deterministic `key=value` preview (or a
   compact JSON preview for non-object values).
4. **Given** nil or empty arguments, **when** the event is projected, **then** `Text` stays
   empty and existing behavior is preserved.

### US2 — Host projection supplies a safe fallback for every harness plugin (P1)

As an operator using any harness plugin, I want the host log projection to synthesize
readable tool-start text whenever a plugin emits arguments but leaves `Text` empty.

**Acceptance Scenarios**

1. **Given** a host harness `EventToolExecutionStart` with empty `Text` and non-empty
   `ArgumentsJSON`, **when** the host projection builds the log payload, **then** `Text`
   contains a concise formatted argument summary.
2. **Given** a plugin that already supplies `Text`, **when** the host projects the event,
   **then** the supplied text is preserved unchanged after existing redaction.
3. **Given** shell arguments with `command`/`cmd`/`script` or argv arrays, **when** the host
   builds the fallback, **then** it renders `$ <command>` (and optional `(cwd: ...)`).
4. **Given** non-shell object arguments, **when** the host builds the fallback, **then** it
   renders a compact, key-sorted `key=value` preview.
5. **Given** any legacy `LogEvent` projection that maps `EventToolExecutionStart`, **when**
   `Text` is empty and `ArgumentsJSON` is non-empty, **then** it applies the same fallback.

### US3 — Secrets are scrubbed and long summaries truncate safely (P1)

As a security-conscious operator, I want argument summaries to be redacted and bounded so
credentials never leak and oversized tool inputs cannot corrupt logs or UTF-8 text.

**Acceptance Scenarios**

1. **Given** arguments containing resolved secret values, **when** the host summarizes them,
   **then** all secret occurrences are replaced by the redactor placeholder before logging.
2. **Given** an oversized summary containing multi-byte UTF-8 characters, **when** it is
   truncated, **then** the result is at most the configured byte cap, ends with a clear
   truncation marker, and remains valid UTF-8.
3. **Given** malformed JSON arguments, **when** summarized, **then** the output falls back to
   a bounded, scrubbed textual preview rather than failing event projection.

## Functional Requirements

- **FR-001**: Copilot `fillToolExecutionStart` MUST populate `out.Text` with a summary when
  `d.Arguments` is non-empty, while continuing to populate `ArgumentsJson`.
- **FR-002**: Shell tools MUST render as `$ <command>` with optional `(cwd: <dir>)` and
  support string, argv-array, and object command shapes.
- **FR-003**: Non-shell arguments MUST render as compact, deterministic, key-sorted
  `key=value` entries for objects and compact JSON for non-objects.
- **FR-004**: The host projection in `internal/worker/runner/sofa_worker_executor.go` MUST
  synthesize `Text` when `EventToolExecutionStart.Text` is empty and `ArgumentsJSON` is
  non-empty, preserving non-empty plugin-supplied text.
- **FR-005**: Every other host `LogEvent` builder projecting `EventToolExecutionStart` MUST
  apply equivalent fallback behavior.
- **FR-006**: Host summaries MUST scrub secrets through the existing `SecretAccess` /
  `Redactor` path before parsing or formatting so truncation cannot split a secret and
  bypass redaction.
- **FR-007**: All summaries MUST be bounded (2048 bytes) with UTF-8-safe truncation and a
  trailing `...` marker.
- **FR-008**: Summarization MUST be pure and deterministic; argument key ordering MUST be
  stable across runs.

## Success Criteria

- Unit tests in `plugins/sofa-harness-copilot/internal/server` cover shell, cwd, generic
  object, malformed JSON, truncation, and UTF-8 validity.
- Unit tests in `internal/worker/runner` cover host fallback, non-empty text preservation,
  secret redaction, truncation/UTF-8 validity, and unchanged `Arguments` payload.
- `go run ./scripts/check-go-quality.go` passes.
- `cd plugins/sofa-harness-copilot && go test -race -count=1 ./...` passes.

## Out of Scope

- Changing the `harness.v1` protobuf schema or WebUI rendering components.
- Adding new credential patterns beyond the existing host `Redactor` implementation.
- Changing tool execution semantics or result payloads.
