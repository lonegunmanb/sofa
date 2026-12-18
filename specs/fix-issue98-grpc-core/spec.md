# Feature Specification: Issue #98 Steps 1 & 2 — Shared Go gRPC UTF-8 Safety Net and Host/Worker Core Fixes

**Feature Directory**: `specs/fix-issue98-grpc-core/`

## Context

Protobuf string fields require valid UTF-8. Raw process output, diagnostics, arbitration diffs,
external-tool output, and host/worker status messages can contain invalid UTF-8 bytes, causing gRPC
marshaling failures such as `grpc: error while marshaling: string field contains invalid UTF-8`.
This slice adds a shared, dependency-light Go safety net (`pkg/grpcutf8`) and applies tiered
source-level handling: fail-fast validation for control/path/ID/filter/URL/credential fields, and
lossless-on-valid sanitization for free-form text.

## User Stories & Requirements

### US-1 — Clone-on-Dirty Shared UTF-8 Safety Net (`pkg/grpcutf8`)

- **FR-1** `pkg/grpcutf8` MUST depend only on the Go standard library,
  `google.golang.org/grpc/...`, and `google.golang.org/protobuf/...` (zero `internal/...` or
  `nib/...` imports) so external Go plugins build under `-mod=readonly`.
- **FR-2** `ValidUTF8(msg proto.Message) bool` MUST be a pure, read-only, zero-allocation recursive
  check. It MUST return `true` immediately when `msg == nil` or `!msg.ProtoReflect().IsValid()`
  (typed-nil pointers and read-only default singletons). It MUST inspect scalar strings, repeated
  strings, `map<string, *>` keys, `map<*, string>` values, and nested messages/oneofs, while skipping
  `bytes` fields.
- **FR-3** `SanitizeClone(msg proto.Message) proto.Message` MUST return `msg` unchanged when
  `ValidUTF8(msg)` is true. Only on the dirty slow path may it call `proto.Clone(msg)` and replace
  invalid UTF-8 on the clone with `strings.ToValidUTF8(..., "\uFFFD")`. A dirty shared message MUST
  never be mutated in place.
- **FR-4** Map sanitization MUST NOT mutate a `protoreflect.Map` during `Range`. Dirty keys MUST be
  collected, sorted by raw key bytes, deleted after `Range`, and re-inserted with sanitized keys
  without overwriting a pre-existing valid key in the original map. Collisions among dirty keys MUST
  resolve deterministically.
- **FR-5** Outbound-only interceptors MUST exist: `UnaryClientInterceptor`,
  `StreamClientInterceptor` (wrapping requests and `ClientStream.SendMsg`),
  `UnaryServerInterceptor`, and `StreamServerInterceptor` (wrapping responses,
  `ServerStream.SendMsg`, and sanitizing non-UTF-8 `grpc/status` error messages and `Details`). Raw
  wire fallback sanitization of status `Any` details MUST enforce the same valid-key precedence and
  deterministic dirty-key ordering as in-memory map sanitization.
- **FR-6** Interceptors MUST be registered through `grpc.ChainUnaryInterceptor` /
  `grpc.ChainStreamInterceptor` on servers and `grpc.WithChainUnaryInterceptor` /
  `grpc.WithChainStreamInterceptor` on clients in:
  - `pkg/harnessplugin/plugin.go` (`Serve` `GRPCServer` callback and `serveContainerTCP`)
  - `nib/harness/runtime/client.go` (`baseClientConfig` and `NewOpenerFromClientConfig`)
  - `nib/worker/executor/process/{plugin,runtime}.go`
  - `cmd/sofa-executor/main.go`
- **FR-7** `sanitizeHostTurnFrame` MUST remain before the client stream interceptor so WSL
  UTF-16LE NUL-padded output is still decoded by `SanitizeProcessOutput`. It MUST also sanitize
  `PostToolUseAck.AdditionalContext`.

### US-2 — Tiered Validation and Free-Text Sanitization (`nib/harness/runtime`)

