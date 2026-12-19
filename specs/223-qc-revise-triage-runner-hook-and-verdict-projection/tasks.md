# Tasks: Slice 223 QC Revise Triage Runner Hook and Verdict Projection

## Spec & Plan
- [x] Write `spec.md` and `plan.md` including the Old-Path Parity Table before production edits.

## Ledger Primitive
- [x] Add `QCLedger.DowngradeIssueToNit(id, actor, rationale string) error` with atomic blocker/unresolved validation and `downgrade_to_nit` audit entry.
- [x] Add negative/adversarial ledger tests (non-blocker, resolved, unknown, empty actor/rationale, legacy `DowngradeIssue` parity).

## Runner Hook & Downstream Isolation
- [x] Implement `runReviseTriageGate` with child timeout, parent-`ctx.Err()` priority, fail-open `EventSessionWarning`, strict assessment validation, ledger persistence, and projection recording.
- [x] Wire the gate in `runQCRoundPhase` after `persistQCLedger` and before the single `emitQCVerdictSummary` / `handleQCRevise`.
- [x] Switch `arbitration.go` and `formatRecoveredQCPrompt` to `OpenBlockerIssuesSnapshot()`; return `""` when no blockers; partition `buildQCPrompt` blockers vs informational nits.
- [x] Add phase tests: full `revise->pass` single event, partial downgrade zero leak, child timeout/HTTP 500 fail-open, parent cancel immediate abort, malformed/unknown ID rejection, disabled config bypass, persisted projection.

## Verdict Summary & Event/UI Projection
- [x] Add optional `original_decision`, `triaged_downgrades`, `triage_downgraded_ids` to `QCRoundVerdictSummary` and per-round reset/projection helpers.
- [x] Forward optional triage fields through `WSHub` and `EventIngestor` (`sofa.qc.verdict` + `sofa.control.event`).
- [x] Extend `web/src/api/types.ts` and `NodeInspectorDrawer.vue` with compact `triaged -N` / `revise→pass` badge only when `triaged_downgrades > 0`.
- [x] Add EventIngestor and Vitest coverage for projection presence and legacy omission.

## Verification Artifacts
- [x] Run targeted race tests, `golangci-lint`, `nibboundary`, `cd web && npm ci && npm run build && npx vitest run`.
- [x] Write `/.sofa/artifacts/summary.md` with `## Production Wiring` and `## Rerun & Compat Tests`.
