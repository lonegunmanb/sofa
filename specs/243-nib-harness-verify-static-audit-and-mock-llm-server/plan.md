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
  with `OpenerOptions{V2Only: true}` explicitly selecting the v2 AutoMTLS handshake (so a
  dual-protocol executable that serves v1 and v2 based on its handshake cookie is not accepted as
  v1 and then rejected for lacking a v2 client; default `V2Only: false` keeps existing callers'
  v1-first-to-v2 negotiation unchanged). It creates the owned short socket directory (runtime
  `createPluginSocketDirWithBudget`, 60-character budget for the nested
  `plugin-dir`/`plugin` socket path with `/tmp` fallback), and runs the custom go-plugin runner
  that records real child exit status and forced-kill state. Verify consumes
  `opener.RPCClientV2()` for raw v2 RPC probes and `opener.Close()` for shutdown, with no direct
  go-plugin client construction or `UnixSocketConfig` shim in verify. Startup honors caller
  context cancellation. On Unix, every launch runs in a dedicated per-audit supervisor subprocess
  (re-executed from the verify binary via the `SOFA_VERIFY_SUPERVISOR` control/status FD protocol)
  that has no unrelated caller children, so ownership signaling and reaping are tied strictly to
  the audit launch and unrelated host children are never killed or reaped. The supervisor owns the
  plugin launcher in its own process group: on Linux it enables `PR_SET_CHILD_SUBREAPER` (restored
  on release), tracks root start time and PID identities, scans `/proc/<pid>/stat` for descendants,
  adopted direct children, and process-group members even after the launcher exits, supplements
  with unique `SOFA_VERIFY_PROCESS_TOKEN` `/proc/<pid>/environ` matches, reaps non-root adopted
  zombies with non-blocking `wait4`, and verifies disappearance in a bounded loop. Darwin/other
  POSIX supervisors combine process-group/root signals with available process enumeration and
  platform marker lookup (`kern.proc.all`/`kern.procargs2` or `ps`); Windows keeps host Job Objects
  (`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`) with `taskkill /T /F` fallback. The custom runner exposes
  `ForceStop` and records both forced root kills and repaired surviving descendants so `clean_exit`
  fails when ordinary shutdown leaves provider/helper children.
  Windows `.cmd`/`.bat` launchers use `cmd.exe /d /s /c ""script" "args""` quoting.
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
| `nib/harness/runtime` opener/config/launch behavior | Additive only: exported `NewRunnerOpener`, `GRPCClientOpener.RPCClientV2()`, and `OpenerOptions.V2Only` preserve all existing opener/relaunch/container behavior and the Cmd-path 80-character socket limit; default (`V2Only: false`) keeps v1-first-to-v2 negotiation, while `V2Only: true` selects the v2 handshake exclusively; runner path uses nested-path-safe 60-character budget with `/tmp` fallback | existing runtime tests + `TestNewClientConfigProtocolSelection` + `go test ./nib/harness/runtime/...` + `TestRunStaticAudit_DeepTempDirSocketFallback` + `TestRunStaticAudit_DualProtocolExecutableSelectsV2` |
| `nib/sdk/go` Serve/handshake/manifest behavior | No modifications; test stubs use real SDK | existing SDK tests + new static audit tests |
| `nib/harness/verify` public API | New package; `RunStaticAudit` returns report + failure codes; timeout/failure cleanup exposes audit runner `ForceStop`. On Unix each audit launch is isolated in a dedicated supervisor subprocess with no unrelated caller children; Linux combines `/proc` process-group/descendant scans independent of leader lifetime, `PR_SET_CHILD_SUBREAPER` adoption with non-blocking `wait4` reap, unique launch env-marker scan, and bounded disappearance checks, while Darwin/other POSIX use group/root signaling plus available process enumeration/marker lookup and Windows uses Job Objects with `taskkill /T /F` fallback. Wrapper-spawned, allowlisted-environment, orphaned, detached/reparented, and provider workers are reaped; unrelated caller subprocesses started during the audit survive; concurrent audits use independent ownership and honor caller context deadlines; surviving descendants fail `clean_exit` | `static_audit_test.go` (`TestRunStaticAudit_WrapperTimeoutReapsLaunchedChild`, `TestRunStaticAudit_OrphanedWorkerReapedOnTimeout`, `TestRunStaticAudit_WrapperRealPluginWorkerReapedOnTimeout`, `TestRunStaticAudit_DetachedOrphanWorkerReapedOnTimeout`, `TestRunStaticAudit_DetachedWaitingWrapperTimeoutReapsWorker`, `TestRunStaticAudit_AllowlistedOrphanSameGroupReapedOnTimeout`, `TestRunStaticAudit_AllowlistedOrphanDetachedReapedOnTimeout`, `TestRunStaticAudit_GracefulShutdownLiveProviderFailsAndReaps`, `TestRunStaticAudit_UnrelatedCallerChildSurvivesDuringAudit`, `TestRunStaticAudit_ConcurrentAuditRespectsContextDeadline`) |
| Mock LLM wire schema | Standard OpenAI Responses/Chat + Anthropic Messages SSE fields preserved | `mock_llm_server_test.go` |

## Risks / Edge Cases

- Child process leak on audit timeout or graceful shutdown, including wrapper-spawned workers
  with allowlisted environments, workers in the owned process group after the leader is reaped,
  detached/reparented workers, and provider children left after normal root exit: Unix launches
  are isolated in a dedicated per-audit supervisor subprocess so ownership is never inferred from
  unrelated host children. Linux combines independent process-group tracking, `/proc` PPID/identity
  scans, subreaper adoption, environment-marker scanning, and non-root `wait4` reaping; Darwin/other
  POSIX combine group/root signals with process enumeration and marker lookup; cleanup is bounded
  and surviving descendants force `clean_exit` failure even when the root exited with code 0.
- Relative executable path without separator must not resolve via PATH.
- Default launcher env must retain caller `PATH` for wrapper scripts.
- Clean exit detection must not confuse crash or forced kill with exit code 0.
- SSE schema completeness: `sequence_number` on every event, `created_at`, `parallel_tool_calls`,
  `tool_choice`, `tools`, `logprobs`, and `name` in `function_call_arguments.done`.
