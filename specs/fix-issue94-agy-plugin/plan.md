# Plan — Issue #94 AGY Plugin Fixes

## Scope & Isolation
- Writable scope: `plugins/sofa-harness-agy/**` and `specs/fix-issue94-agy-plugin/**`.
- No Go core, `nib/`, or sibling plugin edits.

## Implementation Steps
1. **Tool classification (`backend.py`)**
   - Add shared `strip_agy_tool_prefix` helper for optional `default_api:`.
   - Expand `_AGY_READ_TOOL_NAMES`, `_AGY_WRITE_TOOL_NAMES`, `_AGY_EXEC_TOOL_NAMES`; add `_AGY_READ_TOOL_KINDS`.
   - Make `classify_agy_tool` normalize names first and map read/search/fetch kinds to READ.
   - In `GoogleAntigravitySession._build_hooks`, persist fallback `call_id` and `command_preview` in session state so post-tool hooks forward both.
2. **Read-only blacklist (`acp_backend.py`)**
   - Build `_MUTATING_TOOL_NAMES` from the canonical write/exec sets plus `generate_image`.
   - Normalize tool names before read-only denial and signature generation.
3. **Hook bridge (`hook_bridge.py`)**
   - PostToolUse dispatch always returns `{}` after notifying the bridge (best effort on errors).
   - Host-tool short-circuit returns `{}` for post events, `{"decision":"allow"}` for pre events.
   - PreToolUse allow/deny returns strict `{decision, reason?}` only; remove `additionalContext`.
4. **Capabilities (`servicer.py`)**
   - Always set `supports_post_tool_context=False`; keep isolated/host deny feedback mode.
5. **Dual-observer cache (`acp_backend.py`)**
   - Split source tags into `hook`, `acp_perm`, `acp_update`.
   - Keep entries in `_by_signature` until 3 sources claim or explicit completion/reset; add `evict(call_id, signature)` called on `tool_call_update` completion for both pre and post caches.
   - Normalize signatures by stripping `default_api:` tool prefix and `file:///` path prefixes on path keys.
6. **Tests**
   - Align `test_servicer.py` and `test_hook_bridge.py` with strict protojson and `supports_post_tool_context=False`.
   - Add regression tests for expanded classification, read-only protection/no cache poisoning, strict `{}` PostToolUse, and 3-source cache dedup/eviction.

## Verification
- `cd plugins/sofa-harness-agy && uv run pytest -q` (with `UV_PROJECT_ENVIRONMENT=/tmp/uv-venv`).

## Constitution Check
- Spec-first artifacts authored before production edits.
- Red-Green-Refactor: regression tests added and run.
- No unrelated subsystem changes; plugin isolation respected.
