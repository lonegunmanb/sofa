# Implementation Plan: `168-harness-proto-and-runtime-session-fork`

**Branch**: `168-harness-proto-and-runtime-session-fork`

**Spec**: [spec.md](./spec.md)

**Blueprint**: `docs/stage11/168-harness-proto-and-runtime-session-fork.md`

## Technical Context

- **Language/Version**: Go 1.27 (main module `github.com/lonegunmanb/sofa`), Python 3.x (`plugins/sofa-harness-agy`)
- **Primary deps**: `google.golang.org/protobuf` v1.36.12, `google.golang.org/grpc`, `grpcio-tools`
- **Storage**: none (protocol-only slice)
- **Testing**: `go test` (Tier 1 units), `pytest` for the agy servicer
- **Constraints**: no changes to `internal/worker/**`, `internal/actor/**`, `internal/server/**`, `web/**`; no real `claude`/`codex` fork (slice 169)

## Constitution Check

- Existing `golden` capabilities untouched — this slice touches no HCL/planning code.
- Pure protocol/runtime packages only; no `os/exec` or Dapr coupling introduced.
- Red → Green → Refactor honored: failing tests were written and observed failing before implementation.

## Phase 0 - Research / Evidence

- `GetCapabilitiesResponse` currently stops at field `8` (`supports_skills`); next free tag is `9`.
- `OpenSessionRequest` currently stops at field `19` (`mcp_servers`); next free tag is `20`.
- The runtime opener is `GRPCClientOpener` in `internal/harness/runtime/client.go`; structured errors already exist as `*runtime.HarnessError{Category, HTTPStatusCode, Message}`. No duplicate `PluginError` type is introduced.
- `buf.gen.yaml` is stale (references a removed antigravity plugin path), so codegen is driven directly by `protoc` with `protoc-gen-go` v1.36.12 (matching `go.mod`) and `protoc-gen-go-grpc` v1.6.2.

## Phase 1 - Design

### Files

| File | Change |
| --- | --- |
| `proto/sofa/harness/v1/harness.proto` | add `bool supports_session_fork = 9;` and `string fork_from_session_id = 20;` with semantic comments |
| `pkg/harnessplugin/v1/harness.pb.go` | regenerated (fields + getters) |
| `pkg/harnessplugin/v1/harness_grpc.pb.go` | regenerated; RPC surface unchanged |
| `plugins/sofa-harness-agy/src/sofa_harness_agy/proto/harness_pb2.py` | regenerated |
| `plugins/sofa-harness-claude/.../proto/harness_pb2.py` | regenerated (kept byte-identical) |
| `internal/harness/runtime/types.go` | `Capabilities.SupportsSessionFork`, `SessionConfig.ForkFromSessionID` |
| `internal/harness/runtime/client.go` | capability mapping, pre-RPC mutual-exclusion guard, fork forwarding, `IsUnsupportedCapability` / `IsSessionNotFound` |
| `plugins/sofa-harness-copilot/internal/server/server.go` | `SupportsSessionFork: false`, early 422 rejection |
| `plugins/sofa-harness-agy/src/sofa_harness_agy/servicer.py` | `supports_session_fork=False`, early 422 rejection |
| `docs/harness-plugin-contract.md` | field docs, mutual exclusion, matrix, helper mapping |

### Ordering and gates

1. Red: runtime unit tests (fake `AgentHarnessClient`), copilot server tests, agy pytest cases.
2. Green: proto + regenerate bindings → runtime types/client → copilot → agy.
3. Refactor: gofmt, doc alignment, full quality gate.

### Mutual-exclusion semantics

`Open` trims both IDs; if both are non-empty it returns a wrapped `fmt.Errorf` before building the
request, so no RPC is issued and no plugin-specific priority rule is ever needed.

### Error helpers

`IsUnsupportedCapability` / `IsSessionNotFound` use `errors.As` against `*HarnessError`, so callers in
later slices can map to HTTP 422 / 404 while preserving `Category` and `HTTPStatusCode` through wrapping.

## Phase 2 - Verification

- `gofmt -l .`
- `go vet ./...`
- `go test ./internal/harness/... ./pkg/harnessplugin/... -count=1`
- `go test ./... -count=1`
- `cd plugins/sofa-harness-copilot && go test ./... -count=1`
- `cd plugins/sofa-harness-agy && pytest tests/test_servicer.py`
- `go run ./scripts/check-go-quality.go`

## Complexity Tracking

No violations: no new package, no new abstraction layer, helper predicates reuse the existing structured
error type.