- **FR-8** Control/path/ID/tool-filter/URL/credential/env-key strings MUST be validated with
  `utf8.ValidString` and fail immediately with a validation error (no silent `\uFFFD` substitution)
  in `GRPCClientOpener.Open` and `GRPCSession.{ReadMCPResource,Abort,Resume,Close}`, including
  direct `NewGRPCClientOpener` clients.
- **FR-9** Free-form fields (`SystemPrompt`, `HostToolSpec.Description`, and outgoing
  `HostTurnFrame` payloads) MUST be sanitized before transmission. Valid UTF-8 MUST remain
  byte-identical.
- **FR-10** `nib.executor.v1` free-form observability/prompt fields (`Heartbeat.message`,
  `Progress.message`, `Cancel*/Pause*.reason`, `RegisterSessionResponse.reason`,
  `Decision.prompt`, `AnswerDecisionRequest.prompt`) MUST be sanitized at the source while control
  identifiers (`key`, `blob_key`, `digest`, `expected_sha256`, `task_id`, `lease_id`) remain strict.
  Executor gRPC boundaries MUST reject invalid UTF-8 in all non-free-text control strings with
  `InvalidArgument` before the generic sanitizer runs, so no malformed identifier can be rewritten
  into a different valid identifier.

### US-3 — Host/Worker Source Hardening

- **FR-11** `runWorkspaceGitDiff` MUST wrap its output in `strings.ToValidUTF8(..., "\uFFFD")`
  without backing up byte length so the `limit+1` truncation sentinel keeps `len > limit` and
  `truncated == true`; if invalid-byte collapsing shrinks the sanitized prefix to `<= limit`, it
  MUST restore a valid UTF-8 length sentinel above `limit` so the fresh-QC truncation warning is
  never suppressed.
- **FR-12** `internal/session/arbitration_prompts.go:truncateUTF8` MUST sanitize first and back up
  from a multi-byte boundary in O(1).
- **FR-13** `collectHandoffDiff`, `collectHandoffCommits`, and `truncateProbeText` MUST sanitize
  with `strings.ToValidUTF8(..., "\uFFFD")`.
- **FR-14** `defaultActionContainerExec` MUST sanitize captured stdout/stderr with
  `sandboxruntime.SanitizeProcessOutput`.
- **FR-15** `nib/tool/runtime/executor.go` MUST sanitize `external_tool` LLM output text with
  `strings.ToValidUTF8(..., "\uFFFD")`.

## Acceptance Scenarios

1. A shared dirty proto request is passed concurrently through client/server interceptors under
   `go test -race`; every caller sees valid UTF-8 on the wire while the original struct remains
   byte-for-byte unchanged.
2. A typed-nil proto message is checked/sanitized without panic.
3. A `map<string, string>` containing an invalid key that sanitizes onto an existing valid key
   never overwrites the valid entry, and multiple dirty keys resolve deterministically.
4. A server returning a status error with invalid UTF-8 message/details transmits sanitized valid
   UTF-8 status data.
5. `OpenSession` with invalid UTF-8 in `WorkingDirectory`, `SessionID`, or `ExcludedTools`, and
   `ReadMCPResource` with an invalid `URI`, fail immediately with a validation error and issue no
   RPC.
6. `truncateUTF8`, `runWorkspaceGitDiff`, `truncateProbeText`, `PostToolUseAck.AdditionalContext`,
   `defaultActionContainerExec`, and `external_tool` output all produce valid UTF-8 while preserving
   truncation/valid-text invariants.

## Success Criteria

- `go test -race ./pkg/grpcutf8/...` passes.
- Targeted regression tests for `nib/harness/runtime`, `internal/worker/runner`,
  `internal/session`, `internal/legacy/worker/daemon`, and `nib/tool/runtime` pass.
- `go run ./scripts/check-go-quality.go` passes 100%.
- No files under `plugins/**` are modified.
