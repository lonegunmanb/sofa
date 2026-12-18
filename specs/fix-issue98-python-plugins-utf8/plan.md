# Implementation Plan: Issue #98 Step 3 — Python Plugin UTF-8 and Turn-Queue Hardening

**Feature Directory**: `specs/fix-issue98-python-plugins-utf8/`
**Constraint**: Parallel sibling isolation — modify only `plugins/sofa-harness-claude/**`,
`plugins/sofa-harness-agy/**`, and `specs/fix-issue98-python-plugins-utf8/**`.

## Constitution Check

- **Spec-First Delivery**: `spec.md`, `plan.md`, and `tasks.md` are authored before code.
- **Strict TDD**: Regression tests are added first and executed red before implementation.
- **Pure Core & Real-Dependency Boundaries**: Offline pytest tests exercise production
  functions directly; subprocess tests exercise real Python stdout encoding and MCP framing.
- **Runtime Enforcement**: Sanitization and fail-closed behavior live in the plugin runtime
  boundaries rather than provider prompts.
- **Surgical Scope**: Only the two isolated Python plugin subprojects are changed.

## Technical Design

### Shared sanitizer

Compile `_LONE_SURROGATE_RE = re.compile(r"[\ud800-\udfff]")` once per plugin and implement
`sanitize_utf8(text)` by replacing matches with `"\ufffd"`. AGY also exposes
`dumps_utf8_bytes(obj)` that serializes with `ensure_ascii=False` and strictly encodes UTF-8
only after recursive/sanitized processing; bridge outputs that must be locale-proof use
`ensure_ascii=True` plus ASCII encoding.

### Claude plugin

- Add sanitizer in `backend.py` or a small shared module imported by backend/sdk/servicer,
  and sanitize `Scrubber.scrub()` so all scrubbed text is surrogate-free.
- Fix the context-limit constant and wrap `classify_exception()` in an outer
  `except BaseException` fallback with ASCII-safe message generation.
- Sanitize all protobuf string fields in `_event`, `_tool_event`, and `servicer.py` helpers.
- Replace the per-coroutine finalizer with a guarded synchronous `_finish_turn` shared by
  `_execute_turn`'s `finally:` and a `turn_task.add_done_callback` completion handler. Build
  and sanitize the result, use synchronous `put_nowait` inside `try/except BaseException`,
  degrade to an ASCII-safe internal result on failure, and always call `put_nowait(None)` in
  an inner `finally`. The done callback classifies a task cancelled before its first coroutine
  step and publishes exactly one terminal result plus `None`, preventing `RunTurn` hang.
- Use `errors="replace"` for proxy latin-1 text encoding and handshake certificate decoding;
  scrub before strict UTF-8 encoding in `_arguments_json` for both branches.

### AGY plugin

- Add `utf8_guard.py` with `sanitize_utf8` and `dumps_utf8_bytes`.
- Sanitize `classify_exception` with an outer `BaseException` fallback, all servicer protobuf
  constructors, SDK event/tool-result strings and arguments JSON, ACP session-update events
  and arguments, ACP bridge request/response JSON, and atomic hook config writes.
- Wrap `_handle_session_update` in `_stdout_loop` with `try/except Exception` so malformed
  updates do not terminate the reader.
- Harden `hook_bridge.py` with recursive surrogate scrubbing, ASCII JSON output to
  `sys.stdout.buffer`, and a static deny payload on any `BaseException`.
- Harden `mcp_stdio_bridge.py` with replacement UTF-8 decoding and malformed-JSON handling in
  `main()`.
- Apply the same synchronous `put_nowait` turn-finalizer guarantee as Claude.

## Verification

1. Run new tests first and confirm expected failures (red).
2. Implement fixes, sanitize all listed boundaries, and re-run targeted tests.
3. Run complete suites:
   - `(cd plugins/sofa-harness-claude && UV_PROJECT_ENVIRONMENT=/tmp/uv-venv uv run pytest -q)`
   - `(cd plugins/sofa-harness-agy && UV_PROJECT_ENVIRONMENT=/tmp/uv-venv uv run pytest -q)`
4. Confirm workspace has no `.venv` and only allowed paths changed.
5. Write `summary.md` and the required `/.sofa/artifacts/summary.md`.
