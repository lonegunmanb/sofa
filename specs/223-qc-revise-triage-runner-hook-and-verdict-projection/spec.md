# Feature Specification: QC Revise Triage Runner Hook and Verdict Projection

**Issue**: #127 Part 3/3
**Stage**: Stage 13
**Slice**: 223
**Status**: Implemented

## Summary

Wire the stateless QC revise-triage configuration (slice 221) and single-turn plain-text
LLM client/prompt parser (slice 222) into the `WorkerRunner` QC loop. Add the atomic
ledger downgrade primitive, isolate downgraded nits from downstream QC/duo-review
prompts, and project `original_decision`, `triaged_downgrades`, and
`triage_downgraded_ids` through logs, `sofa.qc.verdict`, `sofa.control.event`, and the
WebUI verdict bar.

## Functional Requirements

- **FR-1 Ledger primitive**: `QCLedger.DowngradeIssueToNit(id, actor, rationale string) error`
  atomically requires an existing unresolved blocker, changes severity to `nit` while
  keeping `Resolved == false`, and appends a `NegotiationHistory` entry with
  `Actor = actor`, `Action = "downgrade_to_nit"`, and `Rationale = rationale`. Existing
  `DowngradeIssue` remains unchanged.
- **FR-2 Runner hook placement**: `runQCRoundPhase` invokes `runReviseTriageGate` after
  `persistQCLedger`, only when the QC verdict is `revise`, and before the single
  authoritative `emitQCVerdictSummary` and `handleQCRevise`. Each `(epoch, round)` emits
  exactly one `qc_verdict_summary`.
- **FR-3 Parent cancellation wins**: The triage call runs under
  `context.WithTimeout(ctx, timeout)`. When it fails and `ctx.Err() != nil`, the gate
  returns `ctx.Err()` immediately and never enters `handleQCRevise`.
- **FR-4 Fail-open to keep_blocker**: For child timeout, HTTP/network errors, malformed
  JSON, or invalid/unknown-ID assessments with a live parent context, the gate emits
  `EventSessionWarning`, keeps all blockers, and normal `revise` negotiation proceeds.
- **FR-5 Full downgrade to pass**: Applying all `downgrade_to_nit` decisions persists
  the updated ledger, records the triage projection, flips `qcRes.Verdict.Decision` to
  `pass`, emits the one final summary, and returns `loopNext` (no rework, no
  `duo_review`).
- **FR-6 Partial downgrade isolation**: With remaining blockers the verdict stays
  `revise`; the persisted summary carries the triage projection; `handleQCRevise`, the
  `duo_review` expert prompt (`arbitration.go`), and crash-recovery prompt
  (`formatRecoveredQCPrompt`) receive only open blockers. `formatRecoveredQCPrompt`
  returns `""` when no blockers remain. `buildQCPrompt` lists blockers separately from
  informational-only non-blocking nits/suggestions.
- **FR-7 Projection schema**: `QCRoundVerdictSummary` adds optional
  `original_decision`, `triaged_downgrades`, and `triage_downgraded_ids` (`omitempty`).
  Legacy logs and `QCLedger` snapshots still deserialize.
- **FR-8 Event and UI projection**: `WSHub` and `EventIngestor` pass the three optional
  fields into `sofa.qc.verdict` and `sofa.control.event`; `web/src/api/types.ts` and
  `NodeInspectorDrawer.vue` show a compact `triaged -N` / `revise→pass` badge only when
  `triaged_downgrades > 0`.

## Non-Goals / Forbidden Areas

- No changes to `internal/actor/*`, `nib/actor/*`, or TLA+ specifications/proofs.
- No permissive change to legacy `qc_verdict_summary` logs or `QCLedger.Snapshot`.

## Acceptance Criteria

1. Two blockers fully downgraded -> one `sofa.qc.verdict` event with
   `decision="pass"`, `original_decision="revise"`, `triaged_downgrades=2`,
   `nit_count=2`, `blocker_count=0`; no rework, no duo review.
2. One of two blockers downgraded -> `handleQCRevise`, duo-review prompt, and recovered
   QC prompt see only the remaining blocker; downgraded nit does not block pass.
3. Parent cancellation returns `ctx.Err()` without `handleQCRevise`; child timeout and
   HTTP 500 fail open with `EventSessionWarning` and retain blockers.
4. Malformed JSON and unknown IDs are rejected/fail-open; prompt injection stays escaped.
5. Restart-persisted ledger/verdict projection and frontend badge render correctly;
   `npm run build`, `npx vitest run`, race tests, lint, and quality gates pass.
