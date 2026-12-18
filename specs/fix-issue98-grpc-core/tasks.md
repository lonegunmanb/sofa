# Tasks: Issue #98 Steps 1 & 2 — Shared Go gRPC UTF-8 Safety Net and Host/Worker Core Fixes

**Feature Directory**: `specs/fix-issue98-grpc-core/`

TDD order: every RED task is followed by the minimal GREEN implementation and a REFACTOR/verification
step. Mark each task `[x]` when complete.

## Phase 1 — `pkg/grpcutf8`

- [x] T001 (RED) Add `pkg/grpcutf8/grpcutf8_test.go` covering `ValidUTF8` (nil, typed nil, scalar,
      repeated, map keys/values, nested message/oneof, bytes skipped), clone-on-dirty immutability,
      deterministic map collision behavior preserving valid keys, concurrent shared dirty request
      under `-race`, and status error sanitization.
- [x] T002 (RED) Add interceptor tests in `pkg/grpcutf8/interceptors_test.go` for chained unary and
      stream client/server requests, responses, `SendMsg`, and server-returned status errors.
- [x] T003 (GREEN) Implement `pkg/grpcutf8/validate.go` with `ValidUTF8` and read-only walkers.
- [x] T004 (GREEN) Implement `pkg/grpcutf8/sanitize.go` with `SanitizeClone`, clone-only dirty path,
      and post-`Range` deterministic map key sanitization that never overwrites existing valid keys.
- [x] T005 (GREEN) Implement `pkg/grpcutf8/interceptors.go` with outbound-only unary/stream client
      and server interceptors and status error/Details sanitization.
- [x] T006 (REFACTOR) Run `go test -race ./pkg/grpcutf8/...` and verify dependency boundary (no
      `internal/` or `nib/` imports).

## Phase 2 — Interceptor Wiring

- [x] T007 (RED) Extend `nib/harness/runtime/grpc_utf8_test.go` (or add focused tests) to verify the
      harness client config carries chained interceptors and that `PostToolUseAck.AdditionalContext`
      is sanitized while UTF-16LE decoding still occurs before outbound `SendMsg`.
- [x] T008 (GREEN) Register chained interceptors in `pkg/harnessplugin/plugin.go` (`Serve` and
      `serveContainerTCP`), `nib/harness/runtime/client.go` (`baseClientConfig` and
      `NewOpenerFromClientConfig`), `nib/worker/executor/process/{plugin,runtime}.go`, and
      `cmd/sofa-executor/main.go`.
- [x] T009 (GREEN) Add `PostToolUseAck.AdditionalContext` sanitization in
      `nib/harness/runtime/utf8.go`, preserving `sanitizeHostTurnFrame` before the stream interceptor.

## Phase 3 — Tiered Host/Harness Validation

- [x] T010 (RED) Add fail-fast tests in `nib/harness/runtime` proving `OpenSession` rejects invalid
      UTF-8 in `WorkingDirectory`, `SessionID`, and `ExcludedTools` (plus control credentials/env
      keys), and `ReadMCPResource` rejects invalid `URI`, all without invoking the RPC.
- [x] T011 (GREEN) Add `nib/harness/runtime/validate.go` and wire validation into
      `GRPCClientOpener.Open` and `GRPCSession.{ReadMCPResource,Abort,Resume,Close}`.
- [x] T012 (GREEN) Sanitize free-form `SystemPrompt` and `HostToolSpec.Description` in
      `toProtoOpenSessionRequest` while leaving control fields strict.

## Phase 4 — Host/Worker Source Hardening

- [x] T013 (RED) Add regression tests for `truncateUTF8` (early invalid byte and multi-byte
      boundary), `runWorkspaceGitDiff` (`limit+1` preserves `truncated == true`), and
      `truncateProbeText` (`0xFF` and multi-byte).
- [x] T014 (GREEN) Sanitize `runWorkspaceGitDiff`, rewrite `truncateUTF8`, and sanitize
      `collectHandoffDiff`/`collectHandoffCommits`/`truncateProbeText`.
