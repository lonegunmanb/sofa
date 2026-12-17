# Tasks — Issue #90

## Task 1 — Characterization and red tests for consensus intersection
- [x] Add unit tests in `internal/session/arbitration_test.go` covering overlapping,
  disjoint, identical, empty/blank, duplicate, and union remediation payload cases.

## Task 2 — Implement intersection-based `EvaluateDuoReview`
- [x] Replace exact-equality `uphold_qc` consensus with non-empty normalized
  intersection; keep `criteria_mismatch` only for disjoint sets.
- [x] Verify merged failed criteria and both remediation plans reach the rework prompt.

## Task 3 — `max_arbitrations` schema, defaults, validation, codecs, and exports
- [x] Add `DefaultMaxArbitrations = 2` and `MaxArbitrations` to `DuoReviewConfig`.
- [x] Decode, validate (`>= 1`), clone, marshal/unmarshal, and cty-decode/export the field.
- [x] Wire planner, `applyeval`, `diverge`, and `worker/spec` snapshot paths.
- [x] Add table-driven tests for defaults, valid values, invalid values, and round-trips.

## Task 4 — Persist and account `arbitrations_used` in the QC ledger
- [x] Extend `QCLedger` snapshot/restore with an arbitration counter and helpers.
- [x] Add tests for increment, snapshot/restore, and legacy snapshot compatibility.

## Task 5 — Multi-round arbitration and exhaustion pause
- [x] Allow arbitration at `qcRound >= trigger_after_round` while budget remains.
- [x] Escalate to `WAITING_HUMAN` when budget is exhausted and QC rejects again.
- [x] Build exhaustion decision payload/card preserving checkpoint/workspace with
  `approve_e2`, `clarify_and_rework`, and `fail` options.
- [x] Add `fail` directive handling and resume behavior without resetting the budget.
- [x] Add runner unit tests for multiple arbitrations, exhaustion pause, resume paths,
  and restart persistence.

## Task 6 — Quality gates and summary
- [x] Run `gofmt`, targeted `go test`, and `go run ./scripts/check-go-quality.go`.
- [x] Update this task list to all `[x]` and write `summary.md` plus
  `/.sofa/artifacts/summary.md`.
