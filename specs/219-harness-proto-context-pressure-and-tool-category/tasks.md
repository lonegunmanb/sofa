# Tasks — Slice 219

- [x] T001 Extend `proto/sofa/harness/v1/harness.proto` with `DenyFeedbackMode`, `ToolCategory`, `ContextPressure`, the two new `SessionEventKind` values, and all exact numbered extension fields from blueprint 219.
- [x] T002 Regenerate Go bindings with the exact `protoc` command, then regenerate both Python plugin bindings with the exact `uv run python -m grpc_tools.protoc` commands using lock-compatible `grpcio-tools` versions (`1.86.0` Claude, `1.85.4` AGY) and without modifying manifests or lockfiles.
- [x] T003 Red: add `TestCapabilitiesDenyFeedbackAndPostToolContextMapping`, `TestOpenSessionContextWindowValidationAndForwarding`, and `TestRunTurnContextPressureCompactionAndPostToolContextRoundTrip` to `nib/harness/runtime/client_test.go`; run them and confirm expected failure.
- [x] T004 Add runtime domain types/fields in `nib/harness/runtime/types.go`, preserving `PostToolUseHook` unchanged.
- [x] T005 Implement small conversion/validation helpers and transport mapping in `nib/harness/runtime/client.go`, including dual hook precedence and `PostToolUseAck.AdditionalContext`; keep `PostToolUseAck.AdditionalContext` UTF-8 sanitized on the host path.
- [x] T006 Extend `nib/harness/runtime/testdata/loopbackplugin/main.go` to echo new capabilities, session window fields, context-pressure/compaction events, and tool-category/preview/post-tool-context round trips.
- [x] T007 Green: run the runtime Go tests until all three new tests and existing runtime tests pass.
- [x] T008 Update `docs/harness-plugin-contract.md` with the new protobuf schema and backward-compatibility notes.
- [x] T009 Run all slice acceptance gates: Go harness/runtime tests, codex/copilot Go tests, locked-environment claude/agy gRPC import checks and pytest suites, and `go run ./scripts/check-go-quality.go`.
- [x] T010 Write `/.sofa/artifacts/summary.md` with factual implementation and verification evidence.
- [x] T011 QC rework: reproduce the Python `GRPC_GENERATED_VERSION` import failures under locked environments, regenerate both Python gRPC bindings with matching `grpcio-tools`, and revert the unrelated AGY `uv.lock` package-name edit to baseline.
