# Issue #90 Change Summary

## Implemented

- Relaxed `EvaluateDuoReview` `uphold_qc` consensus to a normalized non-empty
  intersection of `FailedCriteria`; disjoint sets (including blank/duplicate-only
  sets) still escalate with `criteria_mismatch`. The payload continues to union both
  experts' failed criteria and both remediation plans reach the rework prompt.
- Added optional `max_arbitrations` to `arbitrator "duo_review"` with default `2`
  and `>= 1` validation, including HCL decoding, JSON snapshots, planner export,
  `applyeval`, `diverge`, and `worker/spec` cty snapshot decoding.
- Extended `QCLedger` with persisted `arbitration_executed` and `arbitrations_used`
  accounting, legacy snapshot compatibility (`arbitration_executed` maps to one used
  arbitration), negative-counter validation, and budget reset in the existing clear
  helper.
- Updated the worker runner to run `duo_review` on subsequent QC rejections while
  `qcRound >= trigger_after_round` and `arbitrations_used < max_arbitrations`.
  Budget exhaustion now pauses immediately in `WAITING_HUMAN` with the current
  checkpoint, artifacts fingerprint, result JSON, failed criteria, and usage counts;
  it does not fail the node or start another blind rework round.
- Added the exhaustion decision card and `fail` directive: options are `approve_e2`,
  `clarify_and_rework`, and `fail`. `approve_e2` keeps the exact checkpoint
  fingerprint invariant, `fail` deterministically fails on resume, and resume/restart
  never resets the persisted arbitration budget.

## Sibling Isolation

No changes were made to `internal/actor/run/**`, `internal/gitx/**`,
`internal/cli/ops_cmd.go`, or `DELETE /api/v1/runs/{id}` handlers.

## Verification

- `go vet ./...` passed.
- `go test ./... -count=1` passed.
- `go run ./scripts/check-go-quality.go` passed with 0 issues.
- Added focused coverage in `internal/session`, `internal/arbitrator/spec`,
  `internal/worker/spec`, `internal/planner`, `internal/applyeval`,
  `internal/diverge`, `internal/worker/runner`, and `internal/legacy/node`.
