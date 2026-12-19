# Implementation Plan: Slice 223 QC Revise Triage Runner Hook and Verdict Projection

## Overview

Add `QCLedger.DowngradeIssueToNit`, implement a focused `runReviseTriageGate` in a new
file `internal/worker/runner/revise_triage_phase.go`, wire it at the exact point in
`runQCRoundPhase` before the authoritative verdict summary and `handleQCRevise`, switch
downstream blocker consumers to `OpenBlockerIssuesSnapshot()`, and thread the three
optional triage fields through the summary, WSHub, EventIngestor, and Vue drawer.

## Affected Files

- `internal/session/qc_ledger.go` — add `DowngradeIssueToNit` (existing `DowngradeIssue`
  untouched).
- `internal/worker/runner/revise_triage_phase.go` — new gate with timeout/parent-cancel
  separation, fail-open warning, strict assessment validation, ledger downgrades and
  persistence, projection recording, single-summary emission.
- `internal/worker/runner/run_phases.go` — reset per-round projection and invoke gate
  before `emitQCVerdictSummary` / `handleQCRevise`.
- `internal/worker/runner/arbitration.go` — `runDuoReviewExperts` uses
  `OpenBlockerIssuesSnapshot()`.
- `internal/worker/runner/worker_runner.go` — `formatRecoveredQCPrompt` uses
  `OpenBlockerIssuesSnapshot()` and returns `""` with no blockers; `buildQCPrompt`
  partitions blockers vs informational nits/suggestions.
- `internal/worker/runner/qc_verdict_summary.go`, `run_state.go` — optional triage summary
  fields and per-round projection state.
- `internal/server/ws_hub.go` — forward triage fields into `QCVerdictEventInput`.
- `internal/mcpserver/event_ingestor.go` — carry optional triage fields in
  `QCVerdictEventInput` and the `sofa.qc.verdict` journal data map (and therefore
  `sofa.control.event`).
- `web/src/api/types.ts`, `web/src/components/NodeInspectorDrawer.vue` — optional types and
  compact triage badge.
- Tests: `internal/session/qc_ledger_nit_trigger_test.go`,
  `internal/worker/runner/revise_triage_phase_test.go`,
  `internal/worker/runner/revise_triage_phase_e2e_test.go`,
  `internal/mcpserver/qc_verdict_event_test.go`,
  `web/src/__tests__/node-inspector-qc-verdicts.spec.ts`.

## Old-Path Parity Table

| Existing path / contract | How preserve | Verification |
|---|---|---|
| `QCLedger.DowngradeIssue` (QC negotiation downgrade to suggestion) | Keep implementation unchanged; add separate `DowngradeIssueToNit` that only targets open blockers and writes `downgrade_to_nit` history. | Existing ledger severity tests + `TestQCLedgerDowngradeIssueToNit`, `TestQCLedgerDowngradeIssueToNitRejectsInvalidRequests`, `TestQCLedgerDowngradeIssueLegacyParity`. |
| `runQCRoundPhase` non-revise (`pass`) and revise flows without triage | Non-revise rounds emit the same summary and return `loopNext`; revise rounds with disabled triage, no blockers, all `keep_blocker`, or fail-open emit one normal `revise` summary and proceed to `handleQCRevise`. | Existing `qc_verdict_summary_test.go` / `qc_verdict_rework_test.go` + new phase tests. |
| Single `qc_verdict_summary` per `(epoch, round)` | Move emission into the gate decision path so every outcome emits exactly once; add deterministic event-id assertion. | `TestReviseTriagePhase_FullDowngradeEmitsSinglePassSummary`, `TestReviseTriagePhase_RunnerRunFullDowngradeSkipsReworkAndEmitsSinglePassSummary`, `TestRecordQCVerdictProjectsTriageFields`. |
| `QCLedger.Snapshot` / legacy `qc_verdict_summary` JSON | New summary fields are `omitempty` additions; ledger snapshot schema unchanged (severity already supports `nit`). | Parse legacy JSON test + ledger snapshot restore test. |
| `formatRecoveredQCPrompt` and `buildQCPrompt` | Recovered prompt returns `""` when zero blockers; build prompt retains blocker listing and adds separate informational-only nit/suggestion section. | `TestReviseTriagePhase_PartialDowngradeKeepsRemainingBlockerIsolated`, `TestReviseTriagePhase_ZeroBlockersRecoveredPromptIsEmptyAndGateSkips`, `TestLookupReviseTriageProviderAndBuildPromptPartition`. |
| `duo_review` expert inputs | `runDuoReviewExperts` now reads `OpenBlockerIssuesSnapshot()` so downgraded nits are never sent. | `TestReviseTriagePhase_PartialDowngradeKeepsRemainingBlockerIsolated` (asserts `duoReviewBlockingIssues` returns only the remaining blocker). |
| `sofa.qc.verdict` / `sofa.control.event` event payload | Existing fields unchanged; three triage fields added only when non-empty/non-zero. | `TestRecordQCVerdictProjectsTriageFields` and `TestRecordQCVerdictOmitsTriageFieldsWhenAbsentOrZero`. |
| `NodeInspectorDrawer` verdict bar | No visual change when `triaged_downgrades` is absent/0; compact badge only when > 0. | Existing Vitest cases + triage badge cases in `web/src/__tests__/node-inspector-qc-verdicts.spec.ts`. |

## Validation Strategy

- Red-first unit tests for ledger primitive and fail-open / cancel separation.
- Runner phase tests with fake `ReviseTriageCompleter` capturing one summary event each.
- Real `EventIngestor.RecordQCVerdict` + query test asserting serialized `sofa.qc.verdict`
  and `sofa.control.event` payloads.
- `cd web && npm ci && npm run build && npx vitest run`.
- `go test -race -count=1 ./internal/session/... ./internal/worker/runner/... ./internal/mcpserver/... ./internal/server/...`
  and `golangci-lint run` on changed packages.
