# Issue #98 Step 3 Summary — Python Plugin UTF-8 and Turn-Queue Hardening

## Outcome

Completed the Python harness plugin hardening for `plugins/sofa-harness-claude` and
`plugins/sofa-harness-agy` under the parallel-sibling isolation boundary.

## Claude Plugin

- Added compiled lone-surrogate sanitization in `utf8_guard.py` and wired it through
  `Scrubber.scrub()`, exception classification, event/tool-event construction, all servicer
  protobuf boundaries, and nested protobuf messages.
- Fixed `ERROR_CATEGORY_CONTEXT_LENGTH` to `ERROR_CATEGORY_CONTEXT_LIMIT` and added an
  ASCII-safe `ERROR_CATEGORY_INTERNAL` fallback when exception classification itself fails.
- Hardened `_arguments_json()` in both normal and over-limit truncation branches so strict
  UTF-8 encoding cannot raise on lone surrogates.
- Hardened proxy latin-1 status/header encoding and handshake client-certificate decoding with
  replacement handling.
- Replaced awaitable turn-finalizer queue writes with a guarded synchronous `_finish_turn`
  shared by `_execute_turn` and a task completion callback, including an ASCII-safe
  internal-result fallback and an unconditional terminal `None` sentinel. Cancellation before
  the execution task's first coroutine step now publishes exactly one terminal error result
  and `None`, so `RunTurn` cannot hang or retain the session lock.

## AGY Plugin

- Added `utf8_guard.py` with `sanitize_utf8`, recursive JSON sanitization,
  `dumps_utf8_bytes`, and protobuf string sanitization.
- Sanitized exception classification (with outer `BaseException` fallback), backend events,
  tool results/arguments, ACP atomic JSON writes, bridge payloads, ACP session updates,
  servicer protobuf constructors, and turn outcomes.
- Moved ACP pre-tool argument serialization into the fail-closed `try` block and guarded
  `_handle_session_update` in `_stdout_loop` so malformed updates cannot kill the reader.
- Hardened `hook_bridge.py` to decode with replacement, recursively scrub decision payloads,
  emit ASCII JSON directly to `sys.stdout.buffer`, and write a static fail-closed deny payload
  on serialization failure.
- Hardened `mcp_stdio_bridge.py` with replacement decoding and malformed-JSON recovery inside
  `main()` so the request loop stays alive.
- Applied the same guarded synchronous `_finish_turn` and task completion callback as the
  Claude plugin, with an ASCII-safe internal error fallback and terminal `None` sentinel for
  both in-flight and pre-start cancellation.

## Regression Coverage

- Added `plugins/sofa-harness-claude/tests/test_issue98_utf8_hardening.py` covering context-limit
  classification, hostile-exception fallback, scrubber sanitization, event/tool-event and
  argument sanitization, lone-surrogate `RunTurn`, abort/finalizer queue guarantees, and
  immediate abort before the execution task's first coroutine step.
- Added `plugins/sofa-harness-agy/tests/test_issue98_utf8_hardening.py` covering UTF-8 guard
  helpers, classification fallback, ACP atomic writes/session updates, malformed ACP update
  resilience, SDK event/outcome sanitization, abort finalizer behavior, immediate pre-start
  abort, locale-proof fail-closed hook bridge output, and malformed-JSON MCP bridge resilience.

## Verification

- `(cd plugins/sofa-harness-claude && UV_PROJECT_ENVIRONMENT=/tmp/uv-venv uv run pytest -q)`:
  **162 passed**
- `(cd plugins/sofa-harness-agy && UV_PROJECT_ENVIRONMENT=/tmp/uv-venv uv run pytest -q)`:
  **60 passed**
- Confirmed no `.venv` directory exists under `/workspace`.
