# Tasks: Issue #98 Step 3 — Python Plugin UTF-8 and Turn-Queue Hardening

- [x] T001 Author `spec.md`, `plan.md`, and this `tasks.md` under `specs/fix-issue98-python-plugins-utf8/`.
- [x] T002 Add failing Claude regression tests for context-limit classification, lone-surrogate `RunTurn`, `_arguments_json` normal/truncated branches, and `AbortTurn` finalizer completion.
- [x] T003 Implement Claude surrogate sanitization, context-limit fix, outer classification fallback, scrubber hardening, protobuf sanitization, proxy/handshake decoding hardening, and synchronous turn finalizer.
- [x] T004 Add failing AGY regression tests for UTF-8 sanitization, ACP loop resilience, abort finalizer completion, locale-proof fail-closed hook bridge, and MCP malformed JSON resilience.
- [x] T005 Implement AGY `utf8_guard.py`, classification/servicer/backend/ACP sanitization, the `_stdout_loop` update guard, hook bridge ASCII fail-closed output, MCP bridge resilience, and synchronous turn finalizer.
- [x] T006 Run both full pytest suites with `UV_PROJECT_ENVIRONMENT=/tmp/uv-venv uv run pytest -q`, confirm 100% pass, and record evidence.
- [x] T007 Write the concise change summary and `/.sofa/artifacts/summary.md`, then mark all tasks complete.
- [x] T008 (QC-001) Add immediate pre-start `AbortTurn` regressions for both plugins and implement a guarded synchronous finisher invoked from a task completion callback so cancellation before `_execute_turn` starts emits exactly one terminal result and `None`.
