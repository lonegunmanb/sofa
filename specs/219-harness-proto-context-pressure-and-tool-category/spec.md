# Slice 219 — Harness Proto Context Pressure, Tool Category, and Hook Tail Protocol

## Overview

Extend `proto/sofa/harness/v1/harness.proto` with the Stage 12b anti-amnesia protocol
fields, regenerate the Go and Python protobuf/gRPC bindings, and pass the new fields
through `nib/harness/runtime` without breaking any existing `PostToolUseHook` caller.

## Requirements

1. **Protobuf contract (`proto/sofa/harness/v1/harness.proto`)**
   - Add `DenyFeedbackMode` (`UNSPECIFIED = 0`, `INLINE = 1`, `BLIND = 2`) and
     `ToolCategory` (`UNSPECIFIED = 0`, `READ = 1`, `WRITE = 2`, `EXEC = 3`) enums.
   - Add `ContextPressure` message with `known = 1`, `current_context_tokens = 2`,
     `reported_window_tokens = 3`, `effective_auto_compact_limit = 4`, `fill_ratio = 5`.
   - Extend `GetCapabilitiesResponse` with `deny_feedback_mode = 10` and
     `supports_post_tool_context = 11`.
   - Extend `OpenSessionRequest` with `context_window_tokens = 21` and
     `auto_compact_token_limit = 22`.
   - Extend `PostToolUseAck` with `additional_context = 2`.
   - Extend `PreToolUseRequest` with `tool_category = 5` and `command_preview = 6`.
   - Extend `PostToolUseRequest` with `command_preview = 6`, `exit_code = 7`, and
     `has_exit_code = 8`.
   - Extend `SessionEventKind` with `SESSION_EVENT_KIND_CONTEXT_PRESSURE = 16` and
     `SESSION_EVENT_KIND_COMPACTION_COMPLETED = 17`.
   - Extend `SessionEvent` with `context_pressure = 14`.

2. **Generated bindings**
   - Regenerate `pkg/harnessplugin/v1/harness.pb.go` and
     `pkg/harnessplugin/v1/harness_grpc.pb.go` with the blueprint's exact `protoc` command.
   - Regenerate both Python plugin bindings with the blueprint's exact
     `uv run python -m grpc_tools.protoc` commands:
     `plugins/sofa-harness-claude` and `plugins/sofa-harness-agy`.
   - Pin the Python generator to each plugin's locked gRPC runtime:
     `grpcio-tools==1.86.0` for Claude (`grpcio==1.86.0`) and `grpcio-tools==1.85.4`
     for AGY (`grpcio==1.85.4`), so generated `GRPC_GENERATED_VERSION` imports cleanly
     under the committed lockfiles without modifying any manifest or lockfile.

3. **Go runtime domain and transport (`nib/harness/runtime`)**
   - Add `DenyFeedbackMode` (including `EffectiveInline()` where `UNSPECIFIED` and
     `INLINE` are inline and `BLIND` is not), `ToolCategory`, `PostToolUseOutput`,
     `PostToolUseContextHook`, and `ContextPressure`.
   - Add `Capabilities.DenyFeedbackMode` and `Capabilities.SupportsPostToolContext`.
   - Add `SessionConfig.ContextWindowTokens`, `SessionConfig.AutoCompactTokenLimit`, and
     `SessionConfig.PostToolUseContextHook`.
   - Add `PreToolUseInput.Category`, `PreToolUseInput.CommandPreview`,
     `PostToolUseInput.CommandPreview`, `PostToolUseInput.ExitCode`, and
     `PostToolUseInput.HasExitCode`.
   - Add `EventContextPressure` and `EventCompactionCompleted` after `EventBoardMessage`,
     plus `Event.ContextPressure *ContextPressure`.
   - Preserve `PostToolUseHook` (`func(context.Context, PostToolUseInput) error`) exactly.
     When both hooks are configured, `PostToolUseContextHook` takes precedence and its
     `AdditionalContext` is returned in `PostToolUseAck.AdditionalContext`; otherwise the
     legacy `PostToolUseHook` still runs.
   - `Open` rejects `AutoCompactTokenLimit > ContextWindowTokens` when both are positive
     before issuing any RPC, and forwards both values in `OpenSessionRequest`.
   - Map `GetCapabilitiesResponse` new fields, `PreToolUseRequest` category/preview,
     `PostToolUseRequest` preview/exit-code fields, and `SessionEvent` context-pressure and
     compaction events.

4. **Contract documentation and compatibility**
   - Update `docs/harness-plugin-contract.md` with the extended schema and backward
     compatibility notes (unknown `DenyFeedbackMode` defaults to inline; unknown/zero
     `ToolCategory` remains unspecified; existing hooks continue to work unchanged).
   - Do not modify `nib/session/**`, `internal/worker/**`, plugin business logic,
     `internal/spec/**`, or `internal/hcl/**`.
- Do not change plugin `pyproject.toml` or `uv.lock` files as part of this slice.
   - Keep `nib/harness/runtime` free of `sofa/internal/...`, `hcl`, `cty`, and `golden`.

## Acceptance Criteria

- `TestCapabilitiesDenyFeedbackAndPostToolContextMapping` verifies exact mapping for
  `UNSPECIFIED`, `INLINE`, and `BLIND` (including `EffectiveInline()`), and
  `SupportsPostToolContext`.
- `TestOpenSessionContextWindowValidationAndForwarding` verifies forwarding of
  `128000` / `115200` and local rejection before RPC when
  `AutoCompactTokenLimit > ContextWindowTokens`.
- `TestRunTurnContextPressureCompactionAndPostToolContextRoundTrip` verifies through the
  loopback plugin that `PreToolUseRequest{ToolCategory: EXEC, CommandPreview: "go test ./..."}`
  reaches `PreToolUseHook`, `PostToolUseContextHook` writes `AdditionalContext` into
  `PostToolUseAck.AdditionalContext`, the legacy `PostToolUseHook` still works when the
  context hook is unset, and both new session events map correctly.
- All acceptance commands pass:
  - `go test ./pkg/harnessplugin/... ./nib/harness/runtime/... -count=1`
  - `(cd plugins/sofa-harness-codex && go test ./... -count=1)`
  - `(cd plugins/sofa-harness-copilot && go test ./... -count=1)`
  - `(cd plugins/sofa-harness-claude && uv run pytest)`
  - `(cd plugins/sofa-harness-agy && uv run pytest)`
  - `go run ./scripts/check-go-quality.go`
- The generated `harness_pb2_grpc` modules import successfully under both locked plugin
  environments (`grpcio==1.86.0` for Claude and `grpcio==1.85.4` for AGY).
