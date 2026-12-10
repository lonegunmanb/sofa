# Tasks: Sanitize invalid UTF-8 process output before gRPC RunTurn marshaling (Issue #45)

**Feature Directory**: `specs/fix-issue45-grpc-utf8-sanitization/`

TDD order: every test task preceded its implementation task; each was observed failing
(RED) for the expected reason before the implementation was added.

## Phase 1 — Capture boundary (`internal/sandbox/runtime`)

- [x] T001 (RED) Add `internal/sandbox/runtime/utf8_test.go`: `TestSanitizeProcessOutput`
      (invalid byte runs → U+FFFD, NUL-padded UTF-16LE WSL diagnostics decoded, single trailing NUL
      tolerated, trailing NUL padding dropped, big-endian payloads not misread),
      `TestPodmanEngineExecSanitizesCapturedStreams` (buffered + streaming, invalid UTF-8 and
      UTF-16LE stderr), `TestPodmanEngineGatekeeperFailureEvidenceIsSanitized` (standalone and
      shared-container gatekeepers, truncated `OutputTail` starts with U+FFFD), and
      `TestHostEngineGatekeeperFailureEvidenceIsSanitized`. Runs failed to compile until the
      helper existed, then reproduced invalid evidence bytes.
- [x] T002 (GREEN) Add `internal/sandbox/runtime/utf8.go`: `SanitizeProcessOutput`,
      conservative `decodeUTF16LE`, `newExecResult`, `newGatekeeperFailure`.
- [x] T003 (GREEN) Wire `PodmanEngine.ExecStream` (buffered + streaming) and `HostEngine.ExecStream`
      to `newExecResult` on every return path, including cancellation and spawn failures.
- [x] T004 (GREEN) Wire `PodmanEngine.runGatekeeper` / `execGatekeeper` and
      `HostEngine.RunGatekeepers` to `newGatekeeperFailure`.
- [x] T005 (GREEN) Sanitize passed-gatekeeper `GatekeeperRunResult.Name` and byte-truncated
      `OutputTail` in `appendGatekeeperResult` (`internal/sandbox/runtime/spec.go`).
- [x] T006 (REFACTOR) Reuse the single `SanitizeProcessOutput` helper everywhere; no duplicate
      UTF-16 logic. `go test ./internal/sandbox/runtime/ -count=1` passes.

## Phase 2 — Prompt formatting (`internal/worker/runner`)

- [x] T007 (RED) Add `internal/worker/runner/gatekeeper_prompt_utf8_test.go` plus the
      `FormatGatekeeperFailurePromptForTest` hook in `export_test.go`; the test failed because raw
      invalid bytes and UTF-16LE stderr reached the prompt.
- [x] T008 (GREEN) Sanitize `Name`, `Command`, `DirtyFiles`, `Stdout`, and `Stderr` in
      `formatGatekeeperFailurePrompt` (`worker_runner.go`).
- [x] T009 (REFACTOR) Keep the existing prompt layout byte-identical for valid UTF-8 input
      (`TestFormatGatekeeperFailurePromptPreservesValidText`). Tests pass.

## Phase 3 — gRPC client boundary (`internal/harness/runtime`)

- [x] T010 (RED) Add `internal/harness/runtime/grpc_utf8_test.go`: prove `proto.Marshal` rejects an
      invalid `StartTurnRequest.prompt`, then drive a real `bufconn` `RunTurn` bidi stream with an
      invalid-UTF-8 host tool result, handler error, and pre-tool-use deny reason. Before wiring,
      `RunTurn` failed with `grpc: error while marshaling: string field contains invalid UTF-8`.
- [x] T011 (GREEN) Add `internal/harness/runtime/utf8.go` `sanitizeHostTurnFrame`, covering every
      string field of all four `HostTurnFrame` variants (`StartTurnRequest`,
      `PreToolUseDecision`, `PostToolUseAck`, `InvokeHostToolResponse`).
- [x] T012 (GREEN) Invoke `sanitizeHostTurnFrame` inside the `sendFrame` closure in
      `internal/harness/runtime/client.go`, the single send choke point for the turn stream.
- [x] T013 (REFACTOR) Confirm UTF-16LE prompts are decoded to readable UTF-8 and invalid bytes
      become U+FFFD before marshaling; `go test ./internal/harness/runtime/ -count=1` passes.

## Phase 4 — Verification

- [x] T014 `gofmt -l internal/sandbox/runtime internal/harness/runtime internal/worker/runner`
      reports no files.
- [x] T015 `go vet ./...` passes.
- [x] T016 `go test ./... -count=1` passes (one pre-existing `internal/worker/daemon` archive-flush
      flake reproduced only under full-suite load and passed in isolation and in the final gate run).
- [x] T017 `go run ./scripts/check-go-quality.go` passes.
- [x] T018 Confirm no changes under `internal/session/**`, `internal/planner/**`,
      `internal/applyeval/**`, `internal/diverge/**`, or suspended Stage 7 Track A (`082`–`093`).
- [x] T019 Write the implementation summary to `/.sofa/artifacts/summary.md`.
