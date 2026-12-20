# Feature Specification: Slice 248 — Pilot Claude Stateless Forwarder and Verify Acceptance

## Goal

Migrate `plugins/sofa-harness-claude/` to the v2 stateless-forwarder plugin protocol (`nib/harness/v2`), depending only on `nib-harness-sdk`, and prove the migration with `nib/harness/verify` acceptance (static audit + scenarios) wired into the Go integration test.

## Scope

- `plugins/sofa-harness-claude/pyproject.toml` (+ `uv.lock`): depend on local `nib-harness-sdk` wheel/source; remove old v1 proto generation.
- `plugins/sofa-harness-claude/src/sofa_harness_claude/*`:
  - Delete `handshake.py` and local v1 proto (`proto/sofa/harness/v1/*`).
  - Use `nib_harness_sdk` handshake (`NIB_HARNESS_PLUGIN`, protocol v2), `harness_pb2`/`harness_pb2_grpc`.
  - Implement `BaseHarnessServicer` from `nib_harness_sdk.servicer` with `OpenSession`/`RunTurn`/`GetCapabilities`.
  - Register full Claude builtin tool manifest in `GetCapabilities` (`expects_stream_start=False`, `protocol_version=2`).
  - Wire all tool hooks (`PreToolUse`, `PostToolUse`, `PostToolUseFailure` -> HOOK; `can_use_tool` -> PERMISSION; SDK stream -> STREAM) through `AsyncTurnForwarder` with raw `tool_use_id`, scrubbed `arguments_json`, `subagent_id`.
  - Remove stateless-violating local state (`_registered_tool_calls`, `_pending_tool_use_ids`, `_last_tool_use_id_by_name`, `_skipped_subagent_read_tool_ids`, `_blocks_read_only`, read-only deny blacklist).
  - Remove hardcoded `mcp__sofa__`, `SOFA_HARNESS_PLUGIN`, `HOST_MCP_SERVER_NAME='sofa'`; use `HostToolNamespace(params.host_tool_namespace)` and `scrub_plugin_env()`.
  - Emit `MODEL_STEP_STARTED` only for main-session assistant messages.
- `plugins/sofa-harness-claude/tests/*`: migrate v1 imports to v2 SDK, delete `test_handshake.py`, add tests for stateless forwarding / namespace / capability manifest.
- `internal/worker/runner/claude_plugin_integration_test.go`: update to v2 and run `nib/harness/verify` (`--provider-type anthropic`).
- Add Spec-First artifacts under `specs/248-pilot-claude-stateless-forwarder-and-verify-acceptance/`.

## Out of Scope

- `plugins/sofa-harness-codex/` and `plugins/sofa-harness-copilot/` (sibling isolation).

## Acceptance

- `uv run pytest` in `plugins/sofa-harness-claude` passes.
- `go test ./internal/worker/runner -run Claude` passes (integration builds plugin bundle + runs verify).
- Quality gates clean.
- `summary.md` written with `## Production Wiring` and `## Rerun & Compat Tests`.
