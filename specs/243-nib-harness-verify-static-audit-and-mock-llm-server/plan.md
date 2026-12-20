# 243 Implementation Plan

## Architecture

### `report.go`

- `CheckResult{Name, Code, Passed, Message, Remediation, Details}`
- `Report{Plugin, Phase, Passed, Checks []CheckResult}` with helpers:
  - `AddCheck`, `Failures`, `FormatText`, `FormatJSON`.
- Stable failure codes:
  - `launch_failed`, `protocol_version_mismatch`, `builtin_tools_empty`,
    `builtin_tools_duplicate`, `builtin_tools_unspecified`, `fork_unsupported_not_rejected`,
    `flush_ack_timeout`, `flush_ack_id_mismatch`, `clean_exit_failed`.

### `static_audit.go`

- `StaticAuditOptions` (plugin path, args, workdir, env, start/RPC/flush/exit timeouts).
- Executable resolution:
  - Reject empty path.
  - Resolve relative paths with `filepath.Abs` so `exec.CommandContext` never performs a PATH
    lookup for a relative local file.
  - On Windows, `.cmd`/`.bat` launchers are executed through `cmd.exe /c`; `.exe` or extensionless
    files are launched directly.
  - Preserve caller `PATH` and base environment (sanitized through the runtime host-env
    sanitizer) so wrapper scripts relying on interpreters work.
- Launch through the real go-plugin v2 AutoMTLS transport configured by
  `nib/harness/runtime.NewClientConfig` with `nib/sdk/go` `Handshake`/`PluginName` and a raw
  `harnessv2.AgentHarnessClient` dispense (needed because `GRPCClientOpener` keeps its v2 RPC
  client unexported), plus a custom go-plugin runner that records the real child exit status and
  whether a forced kill was required, so clean Shutdown exit code 0 is distinguished from crash or
  forced termination.
- Checks:
  1. `GetCapabilities`: `protocol_version == 2`, non-empty `builtin_tools`, duplicate tool names
     rejected, `TOOL_CATEGORY_UNSPECIFIED` rejected.
  2. Fork contract: when `supports_session_fork == false`, opening with non-empty
     `fork_from_session_id` must fail with `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY`.
  3. Idle session `Flush` returns a `FlushAck` with the same `flush_id` within 2 seconds.
  4. `CloseSession` + `Close` exits child cleanly (exit code 0, no forced kill), with forced
     cleanup on any failure/timeout.

### `mock_llm_server.go`

- `MockLLMServer` bound to `127.0.0.1:0` using `net/http`.
- Script: per-step deterministic responses (`ToolCalls`, `Reasoning`, `Text`, `StopReason`).
- Endpoints:
  - `POST /v1/responses` (OpenAI Responses SSE): `response.created`, `response.output_item.added`,
    `response.output_item.done`, `response.function_call_arguments.delta`,
    `response.function_call_arguments.done`, `response.completed` with complete schema fields
    (`sequence_number`, `response.created_at`, `parallel_tool_calls`, `tool_choice`, `tools`,
    `logprobs`, `function_call_arguments.done` `name`).
  - `POST /v1/chat/completions` (OpenAI Chat Completions SSE): role delta, reasoning/content
    deltas, concurrent tool_calls deltas with `index`, `finish_reason: "tool_calls"`, `[DONE]`.
  - `POST /v1/messages` (Anthropic Messages SSE): `message_start`, `content_block_start`
    (thinking/text/tool_use), `content_block_delta`, `content_block_stop`, `message_delta`
    (`stop_reason: "tool_use"`), `message_stop`.
- Thread-safe capture of every request (`protocol`, `path`, method, headers, raw body, parsed `BodyJSON`)
  and step advancement per protocol/conversation.
- Helper to construct base URL and to apply deterministic step scripts.

## Old-Path Parity Table

This slice is a new package (`nib/harness/verify`) with no pre-existing flags/callers/JSON fields.
All existing runtime/SDK contracts remain untouched:

| Existing Surface | Parity Requirement | Verification |
| --- | --- | --- |
| `nib/harness/runtime` opener/config/launch behavior | No modifications; verify uses exported APIs only | existing runtime tests + `go test ./nib/harness/runtime/...` |
| `nib/sdk/go` Serve/handshake/manifest behavior | No modifications; test stubs use real SDK | existing SDK tests + new static audit tests |
| `nib/harness/verify` public API | New package; `RunStaticAudit` returns report + failure codes | `static_audit_test.go` |
| Mock LLM wire schema | Standard OpenAI Responses/Chat + Anthropic Messages SSE fields preserved | `mock_llm_server_test.go` |

## Risks / Edge Cases

- Child process leak on audit timeout: force kill + reap must be guaranteed via `defer` cleanup.
- Relative executable path without separator must not resolve via PATH.
- Default launcher env must retain caller `PATH` for wrapper scripts.
- Clean exit detection must not confuse crash or forced kill with exit code 0.
- SSE schema completeness: `sequence_number` on every event, `created_at`, `parallel_tool_calls`,
  `tool_choice`, `tools`, `logprobs`, and `name` in `function_call_arguments.done`.
