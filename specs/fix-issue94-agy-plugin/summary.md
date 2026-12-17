# Issue #94 AGY Plugin Fix Summary

## Changed files
- `plugins/sofa-harness-agy/src/sofa_harness_agy/backend.py`
  - Added complete AGY READ/WRITE/EXEC tool sets, including all newly required AGY names.
  - Added `strip_agy_tool_prefix` and normalized optional `default_api:` prefixes before classification.
  - Added fallback `read`/`search`/`fetch` tool-kind mapping to `TOOL_CATEGORY_READ`.
  - Persisted SDK Key mode active/fallback `call_id` and `command_preview` so `post_tool_use` matches the pre-tool hook.
- `plugins/sofa-harness-agy/src/sofa_harness_agy/acp_backend.py`
  - Derived `_MUTATING_TOOL_NAMES` from the canonical WRITE/EXEC sets plus `generate_image`; read-only denial strips `default_api:` first.
  - Split observer sources into `hook`, `acp_perm`, and `acp_update`.
  - Kept `_by_signature` entries through 2 claims; evict only when all 3 sources claim, on `tool_call_update` completion, or on turn reset.
  - Normalized signatures by stripping `default_api:` tool prefixes and `file:///` URI prefixes on path values.
- `plugins/sofa-harness-agy/src/sofa_harness_agy/hook_bridge.py`
  - PostToolUse (including host-tool short-circuit and bridge failures) strictly returns `{}`.
  - PreToolUse drops `additionalContext`, returns `{"decision":"allow"}` or `{"decision":"deny","reason":...}`, and always exits 0.
- `plugins/sofa-harness-agy/src/sofa_harness_agy/servicer.py`
  - `GetCapabilities` sets `supports_post_tool_context = False` uniformly while preserving isolated `INLINE` and host `BLIND` deny feedback modes.
- Tests: updated `test_hook_bridge.py` and `test_servicer.py`; added regression coverage in `test_acp_backend.py` for classification, read-only protection without `_pre_cache` poisoning, strict `{}` PostToolUse, 3-source cache dedup/eviction, and SDK Key call correlation.

## Verification
- `cd plugins/sofa-harness-agy && UV_PROJECT_ENVIRONMENT=/tmp/uv-venv uv run pytest -q`
- Result: `47 passed` (100%).
