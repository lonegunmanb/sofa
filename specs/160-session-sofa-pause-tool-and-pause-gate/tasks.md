# Tasks — Slice 160: `sofa_pause` protocol tool, `pauseRequested` gate, and `OutcomePaused`

**Blueprint**: `docs/stage10/160-session-sofa-pause-tool-and-pause-gate.md`
**Spec**: `specs/160-session-sofa-pause-tool-and-pause-gate/spec.md`
**Plan**: `specs/160-session-sofa-pause-tool-and-pause-gate/plan.md`

## Phase 1 — US1: pause gate denies every non-pause tool

- [x] T001 [P] Red: `pause_gate_test.go` — `TestPauseGate_DeniesBusinessToolsWhenRequested`
- [x] T002 [P] Red: `pause_gate_test.go` — `TestPauseGate_AllowsToolsWhenNotRequested`
- [x] T003 [P] Red: `pause_gate_test.go` — `TestPauseGate_ExemptsAskAndBoardTools`
- [x] T004 [P] Red: `pause_gate_test.go` — `TestPauseGate_DeniesCheckpointAndCompleteWork`
- [x] T005 [P] Red: `pause_gate_test.go` — `TestPauseGate_SkipsCheckpointGateWhenPauseRequested`
- [x] T006 Green: `gates.go` — `OutcomePaused`, `GateControllerConfig.PauseRequested`, `pauseRequested` field + `PauseRequested()` accessor
- [x] T007 Green: `gates.go` — Gate 2b in `PreToolUse` and `WrapHostTool`, Gate 2 short-circuit, `isAllowedDuringHumanPause` exemption

## Phase 2 — US2: `sofa_pause` typed tool and `OutcomePaused`

- [x] T008 [P] Red: `pause_gate_test.go` — `TestSofaPause_RejectedWhenNotRequested`
- [x] T009 [P] Red: `pause_gate_test.go` — `TestSofaPause_SuccessSetsOutcomePaused`
- [x] T010 [P] Red: `pause_gate_test.go` — `TestSofaPause_ValidatesDiary`
- [x] T011 [P] Red: `pause_gate_test.go` — `TestSofaPause_AfterOutcomeFurtherToolsDenied`
- [x] T012 [P] Red: `pause_gate_test.go` — `TestSofaPause_AllowedWhileMustPauseForHuman`
- [x] T013 Green: `protocol_tools.go` — `ToolSofaPause`, `pauseHandler`, registration in `WorkProtocolTools`
- [x] T014 Green: `gates.go` — `resetCheckpointCountersLocked` extraction, `completePause`

## Phase 3 — US3: turn loop drives the pause hand-off

- [x] T015 [P] Red: `pause_gate_test.go` — `TestDriveTurnLoop_UsesPauseReminderPrompt`
- [x] T016 [P] Red: `pause_gate_test.go` — `TestDriveTurnLoop_PauseReminderCountsProtocolAttempts`
- [x] T017 [P] Red: `pause_gate_test.go` — `TestDriveTurnLoop_FirstTurnKeepsInitialPrompt`
- [x] T018 [P] Red: `pause_gate_test.go` — `TestQCGatesIgnorePauseRequested`
- [x] T019 Green: `runner.go` — `WorkSessionConfig.PauseRequested`, `pauseReminderPrompt`, `appendPromptSection`, `driveTurnLoop` branch + `protocolAttempts` snapshot

## Phase 4 — US4: pause and remediation budget interlock

- [x] T020 [P] Red: `pause_gate_test.go` — `TestSofaPause_WorkspaceValidationFailureIsRemediable`
- [x] T021 [P] Red: `pause_gate_test.go` — `TestPauseGate_RemediationGrantedWhenPauseRequested`
- [x] T022 [P] Red: `pause_gate_test.go` — `TestPauseGate_RemediationExhaustedEscalates`
- [x] T023 Green: `remediation.go` — pause constants, `pauseGateDenialLocked`, grant condition, pause-aware `Guidance()` / `remediationGraceContextLocked`

## Phase 5 — Verification and artifacts

- [x] T024 `gofmt -l internal/session` reports nothing
- [x] T025 `go vet ./...` clean
- [x] T026 `go test ./internal/session/... -count=1` green
- [x] T027 `go test ./... -count=1` green
- [x] T028 `go run ./scripts/check-go-quality.go` passes
- [x] T029 Forbidden-area diff check (`contracts/actors`, `internal/actor/gen/{merge,registry}`, `verification/tla`, `wontonsched`) empty
- [x] T030 Write `/.sofa/artifacts/summary.md`
