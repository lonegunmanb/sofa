# Plan — Slice 160: `sofa_pause` protocol tool, `pauseRequested` gate, and `OutcomePaused`

## Approach

1. **Outcome + gate plumbing (`gates.go`)**
   - Add `OutcomePaused OutcomeStatus = "paused"` next to the existing outcomes.
   - Add `GateControllerConfig.PauseRequested func() bool` and copy it into an immutable
     `GateController.pauseRequested` field, plus the pull-based `PauseRequested()` accessor that never
     takes `g.mu` (so it is safe to call while the gate mutex is held).
   - Extract `resetCheckpointCountersLocked(diary)` from `completeCheckpoint` so `completePause` can
     reuse the exact counter reset instead of duplicating it.
   - Add `completePause(diary)`: reset counters under the lock, then `completeRound` with
     `PhaseOutcome{Status: OutcomePaused, Summary: "paused at controller request"}`.
   - Add `ToolSofaPause` to `isAllowedDuringHumanPause` so Gate 1 can never deadlock a pause.

2. **Two gate points (`gates.go`)**
   - `PreToolUse`: short-circuit Gate 2 with `!g.PauseRequested()`, then insert Gate 2b (pause gate)
     after Gate 2 and before Gate 1; it consumes remediation grace and returns the pause denial.
   - `WrapHostTool`: same short-circuit on Gate 2 and the same Gate 2b block, following that
     function's manual `g.mu.Unlock()` convention and never granting grace to handoff kinds.

3. **`sofa_pause` tool (`protocol_tools.go`)**
   - `ToolSofaPause = "sofa_pause"`, registered right after `sofa_checkpoint` as
     `HostToolHandoff` with `checkpointSchemaJSON()` and the verbatim description from the blueprint.
   - `pauseHandler` mirrors `checkpointHandler` 1:1 (strict decode, nil arrays, `Validate`, workspace
     handoff validation with remediation accounting, `OnCheckpointRequested`) but first rejects any
     call made without a pause request and finishes with `completePause`.

4. **Remediation interlock (`remediation.go`)**
   - New constants `pauseRequestedDenialReason`, `pauseEscalationGuidance`,
     `pauseRemediationGraceDenialReason` and `pauseGateDenialLocked()`.
   - `RecordRemediableWorkspaceFailure` grants grace when `checkpointPending || PauseRequested()` and
     reports pause-awareness through a new `RemediationOutcome.PauseRequested` field.
   - `Guidance()` and `remediationGraceContextLocked` (now a `*GateController` method) switch to
     "Pause gate" / `sofa_pause` wording while a pause is requested, so no guidance points at the
     rejected `sofa_checkpoint`.

5. **Turn loop (`runner.go`)**
   - `WorkSessionConfig.PauseRequested` wired only into the Work `GateController`.
   - `pauseReminderPrompt` lives next to `checkpointReminderPrompt`.
   - First turn appends the pause reminder to `InitialPrompt` via a small `appendPromptSection`
     helper; later turns select `pauseReminderPrompt` in the first `switch` branch.
   - Snapshot `wasPauseRequested` before `runOneTurn` and increment `protocolAttempts` in that branch.

6. **Tests** — `internal/session/pause_gate_test.go` (package `session_test`) written first (Red),
   reusing the existing `mockHooks`, `guardHooks`, `fakeGitignoreHost`, `scriptedSession`,
   `scriptedOpener`, `callHostTool`, `callBuiltInTool` helpers.

## Files

| Action | Path |
| --- | --- |
| Modify | `internal/session/gates.go` |
| Modify | `internal/session/protocol_tools.go` |
| Modify | `internal/session/remediation.go` |
| Modify | `internal/session/runner.go` |
| Create | `internal/session/pause_gate_test.go` |
| Create | `specs/160-session-sofa-pause-tool-and-pause-gate/{spec,plan,tasks}.md` |

## Design decisions honoured

- D2: `sofa_pause` shares `DiaryInput`; only callable after the controller requested a pause.
- D3: pull-based `PauseRequested func() bool`; exemptions identical to
  `isExemptFromCheckpointGate`; `isCompletionKind` untouched.
- D4: `PauseRequested` never reaches QC / negotiation / arbitration gates.
- D17: remediation grant condition `checkpointPending || PauseRequested()`, pause-aware guidance,
  `sofa_pause` allowed during `mustPauseForHuman`, and `protocolAttempts` accounting.

## Verification

- `gofmt -l internal/session` (empty)
- `go vet ./...`
- `go test ./internal/session/... -count=1`
- `go test ./... -count=1`
- `go run ./scripts/check-go-quality.go`
- Forbidden-area check: `git diff --name-only HEAD | grep -E 'contracts/actors|internal/actor/gen/(merge|registry)|verification/tla|wontonsched'` (must be empty)