- [x] T015 (RED) Add cross-platform regression test for `defaultActionContainerExec` invalid
      stdout/stderr and for `nib/tool/runtime` `external_tool` invalid UTF-8 output.
- [x] T016 (GREEN) Apply `SanitizeProcessOutput` in `defaultActionContainerExec` and
      `strings.ToValidUTF8` to `external_tool` LLM output.
- [x] T017 (RED) Add tests for `nib.executor.v1` free-form field sanitization and strict control
      identifiers.
- [x] T018 (GREEN) Sanitize `Heartbeat.message`, `Progress.message`, `Cancel*/Pause*.reason`,
      `RegisterSessionResponse.reason`, `Decision.prompt`, and `AnswerDecisionRequest.prompt` at
      their production sources without touching `key`/`blob_key`/`digest`/`expected_sha256`/
      `task_id`/`lease_id`.

## Phase 5 — Verification & Artifacts

- [x] T019 Run `gofmt` on touched Go files and targeted `go test -race`/`go test`.
- [x] T020 Run `go run ./cmd/nibboundary ./nib/...` and confirm no `nib/` boundary violations.
- [x] T021 Run `go run ./scripts/check-go-quality.go` and confirm 100% pass.
- [x] T022 Verify `plugins/**` is untouched.
- [x] T023 Write `/.sofa/artifacts/summary.md` and mark all task items `[x]`.

## Phase 6 — QC Review Repairs

- [x] T024 (QC-001) Add `nib/worker/executor/grpccontrol` to reject invalid UTF-8 in every
      `nib.executor.v1` control field before `grpcutf8` sanitization; chain it on unary and stream
      client/server paths in `nib/worker/executor/process` and `cmd/sofa-executor`, with regression
      tests proving malformed keys/digests/task IDs/lease IDs never reach a handler while free-text
      fields remain sanitizable.
- [x] T025 (QC-002) Preserve the `limit+1` truncation sentinel in `runWorkspaceGitDiff` when an
      invalid-byte run collapses during UTF-8 repair; add the eight-byte invalid-run regression test
      asserting valid UTF-8, `len > limit`, `truncated == true`, and the rendered warning.
- [x] T026 (QC-003) Apply valid-key precedence and deterministic dirty-key ordering to raw status
      detail wire-map sanitization in `pkg/grpcutf8/status.go`; test both map entry orders with
      `google.protobuf.Struct`.
- [x] T027 (QC-004) Add a reflection fast path for open generated messages with pooled map scratch
      so clean repeated/map validation is zero-allocation; add `TestValidUTF8CleanPathDoesNotAllocate`
      for scalar, repeated string, map, and repeated-message cases.
- [x] T028 (QC-005) Exercise the configured harness dial options with real bufconn unary/stream
      RPCs (UTF-16LE decode plus `PostToolUseAck.AdditionalContext` sanitization) and concurrent
      shared dirty requests through the chained interceptors under `-race`.
- [x] T029 (QC-006) Avoid duplicate harness sanitizer installation on built-in opener paths while
      retaining coverage for externally supplied configs via `prepareClientConfig` tests.
- [x] T030 (QC-007) Give `grpccontrol` stream client validation a per-stream child context and
      cancel it on local `SendMsg` rejection, startup failure, and terminal completion; add a
      bufconn regression with `grpc.MaxConcurrentStreams(1)` proving the rejected RPC releases
      capacity and a subsequent valid call succeeds without canceling the caller context or closing
      the connection.
- [x] T031 (QC-008) Replace per-call escaping `Range` callbacks in the `protoreflect` validation
      fallback with a GC-stable checker cache using pre-bound callbacks and per-call frame state;
      include the clean dynamic map fixture in `TestValidUTF8CleanPathDoesNotAllocate` and assert
      zero allocations across repeated full-package `-race` runs.
