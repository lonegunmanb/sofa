# Issue 138 — Implementation Plan

## Design
QC context-pressure handoff reuses the existing Work-session watermark machinery in `nib/session`:

1. **Governor** (`nib/session/context_governor.go`)
   - `DefaultMaxQCHandoffRotations = 2`, configurable via `SetMaxHandoffRotations` / `MaxHandoffRotations`.
   - `shouldEnterDraining` compares against `MaxHandoffRotations()` rather than the Work-only default.
2. **Gate Controller** (`nib/session/gates.go`)
   - `newGateContextGovernor(role, permissionMode)` clears the read-only exemption for `qc` and sets the QC rotation cap, while preserving read-only exemptions for other read-only roles.
   - Draining advisory/grace/deny logic for QC keeps read-only tools usable during grace, then denies non-protocol tools with a QC-specific handoff instruction; `sofa_qc_handoff` and all mounted QC ledger protocol tools (`sofa_qc_list_issues`, `sofa_qc_open_issues`, `sofa_qc_resolve_issues`) are exempt from grace consumption and locks.
   - QC handoff rotation is strictly model-initiated: tool settlement never invokes `MaybeForceLedgerHandoff`/ledger-only preemption for QC. `QCHandoffPromptGuidance` is appended to every QC turn prompt while draining (including grace-exhausted guidance and pressure arriving at a normal turn boundary), giving Codex and every other harness a model-visible opportunity to call `sofa_qc_handoff`.
   - `RecordQCHandoffSummary` / `ConsumeQCHandoffSummary` store the validated, redacted summary.
   - `Scrub` is carried through `GateControllerConfig`.
3. **Handoff Summary & Tool** (`nib/session/qc_handoff.go`, `nib/session/protocol_tools.go`)
   - `QCHandoffSummary` validation/normalization/redaction, compact prompt construction, and ledger snapshot formatting.
   - Complete summary and ledger strings are scrubbed before presentation truncation, with final prompt scrub retained as defense in depth; truncation backs off to a valid UTF-8 rune boundary.
   - Overlay continuation guidance branches on recorded overlay status (completed reuse, running recovery, not-run execution), with negation (`not yet started`) checked before terminal outcomes (`finished`/`completed`/`passed`/`failed`/`no longer running`) before active markers (`started`/`running`), and unknown statuses receiving neutral conditional guidance rather than an unconditional run directive.
   - `sofa_qc_handoff` schema + handler mounted in `QCProtocolTools` as `HostToolCheckpoint`; never calls workspace-validation hooks or submits a verdict.
4. **QC Rotation** (`nib/session/runner.go`)
   - `RunQCPhase` wires `RotateForContextHandoff` to `rotateQCSessionForContextHandoff`, which closes the saturated session, advances generation, opens a fresh session with cleared `SessionID`/`ResumeSessionID`, preserves the same `Round`/ledger/frozen setup, notifies session opened, and builds the seeded prompt with the redacted handoff summary and ledger snapshot.
   - The fresh handoff prompt is retained as `turnLoopParams.seedPrompt` and passed as `WatchdogTurnOptions.ContinuationPrompt`, so a first-fresh-turn transport failure before delivery replays the full seed (same round/overlay status) rather than the generic stall prompt.
   - `QCSessionConfig.Scrub` populated from `SecretRedactorFromContext(ctx)` in `internal/worker/runner/worker_runner.go`.
5. **Transitional Alias** (`internal/session/protocol_tools.go`)
   - Re-export `ToolSofaQCHandoff` for runner integration tests.

## Old-Path Parity Table
| Old Path | Behavior Before | Parity Preservation |
|---|---|---|
| `nib/session/context_governor.go` `ObserveContextPressure` / `IsExemptSession` | QC role exempt from context-pressure monitoring; no draining/rotation | QC now actively monitored with dedicated cap 2; other read-only roles remain exempt |
| `nib/session/gates.go` pre/host-tool handoff gates | Read-only QC roles denied protocol inputs before grace | QC draining allows read-only/QC tools during grace, then denies non-protocol tools with QC handoff guidance; protocol/handoff/QC ledger tools exempt from grace and lock |
| `nib/session/gates.go` tool settlement / turn preempt | Grace exhaustion auto-armed ledger-only rotation | QC never auto-rotates ledger-only; turn prompts carry model-visible QC handoff guidance and grace-exhausted deny reasons guide `sofa_qc_handoff` |
| `nib/session/protocol_tools.go` `QCProtocolTools` | Only open/resolve/submit/list issue tools | Adds `sofa_qc_handoff` mounted as `HostToolCheckpoint`; no control hooks/workspace mutation/verdict |
| `nib/session/qc_handoff.go` summary/ledger formatting | Raw-byte truncation could split UTF-8 and truncation preceded scrubbing | Scrub complete fields before truncation, final prompt scrub retained, byte bounds cut on rune boundaries; continuation guidance honors overlay status |
| `nib/session/runner.go` `RunQCPhase` | No rotation handler; saturation led to auto-compaction amnesia | `RotateForContextHandoff` opens fresh QC session in same round with redacted summary + retained ledger; transport retry before first delivery replays the full seed prompt |
| Work handoff (`RunWorkPhase` / `rotateSessionForContextHandoff`) | Work-specific cap 4 and workspace checkpoint hooks | Unchanged; QC uses separate cap and read-only path |

