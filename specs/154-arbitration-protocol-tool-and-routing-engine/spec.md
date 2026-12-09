# Feature Specification — Slice 154: Expert opinion protocol tool, deterministic duo-review router and arbitration prompts

**Feature directory**: `specs/154-arbitration-protocol-tool-and-routing-engine/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage10/154-arbitration-protocol-tool-and-routing-engine.md` (verbatim authority)
**Upstream**: `docs/stage10/README.md` §1.6/§1.7/§1.8, `docs/stage10/qc-duo-review-arbitration-design.md` §5/§6.2
**Depends on**: none (pure `internal/session` domain layer; no Actor, container or HTTP dependency)

## 1. Summary

This slice freezes the language-independent core of the `duo_review` arbitration protocol inside
`internal/session`:

1. the read-only `ArbitratorEvidence` / `ArbitratorOpinion` value types, the
   `ValidateArbitratorOpinion` guard and the `sofa_arbitrator_submit_opinion` protocol tool;
2. the deterministic, zero-extra-LLM router `EvaluateDuoReview`, covering all six routing paths
   (Gatekeeper veto, scenario 2 override, scenario 1 `proceed_e3`, scenario 3 split);
3. three deterministic prompt builders: independent expert diagnosis, arbitration rework with all
   original QC `RepairHint` values physically stripped, and the stateless fresh-QC notice that
   tells the new QC about the human decision;
4. `QCLedger.SupersedeAllOpenIssues` plus the cross-epoch `ArbitrationExecuted` /
   `PendingFreshQC` flags so an arbitration-triggered `e3` can pass a stateless fresh QC and can
   never be replayed twice;
5. `RunArbitratorPhase`, a `RunQCPhase`-aligned read-only protocol session that terminates only
   after a valid `sofa_arbitrator_submit_opinion`.

## 2. User stories

### US1 — Validate an expert opinion

**As** the host **I want** every expert opinion validated before it influences routing **so that**
a malformed or fabricated verdict can never release or block a node.

**Acceptance**
- `verdict` must be exactly `overrule_qc` or `uphold_qc`
  (`verdict must be "overrule_qc" or "uphold_qc"`).
- `summary` must be non-empty after trimming (`summary is required`).
- `overrule_qc` must carry no `failed_criteria`
  (`overrule_qc verdict must not include failed_criteria`) and at least one evidence entry whose
  `file` is non-empty and whose `line > 0`
  (`overrule_qc verdict requires at least one file:line evidence entry`).
- `uphold_qc` must list at least one criterion
  (`uphold_qc verdict requires at least one failed_criterion`); every key must exist in
  `qc.criteria` (`unknown criterion %q in failed_criteria`), deduplicated and ascending, and the
  opinion must carry a non-empty `remediation_plan`
  (`uphold_qc verdict requires a non-empty remediation_plan`).

### US2 — Deterministic routing

**As** the engine **I want** one pure function to map both expert opinions to an action **so
that** routing is reproducible and unit-testable with zero extra LLM calls.

**Acceptance**
- `GatekeepersPassed == false` returns an error (`gatekeepers did not pass`).
- both `overrule_qc` → `pass_override`, or `confirm_override_human` when
  `RequireHumanConfirmOnOverride` is set.
- both `uphold_qc` with identical normalized `failed_criteria` sets → `proceed_e3`.
- both `uphold_qc` with different sets → `escalate_split_human` / `criteria_mismatch`.
- any mixed verdict → `escalate_split_human` / `verdict_conflict`.

### US3 — Prompt construction without QC contamination

**As** the runner **I want** deterministic prompts **so that** experts diagnose independently and
the arbitration rework turns into a fresh QC cannot inherit stale QC repair hints.

**Acceptance**
- `FormatArbitratorExpertPrompt` carries the Spec (`prompt` + `criteria`), the latest passing
  Gatekeeper summary, the original QC ledger, the read-only contract and the hard instruction to
  call `sofa_arbitrator_submit_opinion`; it never carries the sibling expert's opinion.
- `FormatArbitrationReworkPrompt` keeps `ID`/`Criterion`/`Message`/`Path`/`Evidence` and injected
  expert remediation plans or human clarification, and never renders `QCIssue.RepairHint`.
- `FormatFreshQCArbitrationNotice` carries only the Spec, criteria, the latest Gatekeeper summary
  and the truncated `BaseSHA..HEAD` diff; when a human decision exists it states that the human
  operator has made the final decision and requires the new QC to accept strictly according to
  the human-approved plan.

### US4 — Ledger supersede and cross-epoch flags

**As** the host **I want** arbitration to archive stale blockers and remember that an arbitration
already happened **so that** a fresh QC can pass and a resumed epoch never runs the experts twice.

**Acceptance**
- `SupersedeAllOpenIssues(reason, round)` resolves every open issue, records
  `ResolutionEvidence = reason`, clears `PendingFreshQC`, and returns the count.
- after superseding, `SubmitVerdict("pass", ...)` succeeds because no open blockers remain.
- `MarkArbitrationExecuted(pendingFreshQC)`, `ArbitrationExecuted()` and `PendingFreshQC()`
  round-trip through `Snapshot`/`Restore`.

### US5 — Read-only arbitration session

**Acceptance**
- `RunArbitratorPhase` mounts `sofa_arbitrator_submit_opinion` and returns the normalized opinion.
- a session that never submits a valid opinion fails with `ErrProtocolAttemptsExhausted` after
  `MaxProtocolAttempts`; a rejected submission consumes one protocol attempt.
- the tool handler force-overwrites `expert_role` with the host-assigned role.

## 3. Out of scope (frozen boundaries)

Zero changes to `internal/worker/runner/*`, `internal/actor/*`, `internal/sandbox/*` and `web/*`;
zero new Actors; no `QCIssue` JSON rename and no change to existing
`sofa_qc_report_issue` / `sofa_qc_submit_verdict` behaviour.
