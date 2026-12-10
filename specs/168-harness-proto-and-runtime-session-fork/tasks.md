# Tasks: `168-harness-proto-and-runtime-session-fork`

Strict TDD order: every story lists failing test tasks before implementation tasks. All tasks are
complete (`[x]`).

## Story 1 - Protocol fields and regenerated bindings (P1)

- [x] T001 Red: write `internal/harness/runtime/client_fork_test.go` asserting a fake
      `AgentHarnessClient` returns `SupportsSessionFork` and receives `ForkFromSessionId`
      (`TestCapabilitiesReportsSessionFork`, `TestOpenForwardsForkFromSessionID`) while the
      proto/runtime symbols do not yet exist.
- [x] T002 Red: confirm `go test ./internal/harness/runtime/` fails to build with
      `SupportsSessionFork` / `ForkFromSessionID` undefined.
- [x] T003 Add `bool supports_session_fork = 9;` to `GetCapabilitiesResponse` and
      `string fork_from_session_id = 20;` to `OpenSessionRequest` in
      `proto/sofa/harness/v1/harness.proto` with semantic comments.
- [x] T004 Regenerate `pkg/harnessplugin/v1/harness.pb.go` and `harness_grpc.pb.go` with
      `protoc` + `protoc-gen-go` v1.36.12; verify `GetSupportsSessionFork()` and
      `GetForkFromSessionId()` exist and the gRPC RPC surface is unchanged.
- [x] T005 Regenerate `harness_pb2.py` for `plugins/sofa-harness-agy` and
      `plugins/sofa-harness-claude` from the same proto; keep both copies identical.
- [x] T006 Green: `go test ./pkg/harnessplugin/...` compiles and passes.

## Story 2 - Runtime capability passthrough and mutual exclusion (P1)

- [x] T007 Red: extend `client_fork_test.go` with `TestOpenRejectsResumeAndForkTogetherBeforeRPC`
      (asserts zero RPC calls) and `TestOpenRejectsWhitespaceOnlyMutualExclusion`.
- [x] T008 Red: extend `client_fork_test.go` with `TestRuntimeErrorHelpers` covering wrapped
      `*HarnessError` category matching and `HarnessError` field/HTTP-status preservation.
- [x] T009 Green: add `Capabilities.SupportsSessionFork` and `SessionConfig.ForkFromSessionID`
      in `internal/harness/runtime/types.go`.
- [x] T010 Green: map `resp.GetSupportsSessionFork()` in `GRPCClientOpener.Capabilities` and
      forward `cfg.ForkFromSessionID` in `toProtoOpenSessionRequest`.
- [x] T011 Green: reject `resume_session_id` + `fork_from_session_id` in `GRPCClientOpener.Open`
      using `strings.TrimSpace`, before building the request.
- [x] T012 Green: add exported `IsUnsupportedCapability` / `IsSessionNotFound` helpers using
      `errors.As`, and restore the `fromProtoError` nil guard.
- [x] T013 Refactor: `gofmt` and confirm no new import cycles or duplicated error type.

## Story 3 - Honest non-fork harnesses (`copilot`, `agy`) (P1)

- [x] T014 Red: append `TestGetCapabilitiesReportsNoSessionFork` and
      `TestOpenSessionRejectsForkWhenUnsupported` to
      `plugins/sofa-harness-copilot/internal/server/server_test.go`.
- [x] T015 Red: confirm copilot tests fail (category mismatch / status 0 / generic error) and
      cannot observe a created session.
- [x] T016 Red: append `test_get_capabilities_reports_no_session_fork`,
      `test_open_session_rejects_fork_when_unsupported`, and the proto round-trip case to
      `plugins/sofa-harness-agy/tests/test_servicer.py`; confirm they fail with
      `Protocol message OpenSessionRequest has no "fork_from_session_id" field`.
- [x] T017 Green: `copilot` `GetCapabilities` returns `SupportsSessionFork: false`.
- [x] T018 Green: `copilot` `OpenSession` rejects a non-empty `ForkFromSessionId` with
      `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` / HTTP 422 before any session or CLI is created.
- [x] T019 Green: `agy` `GetCapabilities` returns `supports_session_fork=False`.
- [x] T020 Green: `agy` `OpenSession` rejects a non-empty `fork_from_session_id` with
      `ERROR_CATEGORY_UNSUPPORTED_CAPABILITY` / HTTP 422 before provider handling or session creation.
- [x] T021 Green: run `go test` in `plugins/sofa-harness-copilot` and `pytest` in
      `plugins/sofa-harness-agy`, all passing.

## Story 4 - Contract documentation (P2)

- [x] T022 `docs/harness-plugin-contract.md`: document both proto fields, the pre-RPC mutual
      exclusion, the read-only fork semantics, the helper-based 422/404 mapping, and the
      four-plugin support matrix.

## Final verification

- [x] T023 `gofmt -l .` reports no files.
- [x] T024 `go vet ./...` passes.
- [x] T025 `go test ./internal/harness/... ./pkg/harnessplugin/... -count=1` passes.
- [x] T026 `go test ./... -count=1` passes.
- [x] T027 `cd plugins/sofa-harness-copilot && go test ./... -count=1` passes.
- [x] T028 `cd plugins/sofa-harness-agy && python3 -m pytest -q` passes.
- [x] T029 `go run ./scripts/check-go-quality.go` passes.
- [x] T030 Write `/.sofa/artifacts/summary.md`.