## Testing Strategy
- Unit tests in `nib/session/qc_handoff_test.go`:
  - context pressure -> handoff -> fresh session same round and verdict completion;
  - grace allows read-only then requires handoff;
  - rotation cap prevents infinite rotation;
  - redaction and invalid/premature handoff rejection;
  - Codex-style allowed-hook suppression over five sequential shell reads and watermark-at-turn-end both surface model-visible QC handoff guidance before rotation;
  - mounted QC ledger protocol calls (`sofa_qc_list_issues`) stay exempt at the grace boundary;
  - completed/running/not-run overlay continuation guidance;
  - transport break before first fresh-turn delivery replays the full handoff seed;
  - secret scrubbing before summary/ledger truncation;
  - multilingual handoff prompt stays valid UTF-8 through proto3 `StartTurnRequest` marshaling.
- Production-wired integration tests in `internal/worker/runner/qc_anti_amnesia_handoff_integration_test.go`:
  - same-round rotation, session id/resume cleared, handoff prompt contents, ledger resolution, read-only write denial after rotation;
  - rotation cap bounds session opens and final verdict completes.
- Regression runs for Work handoff and existing QC list-issues tests.

## Production Wiring
- `nib/session/protocol_tools.go:312` — `sofa_qc_handoff` mounted in `QCProtocolTools` as `HostToolCheckpoint`; handler at `nib/session/protocol_tools.go:1353` (pre-scrubs complete summary before `NormalizeAndValidate`).
- `nib/session/protocol_tools.go:316` — mounted `sofa_qc_list_issues` read-only host tool.
- `nib/session/read_budget.go:113` — `isExemptProtocolTool` exempts `sofa_qc_handoff` and QC ledger tools (`sofa_qc_list_issues`, `sofa_qc_open_issues`, `sofa_qc_resolve_issues`) from handoff grace/locks.
- `nib/session/runner.go:701` — `RunQCPhase` `RotateForContextHandoff` calls `rotateQCSessionForContextHandoff` (`nib/session/runner.go:813`).
- `nib/session/runner.go:842` — `rotateQCSessionForContextHandoff` consumes `ConsumeQCHandoffSummary` (`nib/session/gates.go:408` declares it) and builds the seeded handoff prompt.
- `nib/session/runner.go:1888` — `qcTurnPrompt` selects the retained seed or appends `appendQCHandoffPromptGuidance` (`nib/session/runner.go:1898`); `GateController.QCHandoffPromptGuidance` at `nib/session/gates.go:1109`.
- `nib/session/runner.go:1599` — `handleTurnPreemption` stores the fresh QC handoff prompt in `turnLoopParams.seedPrompt`; `runOneTurn` (`nib/session/runner.go:1852`) passes it as `WatchdogTurnOptions.ContinuationPrompt` at `nib/session/runner.go:1884` for transport retry replay.
- `nib/session/gates.go:248` — `NewGateController` configures `newGateContextGovernor` (`nib/session/gates.go:378`); `finishHandoffAfterToolLocked` (`nib/session/gates.go:1040`) refuses QC ledger-only rotation; `PendingTurnPreempt` ignores forced ledger for QC.
- `nib/session/gates.go:397` — `RecordQCHandoffSummary`; declaration of `ConsumeQCHandoffSummary` at `nib/session/gates.go:408` (production caller `nib/session/runner.go:842`).
- `nib/session/qc_handoff.go:118` — rune-safe `truncateQCHandoffText`; `SanitizeQCHandoffSummary` at `:130`; overlay guidance at `:241`; ledger formatter scrub-before-truncate at `:279`.
- `nib/session/context_governor.go:299` — `shouldEnterDraining` honors `MaxHandoffRotations()`.
- `internal/worker/runner/worker_runner.go:835` — production `SecretRedactorFromContext(ctx)` wired to `qcCfg.Scrub`.
- `internal/session/protocol_tools.go:17` — transitional `ToolSofaQCHandoff` alias.
