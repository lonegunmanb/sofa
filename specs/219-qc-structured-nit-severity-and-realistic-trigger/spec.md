# Spec 219 — QC Structured `nit` Severity & Required `blocker` `realistic_trigger`

**Issue**: #125
**Slice**: Stage 13 Slice 219
**Scope**: `nib/session/` and `internal/session/` production code only (zero Actor / TLA+ /
`wontonsched` changes). Human-approved fixture-only tests repairs (QC-001 waived) add the missing
`WorkerDead` fake stub and `realistic_trigger` fixture fields in existing out-of-scope test files.

## Problem
`sofa_qc_open_issues` already supports `severity` (`blocker` / `suggestion`), but (1) QC can label
artificially contrived extreme mocks or minor non-blocking imperfections as `blocker` and force an
unnecessary `revise`; (2) models naturally use the term `nit` for non-blocking observations, which
the tool schema does not expose and which is not backed by a required realistic-trigger proof.

## Goals
1. Introduce first-class non-blocking severity `QCSeverityNit = "nit"` alongside `suggestion`.
2. Add `RealisticTrigger string` (`json:"realistic_trigger,omitempty"`) to `QCIssueInput` and
   `QCIssue`; `QCLedger.OpenIssues` atomically requires non-empty `realistic_trigger` for every
   `blocker` (including omitted default severity).
3. Surface `nit` and `realistic_trigger` in the `sofa_qc_open_issues` schema,
   `sofa_qc_list_issues` output, `FormatHistoryForPrompt`, and `FormatArbitratorExpertPrompt`, and
   guide QC prompts toward `nit` rather than abusing `blocker`.

## Acceptance
- `nit` and `suggestion` are non-blocking: `pass` is allowed with open nits/suggestions, and
  `revise` with zero open blockers is rejected.
- Batch `OpenIssues` containing any blocker without `realistic_trigger` fails atomically: no issue
  written and `next_seq` unchanged; error mentions `realistic_trigger` and `"nit"`/`"suggestion"`.
- Legacy snapshots (blockers/omitted severity/suggestions without `realistic_trigger`) restore
  cleanly and existing open blockers remain blocking.
- `FormatArbitratorExpertPrompt` renders `- Realistic trigger: <value>` only when non-empty and
  explicitly requires experts to scrutinize counterexample realism.
- QC built-in start/continuation prompts require realistic counterexamples and direct
  non-blocking minor observations to `nit`/`suggestion`.
