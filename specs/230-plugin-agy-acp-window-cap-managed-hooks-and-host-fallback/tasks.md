# Tasks — Slice 230

## Specification and Test-First

- [x] T001 Create `specs/230-plugin-agy-acp-window-cap-managed-hooks-and-host-fallback/{spec,plan,tasks}.md`.
- [x] T002 Write failing `tests/test_hook_bridge.py` tests for fail-closed exit 0, allow/deny, host-tool bypass, timeout, and PostToolUse context.
- [x] T003 Write failing `tests/test_acp_backend.py` tests for 1M -> 512K cap, root-session filtering, explicit window overrides, tool classification, managed hook installation, host-mode zero pollution, dual-stack and signature dedup, and parallel single-deny no-abort.
- [x] T004 Write failing `tests/test_servicer.py` tests for INLINE/BLIND capabilities, window forwarding, and `PostToolUseAck.additional_context` round-trip.

## Implementation

- [x] T005 Extend `backend.py` (`SessionOpenParams`, `TurnCallbacks`, `classify_agy_tool`) and keep SDK/servicer call sites compatible.
- [x] T006 Create `hook_bridge.py` with always-exit-0 Fail-Closed JSON behavior and loopback bridge `pre_tool_use` / `post_tool_use` calls.
- [x] T007 Update `acp_backend.py` for context-pressure calibration and root filtering, isolated-home managed hooks, host-mode zero pollution, dual-stack dedup, and no ordinary-deny `abort_turn()`.
- [x] T008 Update `servicer.py` for INLINE/BLIND capabilities, window params, tool category/preview, and post-tool additional context.

## Verification

- [x] T009 Run `(cd plugins/sofa-harness-agy && uv run pytest -v)` green.
- [x] T010 Run `go run ./scripts/check-go-quality.go` green.
- [x] T011 Write `/.sofa/artifacts/summary.md` and check off all tasks.
