# Issue #98 Steps 1 & 2 — Go Core & Shared gRPC UTF-8 Summary

## Implemented

- Added shared `pkg/grpcutf8` with only stdlib, gRPC, and protobuf imports:
  - `ValidUTF8` read-only recursive validation with a zero-allocation reflection fast path for open
    generated messages (GC-stable map-key scratch cache) and a GC-stable `protoreflect` fallback
    using cached traversal checkers, pre-bound `Range` callbacks, and isolated per-call map frames,
    including typed-nil safety and bytes skipping.
  - `SanitizeClone` clone-on-dirty semantics so clean messages are returned untouched and dirty
    shared messages are never mutated in place.
  - Deterministic map sanitization: dirty entries are collected before mutation, dirty keys are
    sorted by raw bytes, and repaired keys never overwrite pre-existing valid keys or earlier dirty
    collisions.
  - Outbound unary/stream client and server interceptors plus `grpc/status` error and `Details`
    sanitization. Raw wire status-map fallback applies the same valid-key precedence and sorted
    dirty-key rules.
- Wired chained interceptors into `pkg/harnessplugin/plugin.go`, `nib/harness/runtime/client.go`
  (with `prepareClientConfig` deduplication for built-in openers), `nib/worker/executor/process`,
  `cmd/sofa-executor`, and the new `nib/worker/executor/grpccontrol` package.
- Added tiered validation in `nib/harness/runtime`: filesystem paths, session IDs, tool filters,
  URIs, credentials, env keys, and MCP/host-tool control fields fail fast with validation errors;
  free-form prompts, host-tool descriptions, host turn frames, and
  `PostToolUseAck.AdditionalContext` are sanitized while valid UTF-8 stays unchanged.
- Added strict `nib.executor.v1` control validation via `nib/worker/executor/grpccontrol` on unary
  and stream client/server boundaries, rejecting invalid UTF-8 control fields with `InvalidArgument`
  before generic sanitization while allowing the listed free-text progress/prompt/reason fields.
  The stream client interceptor gives each RPC a child context and cancels it on local `SendMsg`
  rejection, startup failure, or terminal completion so rejected streams cannot leak capacity.
- Hardened `runWorkspaceGitDiff` (including truncation-sentinel restoration when invalid runs
  collapse), `truncateUTF8`, `workspace_probe.go` sanitizers, `defaultActionContainerExec`, and
  `external_tool` LLM output.

## QC Repairs

- QC-001: `grpccontrol` prevents malformed artifact keys, digests, task/lease IDs, checkpoint keys,
  session IDs, and helper parameters from reaching handlers; free-text fields remain sanitizable.
- QC-002: `runWorkspaceGitDiff` pads collapsed truncated prefixes and preserves `len > limit` and
  `truncated == true`; regression reproduces `505 ASCII + eight 0xff` at `limit 512`.
- QC-003: raw status detail map sanitization prefers valid keys and deterministically orders dirty
  keys; tests cover both `google.protobuf.Struct` entry orders.
- QC-004: clean-path validation has zero allocations for representative scalar, repeated string,
  map, and repeated-message generated messages, guarded by `TestValidUTF8CleanPathDoesNotAllocate`.
- QC-005: harness dial options are exercised against a real bufconn server, including UTF-16LE
  decoding and `PostToolUseAck.AdditionalContext` through `SendMsg`; concurrent shared dirty
  requests run through chained unary/stream interceptors under `-race`.
- QC-006: built-in harness openers no longer install duplicate sanitizer chains; external configs
  are copied and receive sanitizers exactly once.
- QC-007: `grpccontrol` stream validation now aborts the underlying RPC on local rejection by
  canceling a per-stream child context (with cleanup on startup error, `Header`/`CloseSend` errors,
  and terminal `RecvMsg`). The bufconn regression starts the server handler under
  `grpc.MaxConcurrentStreams(1)`, rejects `PutArtifact` with a malformed key, and proves a
  subsequent `Describe` succeeds without canceling the parent context or closing the connection;
  the production `dialExecutorRuntime` test now enforces the same stream limit without masking
  cleanup with an explicit `putCancel()`.
- QC-008: the `protoreflect` validation fallback no longer allocates per-call escaping `Range`
  closures. It reuses GC-stable cached checkers with pre-bound callbacks and per-call frame state,
  so the prebuilt clean `dynamicpb.Message` with `str_map` reports zero allocations in
  `TestValidUTF8CleanPathDoesNotAllocate`, including repeated full-package `-race` and `GOGC=1`
  runs.

## Verification

- `gofmt -l` on touched Go files: clean.
- `go test -race ./pkg/grpcutf8 -count=3`: passed; clean dynamic-map allocation regression reports
  zero allocations (also verified with `GOGC=1`).
- `go test -race ./nib/worker/executor/grpccontrol -count=1`: passed; rejected-stream regression
  also passed with `-count=20`.
- `go test -race ./nib/harness/runtime ./nib/worker/executor/grpccontrol ./nib/worker/executor/process ./cmd/sofa-executor ./pkg/harnessplugin`: passed.
- `go test ./internal/worker/runner ./internal/session ./internal/legacy/worker/daemon ./nib/tool/runtime`: passed.
- `go test -race ./cmd/sofa-executor -run TestDialExecutorRuntimeRejectsMalformedControlBeforeSanitization`: passed with `grpc.MaxConcurrentStreams(1)`.
- `go list -f '{{join .Imports "\n"}}' ./pkg/grpcutf8`: stdlib, `google.golang.org/grpc/...`, and
  `google.golang.org/protobuf/...` only (no `internal/` or `nib/` imports).
- `go run ./cmd/nibboundary ./nib/...`: exit 0.
- `go run ./scripts/check-go-quality.go`: exit 0, `0 issues`, 49 affected packages passed.
- `plugins/**`: untouched.
