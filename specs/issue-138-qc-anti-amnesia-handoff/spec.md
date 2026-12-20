# Issue 138 — QC Anti-Amnesia Context-Pressure Handoff

## Problem
QC sessions paused on `context_pressure` can hit the harness's internal auto-compaction before the audit finishes. The QC agent then loses its audited file list, verified findings, draft issues, and planned overlay test inside the same `session_id`, restarting the audit from scratch. Work sessions already avoid this cliff edge through proactive watermark handoff and fresh-session rotation, but QC sessions were exempt from context-pressure monitoring because they run read-only.

## Goal
Extend the existing proactive context-pressure handoff and fresh-session rotation to read-only QC sessions while preserving every QC invariant.

## Functional Requirements
1. **Monitor QC context pressure**: QC sessions (`session_role == "qc"`) are no longer exempt from context-pressure watermark monitoring. At the 80% handoff watermark, the QC gate controller enters handoff-draining mode with a bounded grace window.
2. **Structured QC handoff tool**: QC sessions mount `sofa_qc_handoff` accepting structured JSON:
   - `audited_files` (required, non-empty)
   - `verified_findings`
   - `open_issue_ids`
   - `overlay_test_design`
   - `overlay_test_status`
   - `remaining_checks` (required, non-empty)
   The handler validates and redacts the summary, stores it on the gate controller, and arms handoff preemption. Complete summary strings and ledger fields are scrubbed with the configured secret redactor before presentation truncation, and byte bounds are cut back to valid UTF-8 rune boundaries so the proto3 `StartTurnRequest.prompt` is always valid UTF-8. It never mutates the workspace, calls control-plane checkpoint hooks, or submits a premature verdict.
3. **Grace-period behavior**: While draining and within grace, read-only/QC business tools remain usable. After grace expires, non-protocol tools are denied with a QC-specific handoff instruction. Protocol tools (including mounted QC ledger calls `sofa_qc_list_issues`, `sofa_qc_open_issues`, and `sofa_qc_resolve_issues`) and `sofa_qc_handoff` remain exempt from both grace consumption and handoff locks. Host-side tool settlement never auto-rotates QC ledger-only; the model must receive a model-visible turn prompt carrying the QC handoff guidance (covering watermark pressure at a normal turn boundary and harnesses such as Codex that suppress advisory context on allowed tool hooks) and a visible opportunity to call `sofa_qc_handoff` before rotation.
4. **Fresh QC session in the same round**: On preemption, `RunQCPhase` closes the saturated QC session, advances the generation, and opens a fresh QC session with `SessionID` and `ResumeSessionID` cleared. The fresh session receives the original QC prompt seeded with the compact, redacted QC handoff summary and the current QC issue ledger/rulings snapshot. Continuation guidance honors the recorded overlay test state: completed overlays reuse the recorded result without rerunning, in-flight overlays recover the existing process result, and only not-yet-run overlays are started. If the first fresh turn fails before delivery and the standard transport retry reopens the session, the full handoff seed prompt (same round and overlay status) is replayed instead of a generic stall continuation prompt. The QC round number, ledger, frozen commit pin, criteria, and read-only sandboxing are preserved.
5. **Bounded rotations**: QC handoff rotations are capped at 2 per QC round (`DefaultMaxQCHandoffRotations`). After the cap is reached, further handoff requests are rejected with a watermark/rotation-limit message, preventing infinite rotation loops.
6. **Read-only enforcement after rotation**: Fresh QC sessions remain in read-only mode; workspace-mutating tools are denied before and after rotation.

## Non-Functional / Compatibility Requirements
- Zero regressions to Work-session context handoff; Work keeps `DefaultMaxHandoffRotations = 4`.
- QC redaction uses the production `SecretRedactorFromContext(ctx)` via `QCSessionConfig.Scrub`.
- No new dependencies; all logic stays in `nib/session` (transport-free) with wiring in `internal/worker/runner` and the transitional alias in `internal/session`.

## Acceptance Criteria
- QC `context_pressure` triggers `sofa_qc_handoff`, rotates to a fresh QC session in the same round, and the fresh session submits the verdict cleanly.
- QC issue ledger, frozen commit, and anti-resurrection rulings survive rotation.
- Rotation cap prevents infinite QC rotation loops.
- Read-only enforcement remains intact after rotation.
- Secret redaction (before truncation, in both summary and ledger strings) and invalid/premature handoff rejection are covered by tests.
- Codex-style five sequential allowed shell reads and watermark-at-turn-end pressure both surface model-visible QC handoff guidance before any rotation.
- Mounted QC ledger protocol calls remain usable at the grace boundary without consuming grace.
- Overlay continuation guidance honors completed/running/not-run status, the handoff seed is replayed on transport retry before first delivery, and multilingual handoff prompts stay valid UTF-8 through the protobuf turn prompt boundary.
