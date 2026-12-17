# Fix Issue #94 — AGY Plugin Tool Classification, Hook Protojson, Dual-Observer Cache & SDK Key Correlation

## Summary
Part A & C of GitHub Issue #94 in `plugins/sofa-harness-agy`: fix AGY tool classification and read-only blacklist gaps, make `hook_bridge.py` strictly protojson-compliant, advertise `supports_post_tool_context = False`, harden the 3-source dual-observer decision cache, and correlate SDK Key mode pre/post tool hooks.

## Requirements

### 1. Complete AGY tool classification & read-only blacklist
- Strip an optional `default_api:` tool-name prefix before classification, read-only blacklist checks, and signature normalization.
- `WRITE` tools and `_MUTATING_TOOL_NAMES`: add `write_to_file`, `replace_file_content`, `multi_replace_file_content`, `client_create_file`, `edit_notebook`, `notebook_edit`, `delete_directory`, `move`.
- `READ` tools: add `list_directory`, `search_directory`, `find_file`, `view_file_outline`, `view_code_item`, `view_content_chunk`, `command_status`, `read_terminal`, `read_notebook`, `read_url_content`, `search_web`, `list_resources`, `read_resource`, `tool_search`, `skill_lookup`.
- `classify_agy_tool` fallback: `tool_kind in ("read", "search", "fetch")` maps to `TOOL_CATEGORY_READ`.
- `EXEC` tools and `_MUTATING_TOOL_NAMES`: add `send_command_input`, `shell_exec`, `execute_notebook`, `notebook_execution`.
- Read-only mode must deny every mutating tool even when prefixed with `default_api:`; denied decisions must not poison the shared pre-decision cache for other invocations.

### 2. Strict `protojson` hooks & capability flag
- `_dispatch_post_tool_use` and the `_is_sofa_host_tool` short-circuit in `_dispatch_hook` when `event == "post_tool_use"` MUST output exactly `{}` (no `decision`, `additionalContext`, or `overwriteResult`).
- `_dispatch_pre_tool_use` MUST NOT emit `additionalContext`; allowed pre-tool hooks emit `{"decision":"allow"}`, denied hooks emit `{"decision":"deny","reason":...}`; all paths exit `0`.
- `AgentHarnessServicer.GetCapabilities` sets `supports_post_tool_context = False` uniformly while preserving container `DENY_FEEDBACK_MODE_INLINE` and host `DENY_FEEDBACK_MODE_BLIND`.

### 3. Three-source fail-closed `_DualObserverDecisionCache` & SDK Key correlation
- Distinct observer source tags: `"hook"`, `"acp_perm"`, `"acp_update"`.
- `_by_signature` entries are NOT evicted when only 2 sources have claimed; evict when all 3 sources have claimed, on `tool_call_update` completion (`completed`/`failed`), or on turn reset.
- `_normalized_tool_signature` strips `file:///` URI prefixes on path values and `default_api:` prefixes on tool names.
- In SDK Key mode (`backend.py`), persist fallback `call_id` and `command_preview` between pre- and post-tool hooks so `post_tool_use` receives the matching correlation fields.

## Acceptance Scenarios
1. `classify_agy_tool` and read-only checks classify all newly listed WRITE/READ/EXEC tools correctly, including `default_api:`-prefixed names.
2. Read-only mode rejects `write_to_file`, `replace_file_content`, and `multi_replace_file_content` (and prefixed variants) without caching an allow decision.
3. Every PostToolUse path returns exactly `{}` and exits 0.
4. PreToolUse allow output contains no `additionalContext`; deny output contains decision and reason.
5. `GetCapabilities` reports `supports_post_tool_context is False` in both isolated and host modes.
6. Identical-signature tool invocations with distinct hook/ACP call IDs are deduplicated across 3 observer sources until tool completion, then a subsequent invocation invokes the host gate again.
7. SDK Key mode pre/post hooks share fallback call ID and command preview.

## Non-Goals
- No changes outside `plugins/sofa-harness-agy/**` and `specs/fix-issue94-agy-plugin/**`.
- Shared `nib/session` changes are already upstream and out of scope.
