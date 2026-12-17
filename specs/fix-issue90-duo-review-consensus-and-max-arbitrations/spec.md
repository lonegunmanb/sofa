# Fix Issue #90: Non-empty Intersection Consensus and Bounded `max_arbitrations`

## Problem

`duo_review` currently treats `uphold_qc` as consensus only when both experts report
exactly the same `FailedCriteria` set. Any difference escalates to a human even when
the experts agree on at least one failed criterion. The protocol also allows only a
single arbitration at `trigger_after_round`; when that arbitration does not resolve
the QC disagreement, the node either burns more blind QC rounds until `max_qc_rounds`
or fails instead of giving the operator a controlled decision point.

## Requirements

### R1 — Intersection-based `uphold_qc` consensus

When both experts return `verdict = uphold_qc`:

- If `expert1.FailedCriteria ∩ expert2.FailedCriteria != ∅` (after trimming,
  removing blanks, and de-duplicating), route to `ArbitrationActionProceedE3`.
- The arbitration payload must carry the merged (union) failed criteria and the
  rework prompt must carry both experts' remediation plans.
- Escalate with `ArbitrationSplitReasonCriteriaMismatch` only when the two normalized
  failure sets are completely disjoint (`A ∩ B == ∅`).
- Blank criteria and duplicate entries must not create a false intersection.

### R2 — Optional `max_arbitrations` on `arbitrator "duo_review"` blocks

- Add optional `max_arbitrations` integer attribute, default `2`, required to be
  `>= 1`.
- Reject non-integer, zero, negative, unknown, or unsupported values with a clear
  plan-time diagnostic.
- Wire the field through the arbitrator spec, JSON snapshots, planner export,
  `applyeval`, `diverge`, worker spec decoding, and worker runner execution.
- Preserve backward compatibility when older JSON/cty snapshots omit the field by
  decoding to the default `2` where a zero value would otherwise be invalid.

### R3 — Subsequent arbitrations while budget remains

- `duo_review` may run again on later QC rejections when
  `qcRound >= trigger_after_round` and `arbitrations_used < max_arbitrations`.
- `arbitrations_used` persists in the QC ledger so epoch restarts and human resumes
  cannot reset the consumed budget.
- Each completed expert consultation consumes one arbitration, including a
  consultation that ends in a split/override human escalation.

### R4 — Exhaustion behavior

- When `arbitrations_used >= max_arbitrations` and QC rejects again, the runner must
  immediately pause the node in `WAITING_HUMAN` instead of burning another blind
  rework or immediately marking the node `FAILED`.
- The pause must preserve the current workspace/checkpoint and emit a human decision
  card with three options:
  1. approve the current work (`approve_e2` semantics),
  2. provide a human directive and rework (`clarify_and_rework` with non-empty text),
  3. fail the node (`fail`).
- The card must not require expert remediation plans (none exist for an exhausted
  budget) and must render useful context (round, arbitrations used/max, QC summary,
  open failed criteria).
- Answering `fail` must fail the node deterministically on resume.
- Answering `approve_e2` must retain the existing exact-checkpoint fingerprint
  invariant.
- Answering `clarify_and_rework` must run the existing human-directive rework path;
  if QC rejects again with the budget still exhausted, the node pauses for human
  again rather than blindly reworking.

### R5 — Sibling isolation and quality gates

- Do not modify `internal/actor/run/**`, `internal/gitx/**`, `internal/cli/ops_cmd.go`,
  or `DELETE /api/v1/runs/{id}` handlers (parallel `fix_issue_91` ownership).
- All production Go code must satisfy root `.golangci.yml` hard gates
  (`funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`, `bodyclose`,
  `durationcheck`, `nolintlint`).
- `gofmt`, targeted unit tests, and `go run ./scripts/check-go-quality.go` must pass.

## Acceptance Scenarios

1. Experts uphold QC with `{a, b}` and `{b, c}` -> `proceed_e3`, merged criteria
   `{a, b, c}`, both remediation plans in the rework prompt.
2. Experts uphold QC with `{a}` and `{b}` -> `escalate_split_human` with
   `criteria_mismatch`.
3. Experts uphold QC with blank/duplicate-only sets -> disjoint -> `criteria_mismatch`.
4. HCL omits `max_arbitrations` -> planned value `2`; sets `1`, `2`, `5` -> preserved;
   sets `0`, `-1`, `1.5`, `"2"` -> rejected.
5. Runner at round `trigger_after_round` with budget `2` runs arbitration #1; a later
   QC rejection runs arbitration #2; a third rejection pauses in `WAITING_HUMAN` with
   the exhaustion card and does not fail or rework.
6. Exhaustion card `approve_e2` resumes exact checkpoint and succeeds; `fail` marks
   the node failed; `clarify_and_rework` reworks with the human directive.
7. Restart/resume preserves `arbitrations_used` from the persisted QC ledger.
