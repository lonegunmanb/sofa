# Plan — Slice 230

## Scope and Boundaries

Allowed write scope is `plugins/sofa-harness-agy/**` and this spec directory.
No Go production code or other plugins are modified. All changes are Python in
`src/sofa_harness_agy/{backend,acp_backend,servicer,hook_bridge}.py` and tests.

## Architecture

### Data and callback contracts (`backend.py`)

- Add `context_window_tokens: int = 0` and `auto_compact_token_limit: int = 0`
  to `SessionOpenParams` (defaults keep existing constructors compatible).
- Extend `TurnCallbacks.pre_tool_use` with optional `tool_category` and
  `command_preview`; change `post_tool_use` to return `str` (host
  `PostToolUseAck.additional_context`), still accepting optional
  `command_preview` and `exit_code`.
- Add pure `classify_agy_tool(tool_name, raw_input, tool_kind)` shared by ACP
  and SDK adapters. It maps READ/WRITE/EXEC tools and extracts
  `CommandLine`/`command` into a bounded `command_preview`.

### ACP backend (`acp_backend.py`)

- Pure helpers:
  - `_container_markers_present()` (monkeypatchable for host-mode tests) and
    `is_isolated_home_env(env)`.
  - `resolve_agy_window_limits(params)` with harness-options aliases.
  - `compute_agy_context_pressure(update, params)` implementing the exact
    priority: explicit compact limit > explicit context window > 512,000 for
    reported `size >= 1,000,000` > reported size.
  - `is_root_session_update(params, update, acp_session_id)` validating
    `sessionId` / `conversationId` / `rootConversationId`.
  - `build_managed_hooks_config(python_executable)` producing AGY's documented
    named-hook schema: `{"sofa-managed-gate": {"enabled": true,
    "PreToolUse": [{"matcher": "*", "hooks": [...]}], "PostToolUse": [...]}}`.
  - `install_managed_hooks(env, working_directory, python_executable)` writes
    both isolated-home hook paths atomically and refuses to write inside the
    workspace or in host mode.
- `AgyACPSession.start()`:
  - Start the loopback bridge unconditionally (host tools and/or hooks need it).
  - Build `child_env` from `os.environ` + `harness_env`.
  - If isolated, install managed hooks and inject bridge port/token, `PYTHONPATH`,
    and `SOFA_HOST_TOOL_NAMES` into `child_env`.
  - If an explicit window/limit is configured, inject
    `AGY_CLI_AUTO_COMPACT_OVERRIDE`.
  - In host mode, never write hooks; `self._managed_hooks_active = False`.
- Loopback bridge:
  - Keep `list`/`call` semantics for the MCP stdio bridge.
  - Add `pre_tool_use` and `post_tool_use` operations with token auth.
  - In-flight/cached decision maps keyed by `tool_call_id` and normalized
    `(tool_name, args_json)` signature dedup `pre_tool_use` and `post_tool_use`
    across hook_bridge and ACP `session/request_permission` paths.
  - `_handle_permission_request` uses cached/deduped decisions, labels
    category/preview, and never calls `abort_turn()` for ordinary denial.
  - `_handle_session_update` handles `usage_update` with root filtering and
    `ContextPressure`, passes tool category/preview in `tool_call`, dedups
    `post_tool_use`, and never calls `abort_turn()` on single-tool deny.

### Hook bridge (`hook_bridge.py`)

- Stdlib-only script usable as `python -m sofa_harness_agy.hook_bridge` or by
  path.
- Supports AGY payload fields (`hookEventName`, `toolCall {id,name,args}`,
  `result`, `error`) with snake_case/camelCase aliases.
- Bridge RPC over `127.0.0.1` with token and configurable timeout.
- Top-level `try/except BaseException` always writes one JSON line and exits 0.
- Host tools short-circuit to `{"decision":"allow"}`.
- PreToolUse maps host allow/deny/modified-arguments/additional-context to
  AGY's `decision` / `reason` / `overwrite` / `additionalContext` fields.
- PostToolUse maps host `additional_context` into `overwriteResult` appended to
  the tool output, else `{}`/allow.

### Servicer (`servicer.py`)

- `GetCapabilities` reports `DENY_FEEDBACK_MODE_INLINE` + 
  `supports_post_tool_context=True` in isolated home, or
  `DENY_FEEDBACK_MODE_BLIND` + `supports_post_tool_context=False` in host mode.
- `OpenSession` forwards window fields (with harness-options fallback) into
  `SessionOpenParams`.
- `_StreamTurnCallbacks.pre_tool_use` populates `PreToolUseRequest.tool_category`
  and `command_preview`; `post_tool_use` populates preview/exit-code fields and
  returns `PostToolUseAck.additional_context`.

## TDD Order

1. Add `tests/test_hook_bridge.py` covering fail-closed exit 0, allow/deny,
   host-tool bypass, and PostToolUse context.
2. Extend `tests/test_acp_backend.py` with 512K cap/filter, explicit override,
   tool classification, managed hook installation vs host zero pollution,
   dual-stack and different-ID signature dedup, and concurrent single-deny
   no-abort tests.
3. Extend `tests/test_servicer.py` with capabilities INLINE/BLIND, window
   forwarding, and `PostToolUseAck.additional_context` round-trip.
4. Add hook bridge timeout coverage and run tests red, implement minimal
   production code, rerun green, refactor.

## Constitution Check

- Spec-First: this directory precedes production edits.
- TDD: failing tests precede implementation.
- Pure core boundaries: classification, window math, and env detection are pure
  helpers; subprocess/network boundaries stay inside the plugin adapter.
- Runtime enforcement: hook fail-closed exit 0 and host-mode zero pollution are
  tested deterministically.
- Scope: only `plugins/sofa-harness-agy/**` and `specs/230-*`.

## Complexity Tracking

No Go production code is changed; `.golangci.yml` funlen/gocognit gates are
unaffected. New Python helpers are split into small functions (<80 lines) to
keep behavior testable and readable.
