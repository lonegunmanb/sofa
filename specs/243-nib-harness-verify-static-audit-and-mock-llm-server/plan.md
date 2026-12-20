# 243 Implementation Plan

## Architecture

### `report.go`

- `CheckResult{Name, Code, Passed, Message, Remediation, Details}`
- `Report{Plugin, Phase, Passed, Checks []CheckResult}` with helpers:
  - `AddCheck`, `Failures`, `FormatText`, `FormatJSON`.
- Stable failure codes:
  - `launch_failed`, `protocol_version_mismatch`, `builtin_tools_empty`,
    `builtin_tools_duplicate`, `builtin_tools_unspecified`, `builtin_tools_invalid_name`,
    `fork_unsupported_not_rejected`, `flush_ack_timeout`, `flush_ack_id_mismatch`,
    `close_session_failed`, `clean_exit_failed`.

### `static_audit.go`

- `StaticAuditOptions` (plugin path, args, workdir, model, env, start/RPC/flush/exit timeouts).
  `FlushTimeout` is clamped to the fixed 2-second protocol ceiling (shorter caller deadlines are
  preserved); `Model` defaults to a non-empty audit model and is populated on both `OpenSession`
  probes along with session identity/working directory.
- Launch routes through the mandated runtime v2 opener: `nib/harness/runtime.NewRunnerOpener`
  builds the owner config, performs the v1-to-v2 AutoMTLS negotiation, creates the owned short
  socket directory (runtime `createPluginSocketDirWithBudget`, 60-character budget for the nested
  `plugin-dir`/`plugin` socket path with `/tmp` fallback), and runs the custom go-plugin runner
  that records real child exit status and forced-kill state. Verify consumes
  `opener.RPCClientV2()` for raw v2 RPC probes and `opener.Close()` for shutdown, with no direct
  go-plugin client construction or `UnixSocketConfig` shim in verify. Startup honors caller
  context cancellation. Forced cleanup owns and terminates the launched process tree (Linux
  `/proc/<pid>/stat` descendant walk killed deepest-first before group/root; other POSIX process
  group; Windows `taskkill /T /F`) with bounded fallback; Windows `.cmd`/`.bat` launchers use
  `cmd.exe /d /s /c ""script" "args""` quoting.
- Executable resolution:
  - Reject empty path.
  - Resolve relative paths with `filepath.Abs` so `exec.CommandContext` never performs a PATH
    lookup for a relative local file.
  - On Windows, `.cmd`/`.bat` launchers are executed through `cmd.exe /c`; `.exe` or extensionless
    files are launched directly.
  - Preserve caller `PATH` and base environment (sanitized through the runtime host-env
    sanitizer) so wrapper scripts relying on interpreters work.
- Launch through the runtime `GRPCClientOpener` and its raw v2 `harnessv2.AgentHarnessClient`
  accessor, with the custom runner recording whether clean Shutdown exit code 0 is distinguished
  from crash or forced termination.
- Checks:
  1. `GetCapabilities`: `protocol_version == 2`, non-empty `builtin_tools`, non-empty tool names,
     duplicates rejected, only `READ`/`WRITE`/`EXEC`/`META` categories accepted
     (`UNSPECIFIED`/unknown rejected).
  2. Fork contract: when `supports_session_fork == false`, opening with non-empty
     `fork_from_session_id` must fail with `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY`.
  3. Idle session `Flush` returns a `FlushAck` with the same `flush_id` within 2 seconds, and
     `CloseSession` reports both transport and structured response errors while process cleanup and
     clean-exit verification stay independent.
  4. `CloseSession` + `Close` exits child cleanly (exit code 0, no forced kill), with process-tree
     forced cleanup on any failure/timeout.

### `mock_llm_server.go`

- `MockLLMServer` bound to `127.0.0.1:0` using `net/http`.
- Script: per-step deterministic responses (`ToolCalls`, `Reasoning`, `Text`, `StopReason`).
- Endpoints:
  - `POST /v1/responses` (OpenAI Responses SSE): `response.created`, `response.output_item.added`,
    `response.output_item.done`, `response.function_call_arguments.delta`,
    `response.function_call_arguments.done`, `response.completed` with complete schema fields
    (`sequence_number`, `response.created_at`, `parallel_tool_calls`, `tool_choice`, `tools`,
    `logprobs`, `function_call_arguments.done` `name`). Reasoning summaries emit
    `response.reasoning_summary_part.added` / `.done` around summary text events; consecutive
    responses get distinct `resp_mock_<n>` IDs and echo `previous_response_id`.
  - `POST /v1/chat/completions` (OpenAI Chat Completions SSE): role delta, reasoning/content
    deltas, concurrent tool_calls deltas with `index`, `finish_reason: "tool_calls"`; honors
    `stream_options.include_usage` with `usage: null` on chunks and a terminal usage chunk with
    empty `choices` before `[DONE]`.
  - `POST /v1/messages` (Anthropic Messages SSE): `message_start`, `content_block_start`
    (thinking/text/tool_use), `content_block_delta` (thinking blocks emit a deterministic
    `signature_delta` immediately before `content_block_stop`), `content_block_stop`,
    `message_delta` (`stop_reason: "tool_use"`), `message_stop`.
- Thread-safe capture of every request (`protocol`, `path`, method, headers, raw body, parsed `BodyJSON`)
  and step advancement per protocol/conversation.
- Helper to construct base URL and to apply deterministic step scripts.

## Old-Path Parity Table

This slice is a new package (`nib/harness/verify`) with no pre-existing flags/callers/JSON fields.
All existing runtime/SDK contracts remain untouched:

| Existing Surface | Parity Requirement | Verification |
| --- | --- | --- |
| `nib/harness/runtime` opener/config/launch behavior | Additive only: exported `NewRunnerOpener` and `GRPCClientOpener.RPCClientV2()` preserve all existing opener/relaunch/container behavior and the Cmd-path 80-character socket limit; runner path uses nested-path-safe 60-character budget with `/tmp` fallback | existing runtime tests + `go test ./nib/harness/runtime/...` + `TestRunStaticAudit_DeepTempDirSocketFallback` |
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
