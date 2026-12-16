# Plan — Slice 219

## Technical Context

- Protocol source: `proto/sofa/harness/v1/harness.proto`
- Generated Go bindings: `pkg/harnessplugin/v1/`
- Generated Python bindings: `plugins/sofa-harness-claude` and `plugins/sofa-harness-agy`
- Runtime domain/transport: `nib/harness/runtime/{types.go,client.go}`
- Loopback test plugin: `nib/harness/runtime/testdata/loopbackplugin/main.go`
- Tests: `nib/harness/runtime/client_test.go` (with helpers from `bridge_test.go`)
- Contract docs: `docs/harness-plugin-contract.md`

## Approach

1. **Red**: Add the three required tests to `nib/harness/runtime/client_test.go` and
   extend the loopback plugin fixture enough to compile after the proto/runtime types
   exist. Confirm the tests fail before implementing the mapping.
2. **Proto + codegen**: Add the exact fields and messages to `harness.proto`, then run
   the blueprint's exact `protoc` command for Go and both `uv run python -m grpc_tools.protoc`
   commands for the Python plugins. Do not run `buf generate`. For Python generation,
   use ephemeral tool environments pinned to each plugin's locked gRPC version
   (`grpcio-tools==1.86.0` for Claude, `grpcio-tools==1.85.4` for AGY) and keep all
   manifests and lockfiles untouched.
3. **Runtime types**: Add the domain types/constants/fields to `types.go`, preserving
   `PostToolUseHook` verbatim.
4. **Runtime client**:
   - Split enum/struct converters into small pure helpers:
     `fromProtoDenyFeedbackMode`, `fromProtoToolCategory`, `fromProtoContextPressure`.
   - Add a small context-window validation helper invoked by `Open` before RPC.
   - Extend `toProtoOpenSessionRequest` with the two window fields.
   - Add `invokePostToolHook` that prefers `PostToolUseContextHook` and falls back to
     `PostToolUseHook`, returning sanitized `AdditionalContext` for `PostToolUseAck`.
   - Extend event and hook input mappings; keep every production function within
     `funlen <= 80` and `gocognit <= 30`.
5. **Loopback fixture + tests**: Echo the new fields through loopback resources and a
   dedicated prompt; assert full round-trip behavior for context pressure, compaction,
   category/preview, context-hook precedence, and legacy hook fallback.
6. **Docs**: Update the schema section and compatibility notes in
   `docs/harness-plugin-contract.md`.
7. **Verify**: Run gofmt, targeted Go tests, plugin Go/Python tests, and
   `go run ./scripts/check-go-quality.go`. Import-test the generated gRPC modules in both
   locked Python environments before running their pytest suites. Write
   `/.sofa/artifacts/summary.md`.

## Constitution Check

- **Spec-first**: This spec/plan/tasks triplet precedes production implementation.
- **TDD**: Tests are written first and must fail for the expected missing-field reasons.
- **Pure core + real boundaries**: Mapping helpers are pure functions; round-trip behavior
  is verified against the real loopback gRPC plugin process over AutoMTLS.
- **`nib/` boundary**: `nib/harness/runtime` imports no `sofa/internal/...`, `hcl`, `cty`,
  or `golden` code.
- **Complexity gates**: Conversion and validation logic is split into small helpers to
  satisfy `.golangci.yml` (`funlen <= 80`, `gocognit <= 30`) without `//nolint`.
- **Parallel isolation**: No changes to `internal/spec/**` or `internal/hcl/**`.
