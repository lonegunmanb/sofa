# Feature Specification: Issue #98 Step 3 — Python Plugin UTF-8 and Turn-Queue Hardening

**Feature Directory**: `specs/fix-issue98-python-plugins-utf8/`
**Status**: Implemented
**Scope**: `plugins/sofa-harness-claude/**` and `plugins/sofa-harness-agy/**` only.

## Problem

Python strings may contain lone UTF-16 surrogates (for example `"\ud83d"`) when SDKs,
JSON payloads, or subprocess output are partially decoded or truncated. Protobuf string
fields and strict UTF-8 encoders reject lone surrogates with `UnicodeEncodeError`, which
can abort RPC handlers, ACP event processing, or hook/MCP bridge loops. The turn finalizer
also used an awaitable queue operation inside `finally:`, so cancellation during that await
could prevent the terminal `None` sentinel from being enqueued and deadlock `RunTurn`.

In addition, the Claude plugin referenced a non-existent
`ERROR_CATEGORY_CONTEXT_LENGTH` constant, the AGY hook bridge could emit invalid JSON under
non-UTF-8 stdout locales, and the AGY MCP stdio bridge could exit on malformed JSON input.

## User Stories

1. As a sofa operator, I need both Python harness plugins to sanitize lone UTF-16 surrogates
   before any protobuf or JSON boundary so a malformed provider/tool payload becomes `U+FFFD`
   instead of crashing the plugin.
2. As a sofa operator, I need cancelled or aborted turns to always enqueue a terminal frame
   and `None` sentinel synchronously, so `RunTurn` can never hang in its finalizer.
3. As a sofa operator, I need Claude context-length failures classified as
   `ERROR_CATEGORY_CONTEXT_LIMIT` and unexpected classification failures to degrade to a
   safe `ERROR_CATEGORY_INTERNAL` error.
4. As a sofa operator, I need the AGY hook bridge to fail closed with valid ASCII JSON even
   when stdout uses a non-UTF-8 encoding or a payload contains lone surrogates.
5. As a sofa operator, I need the AGY MCP stdio bridge to tolerate malformed JSON without
   terminating its request loop.

## Functional Requirements

- **FR-001**: Each plugin provides a compiled lone-surrogate sanitizer that replaces
  `[\ud800-\udfff]` with `U+FFFD`.
- **FR-002**: Claude `classify_exception()` maps context-length errors to
  `ERROR_CATEGORY_CONTEXT_LIMIT`, sanitizes messages, and catches any classification
  failure with an ASCII-safe `ERROR_CATEGORY_INTERNAL` fallback.
- **FR-003**: Claude `Scrubber.scrub()` sanitizes its result; `_arguments_json()` scrubs text
  before strict UTF-8 encoding in both normal and truncated branches.
- **FR-004**: Claude sanitizes strings at `_event`, `_tool_event`, all `servicer.py` protobuf
  constructors, proxy HTTP status/header encoding, and handshake client-certificate decoding
  boundaries.
- **FR-005**: Both servicers use a guarded synchronous turn finisher shared by `_execute_turn`
  and a task completion callback. Finalization uses `put_nowait()` inside an inner
  `try / except BaseException / finally`; on failure it queues an ASCII-safe
  `ERROR_CATEGORY_INTERNAL` result and still queues `None` without awaiting. Cancellation
  before the execution task's first coroutine step must publish exactly one terminal error
  result and `None`.
- **FR-006**: AGY applies sanitization across exception classification, servicer protobuf
  construction, SDK event/tool-result boundaries, ACP JSON writes, bridge requests/responses,
  and ACP session-update events/arguments.
- **FR-007**: AGY `_stdout_loop` catches failures from `_handle_session_update` so a malformed
  update never kills the stdout reader.
- **FR-008**: AGY `hook_bridge.py` decodes with replacement, recursively scrubs decisions,
  writes ASCII JSON directly to binary stdout, and writes a static deny payload on any
  serialization failure.
- **FR-009**: AGY `mcp_stdio_bridge.py` decodes with replacement and catches malformed JSON
  inside `main()` without exiting.

## Acceptance Scenarios

1. `final_content="\ud83d"` completes a Claude or AGY `RunTurn` and reaches the host as
   `U+FFFD` with a terminal result frame.
2. Aborting an in-flight turn cancels its task, publishes a result frame, and places `None`
   on `outbound_queue` without hanging, including when `AbortTurn` cancels the execution task
   before its first coroutine step.
3. Claude classifies `context length exceeded` as `ERROR_CATEGORY_CONTEXT_LIMIT`; a hostile
   exception whose `__str__` raises still yields an ASCII-safe internal error.
4. Claude `_arguments_json` emits valid UTF-8 with `U+FFFD` for lone surrogates in both the
   normal and byte-limit-truncated paths.
5. AGY ACP `_stdout_loop` continues processing a valid update after `_handle_session_update`
   raises on a malformed update.
6. AGY hook bridge invoked with `LC_ALL=C`/`cp1252` stdout and surrogate-bearing input emits
   parseable ASCII JSON and never exits non-zero.
7. AGY MCP stdio bridge receives invalid JSON, keeps running, and answers a subsequent valid
   request.

## Success Criteria

- Both plugin pytest suites pass with `UV_PROJECT_ENVIRONMENT=/tmp/uv-venv uv run pytest -q`.
- No `.venv` directory is created inside `/workspace`.
- No files outside the two plugins and this feature directory are modified, except the
  required completion summary artifact.
