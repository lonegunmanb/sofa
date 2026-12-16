# Slice 230 — `sofa-harness-agy` ACP Window Cap, Managed Hooks, Host Fallback

## Implementation

- Added `plugins/sofa-harness-agy/src/sofa_harness_agy/hook_bridge.py`: stdlib-only
  `python -m sofa_harness_agy.hook_bridge` entrypoint for AGY `hooks.json`. It
  dispatches `PreToolUse` / `PostToolUse` over the existing authenticated loopback
  bridge (`pre_tool_use` / `post_tool_use` ops, `SOFA_MCP_BRIDGE_TOKEN`), bypasses
  sofa host tools, maps allow/deny/modified arguments/additional context and
  `overwriteResult`, caps stdin/response at 4 MiB, and wraps all dispatch in
  `try/except BaseException` so every error path exits 0 with fail-closed deny JSON.
- Extended `backend.py`: `SessionOpenParams` now carries `context_window_tokens`
  and `auto_compact_token_limit`; `TurnCallbacks` carries `tool_category` /
  `command_preview` and returns `PostToolUseAck.additional_context` (with optional
  `exit_code`); pure `classify_agy_tool()` maps READ/WRITE/EXEC tools and extracts
  `command_preview` from `CommandLine` / `command`.
- Updated `acp_backend.py`: added `is_isolated_home_env()`,
  `resolve_window_settings()`, `compute_agy_context_pressure()` (explicit compact
  limit > explicit window > 512,000 cap when `agy acp` reports `size >= 1,000,000`
  > reported size), and root-session `usage_update` filtering with
  `ContextPressure` emission. Managed `hooks.json` is installed only in isolated
  HOME (`~/.gemini/antigravity/hooks.json` and `~/.gemini/config/hooks.json`),
  never inside `/workspace` or the host `~/.gemini`; explicit window overrides
  inject `AGY_CLI_AUTO_COMPACT_OVERRIDE`. The loopback bridge starts
  unconditionally and deduplicates hook + ACP observations by `tool_call_id` and
  normalized signature; ordinary single-tool denials no longer call `abort_turn()`,
  preserving concurrent allowed tools.
- Updated `servicer.py`: `GetCapabilities` reports `DENY_FEEDBACK_MODE_INLINE` +
  `supports_post_tool_context=True` in isolated HOME and
  `DENY_FEEDBACK_MODE_BLIND` + `False` in host mode; `OpenSession` forwards window
  fields with harness-options fallback; `RunTurn` forwards tool category, command
  preview, exit code, and round-trips `PostToolUseAck.additional_context`.

## Tests

- New `tests/test_hook_bridge.py`: fail-closed exit 0 for invalid JSON, closed
  control port, timeout, host `allow=False`, and post-tool socket failure;
  allow/deny, host-tool bypass, and PostToolUse context mapping.
- Extended `tests/test_acp_backend.py`: 1M -> 512K cap with `fill_ratio == 0.80`
  and sub-session filtering, explicit window overrides, tool classification,
  permission category/preview forwarding, isolated-HOME-only hook installation,
  host-mode zero pollution, dual-stack and different-ID signature dedup, parallel
  single-deny without `abort_turn()`, and start-time env/bridge/hook injection.
- Extended `tests/test_servicer.py`: INLINE/BLIND capabilities, host-mode zero
  pollution, `OpenSession` window forwarding, and tool category/preview plus
  `PostToolUseAck.additional_context` round-trip.

## Verification

- `(cd plugins/sofa-harness-agy && uv run pytest -v)` -> **41 passed**.
- `go run ./scripts/check-go-quality.go` -> **exit 0**.
- Scope: only `plugins/sofa-harness-agy/**` and
  `specs/230-plugin-agy-acp-window-cap-managed-hooks-and-host-fallback/**`.
