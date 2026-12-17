# Tasks — Issue #94 AGY Plugin Fixes

- [x] T001 Author `spec.md`, `plan.md`, `tasks.md` under `specs/fix-issue94-agy-plugin/`.
- [x] T002 Expand AGY READ/WRITE/EXEC tool sets and `default_api:` normalization in `backend.py`.
- [x] T003 Add read/search/fetch kind fallback to READ in `classify_agy_tool`.
- [x] T004 Persist SDK Key mode fallback call ID and command preview for post-tool hooks.
- [x] T005 Expand `_MUTATING_TOOL_NAMES` and normalize `default_api:` in `acp_backend.py` read-only checks.
- [x] T006 Split observer source tags and harden `_DualObserverDecisionCache` eviction semantics.
- [x] T007 Normalize `file:///` path values and `default_api:` tool names in `_normalized_tool_signature`.
- [x] T008 Make `hook_bridge.py` PostToolUse strictly output `{}` and PreToolUse omit `additionalContext`.
- [x] T009 Set `supports_post_tool_context = False` uniformly in `servicer.py`.
- [x] T010 Update existing tests for strict protojson and capability flag.
- [x] T011 Add regression tests for new tool classification, read-only protection, PostToolUse `{}`, and 3-source cache behavior.
- [x] T012 Run `cd plugins/sofa-harness-agy && uv run pytest -q` and verify 100% pass.
- [x] T013 Write `summary.md` in the artifact directory and `/.sofa/artifacts/summary.md`.
