# Tasks: Slice 134 — Tool stdio Live Redacted Log Streaming

**Feature**: `specs/134-tool-stdio-live-log-streaming/`
**Legend**: `TDD` = the test was written and observed failing before the implementation task that
follows it.

## Phase A — Redaction kernel

- [x] **T001** (TDD) `internal/redact/redactor_test.go`: `MaxPatternLen()` is `0` for an empty/nil
  redactor and `>= len(secret)` for a real one (derived Base64/URL patterns can be longer);
  `Merge(nil)` returns the receiver, `Merge(extra)` covers both sets with long patterns first.
- [x] **T002** (TDD) `ScrubStreamChunk`: a long JWT repeated across the window never panics; a run of
  `0x80` continuation bytes never hangs; a straddling pattern takes the slow path and is byte-identical
  to `Scrub`; `len(raw) <= holdback` returns the whole chunk; a nil redactor emits everything.
- [x] **T003** Implement `patterns`, `maxPatternLen`, `newRedactorFromPatterns`, `MaxPatternLen`,
  `Merge`, `ScrubStreamChunk`, `utf8SafeCutBefore` in `internal/redact/redactor.go`. (FR-001..FR-004)

## Phase B — Engine streaming

- [x] **T004** (TDD) `internal/sandbox/runtime/stream_exec_test.go` (eight tests): live chunk before
  exit, exit-code/cancellation parity, tee into capture + live writers, buffered-runner fallback,
  bounded capture at the `+1` sentinel while the live consumer sees every byte, dispatch routing, ctx
  round trip, dead-consumer tolerance.
- [x] **T005** Implement `StreamingEngine`, `WithExecOutputStreams`,
  `ExecOutputStreamsFromContext` in `internal/sandbox/runtime/spec.go`. (FR-005)
- [x] **T006** Implement `ExecStream` on `PodmanEngine`, `HostEngine`, `DispatchEngine` via
  `io.MultiWriter(cappedBuffer, NewSafeStreamWriter(stream))`; `Exec` delegates with nil writers.
  (FR-005)
- [x] **T007** `internal/tool/runtime/executor.go`: `NewPodmanContainerExec` type-asserts
  `StreamingEngine`, pulls the writers from `ctx`, falls back to `Exec`, and **does not touch**
  `withHostDeviceEnv`. (FR-005, NFR-003)

## Phase C — Line assembly and budget

- [x] **T008** (TDD) `internal/tool/runtime/stream_internal_test.go`: a secret straddling two `Write`
  calls is redacted once; a >1 KiB JWT with Base64 expansion repeated across forced splits never
  panics; `0x80` binary does not hang; an empty-line flood trips the `2048`-event budget; multi-line
  batching; trailing `\n` on every flushed batch; the truncation notice is emitted exactly once.
- [x] **T009** Implement `MaxStreamLineBytes`, `MaxStreamTotalBytes`, `MaxStreamEvents`,
  `maxSecretHoldbackBytes`, `StreamTruncatedNotice`, `ToolOutputChunk`, `WithToolOutputObserver`,
  `ToolOutputObserverFromContext`, `streamBudget`, `redactingLineStreamer`, `sanitizeValidUTF8`.
  (FR-006..FR-008)

## Phase D — Executor attachment

- [x] **T010** (TDD) `internal/tool/runtime/executor_ipc_stream_test.go`: an observer sees split-secret
  redacted chunks during a streaming call; without an observer the buffered path is unchanged; a
  timeout still flushes the trailing partial line.
- [x] **T011** `Executor.Invoke` reads the observer from `ctx`, attaches both streamers through
  `sandboxruntime.WithExecOutputStreams`, shares one `streamBudget`, and `Flush()`es both on success,
  error and timeout. (FR-012)

## Phase E — Session wiring

- [x] **T012** (TDD) `internal/session/tool_stream_test.go`:
  `TestGateControllerEmitToolOutputEmitsAndAdvancesActivity` (controlled clock, asserts
  `LastActivity()` advances and the event carries the call id/name),
  `TestRunWorkPhaseStreamsCustomToolOutputLive`, `TestRunQCPhaseStreamsCustomToolOutputLive` (both
  assert `ToolCallID`, `ToolName`, `SessionRole`, `Round`, `SessionID`, `Model` and the trailing `\n`).
- [x] **T013** Implement `GateController.EmitToolOutput` — `TouchActivity()` first, then dispatch
  `runtime.EventToolShellOutput` through `g.onEvent`. (FR-009)
- [x] **T014** `internal/session/runner.go`: add `qcEventMu` / `qcEventSink` / `qcForwardEvent`, bind
  `QCSessionConfig.OnEvent` so `RunQCPhase` forwards stamped events, and add the `Now` clock field to
  `QCSessionConfig`. (FR-010)
- [x] **T015** `buildCustomAndMCPTools` and `WrapCustomTerminateHandler`:
  `ctx = toolruntime.WithToolOutputObserver(ctx, callID, fn)` where `fn` calls
  `gates.EmitToolOutput`. (FR-011)
- [x] **T016** Verify the negative scope: `action "tool"` and `trap "probe"` attach no observer, so the
  action and probe suites stay green with zero emitted events. (FR-013)

## Phase F — Test-harness correctness

- [x] **T017** Remove `require.*` calls from turn-action goroutines (they call `Goexit` and deadlock
  `runSingleTurnWithWatchdog`); turn actions return errors instead.
- [x] **T018** Stop injecting a fake clock into the phase-level tests (the real-time watchdog compares a
  fake `LastActivity()` against `time.Now()` and reports a false stall); only the `GateController` unit
  test injects `Now`.
- [x] **T019** Work-phase tests end the round loop with `sofa_complete_work` instead of running to
  `MaxTurns`.

## Phase G — Flaky gate

- [x] **T020** `internal/mcpserver/webhook_test.go`: the contiguous-watermark assertion sampled the
  cursor inside the window between the endpoint recording a `200` and the delivery settling, so it
  failed only under full-suite load. It now renews the subscription inside `require.Eventually` until
  the published cursor reaches `baseSeq+2`, then performs the authoritative renewal and asserts the
  stable subscription id and the final cursor.

## Verification

- [x] **T021** `gofmt -l internal cmd` reports nothing.
- [x] **T022** `go vet ./...` is clean.
- [x] **T023** `go test ./... -count=1` is green.
- [x] **T024** `go run ./scripts/check-go-quality.go` exits `0`.
- [x] **T025** No change reached `internal/actor/*`, `internal/server/*`, `internal/cli/*`,
  `internal/worker/runner/types.go` or `web/*`.
