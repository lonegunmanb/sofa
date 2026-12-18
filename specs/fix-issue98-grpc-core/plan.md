# Implementation Plan: Issue #98 Steps 1 & 2 — Shared Go gRPC UTF-8 Safety Net and Host/Worker Core Fixes

**Feature Directory**: `specs/fix-issue98-grpc-core/`

## Architecture

### 1. `pkg/grpcutf8` (leaf package)

- `validate.go`: `ValidUTF8` and read-only walkers. Immediate `true` for nil/invalid messages;
  inspect strings, repeated strings, map keys/values, and nested messages/oneofs; skip bytes. Open
  generated messages use a reflection fast path with a GC-stable map-key scratch cache to keep the
  clean path zero-allocation; dynamic/extension messages fall back to a GC-stable traversal-checker
  cache with pre-bound `Range` callbacks and isolated per-call map frames, keeping the clean
  dynamic-map path zero-allocation as well.
- `sanitize.go`: `SanitizeClone` (ValidUTF8 fast path, `proto.Clone` only on dirty) and recursive
  sanitization. Maps collect dirty entries during `Range`, then apply updates/deletions/reinsertions
  after `Range`; dirty string keys are sorted by raw key bytes and reinserted only when the target
  key is absent, preserving any pre-existing valid key.
- `interceptors.go`: outbound-only client and server unary/stream interceptors. Stream wrappers
  sanitize `SendMsg`; server interceptors sanitize returned responses and status errors (message,
  `Any.TypeUrl`, and decodable detail messages) using the same clone-on-dirty path.
- `status.go`: raw wire fallback for undecodable `Any` details applies the same deterministic
  map-string-key rule: valid keys win, dirty keys are sorted by raw bytes, and colliding dirty keys
  are skipped so a repaired detail cannot overwrite a pre-existing valid entry.

Dependency boundary: only standard library, `google.golang.org/grpc`, and
`google.golang.org/protobuf` (including `protoreflect`, `proto`, and `anypb` types reached through
inferred gRPC status fields). No `internal/` or `nib/` imports.

### 2. Interceptor Registration

- Harness plugins: `pkg/harnessplugin/plugin.go` server construction paths use
  `grpc.ChainUnaryInterceptor` and `grpc.ChainStreamInterceptor`.
- Harness host client: `nib/harness/runtime/client.go` uses
  `grpc.WithChainUnaryInterceptor` / `grpc.WithChainStreamInterceptor` in `baseClientConfig` and
  defensively in `NewOpenerFromClientConfig`, with a `prepareClientConfig` copy helper so built-in
  openers do not append the same sanitizer chains twice. Existing `sanitizeHostTurnFrame` stays
  before the interceptor chain in `turnRunState.send`.
- Executor boundaries: `nib/worker/executor/process/{plugin,runtime}.go` and
  `cmd/sofa-executor/main.go` clients/servers use chained interceptors. `nib/worker/executor/grpccontrol`
  wraps every executor unary/stream boundary so malformed control fields are rejected with
  `InvalidArgument` before `grpcutf8` can sanitize them; only the explicitly enumerated free-text
  `nib.executor.v1` fields pass through to sanitization. Stream client validation uses a per-stream
  child context that is canceled on local rejection, startup failure, and terminal receipt so the
  underlying RPC is aborted and connection capacity is released without canceling caller context.
  Source fixes remain field-specific.

### 3. Tiered Host/Harness Validation

- `nib/harness/runtime/validate.go`: validation helpers over `SessionConfig`, `ProviderConfig`,
  `MCP*Config`, tool filters, skill paths/names, and session-control strings using
  `utf8.ValidString`. Errors name the field but never echo raw invalid bytes or credential values.
- `GRPCClientOpener.Open` validates the final adapted config before building/sending the RPC.
  `toProtoOpenSessionRequest` sanitizes `SystemPrompt` and `HostToolSpec.Description`, while names
  and control strings fail fast.
- `GRPCSession.ReadMCPResource` validates session ID, server name, and URI; `Abort`, `Resume`, and
  `Close` validate session ID (and active turn ID in `Abort`). Validation lives in the client
  boundary so direct `NewGRPCClientOpener` users get the same fail-fast behavior.
- `nib/harness/runtime/utf8.go`: add `PostToolUseAck.AdditionalContext` sanitization.

### 4. Source Hardening and `nib.executor.v1`

- Sanitize only free-form executor proto fields at their construction sites (heartbeat/progress
  messages, cancel/pause reasons, register-session rejection reason, decision/answer-decision
  prompts). Never sanitize control fields such as artifact keys/digests, task IDs, or lease IDs.
- Wrap the Git diff/probe outputs and external tool output with `strings.ToValidUTF8`. When a
  truncated diff's invalid-byte run collapses and shrinks the sanitized prefix to the limit or less,
  pad with replacement runes so the `limit+1` sentinel and fresh-QC truncation warning survive.
- `truncateUTF8` sanitizes first, then uses O(1) `!utf8.RuneStart(clean[cut])` boundary backup.
- `defaultActionContainerExec` sanitizes captured stdio with `SanitizeProcessOutput`.

## Testing Strategy (Red -> Green -> Refactor)

1. **`pkg/grpcutf8`**: table-driven validity tests (nil, typed nil, scalar/repeated/map/nested/oneof,
   bytes skipped), clone-on-dirty immutability, deterministic map collision tests, race test with
   concurrent shared dirty requests, status error sanitization, and unary/stream interceptor tests.
2. **`nib/harness/runtime`**: fail-fast tests for `Open` control fields and `ReadMCPResource` URI
   with a no-call fake client; `PostToolUseAck.AdditionalContext` round-trip test. The existing
   `grpc_utf8_test.go` continues to verify UTF-16LE decode ordering and free-text sanitization.
3. **`internal/worker/runner`**: `truncateUTF8` early-invalid/multi-byte test;
   `runWorkspaceGitDiff` truncation sentinel test; `truncateProbeText` invalid-byte/multi-byte tests.
4. **`internal/legacy/worker/daemon`**: cross-platform subprocess helper test for
   `defaultActionContainerExec` invalid stdout/stderr.
5. **`nib/tool/runtime`**: external tool invalid UTF-8 output test and strict control-field coverage.
6. **Executor proto free-form tests**: where source helpers are directly testable, assert free-form
   fields sanitize while keys/IDs remain strict.

## Quality Gates

- `gofmt` on touched Go files.
- Targeted `go test -race` for `pkg/grpcutf8` and `go test` on touched packages.
- `go run ./cmd/nibboundary ./nib/...` (nil changes expected, but verify nib boundary).
- `go run ./scripts/check-go-quality.go` must pass 100%.
- Confirm no changes under `plugins/**`.
- Write `/.sofa/artifacts/summary.md`.
