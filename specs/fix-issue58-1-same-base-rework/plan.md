# Implementation Plan: Same-Base Rework Checkpoint Preservation

## Approach

- Extract one shared `applyReworkBaselineLocked` helper used by both `AdvanceForRework` branches.
  It compares the requested `(BaseSHA, BasedSource)` pair with the persisted dispatch snapshot and
  returns whether persistence is needed and whether the baseline really changed.
- Keep the same-SHA/ref-only path non-destructive; only a real base change (or explicit
  `ClearCheckpoints`) clears checkpoints and the QC snapshot.
- Add `session.ClearQCLedgerArbitrationState`, which validates through `QCLedger.Restore`, preserves
  `history`/`next_seq`, and re-serialises only the two arbitration flags as zero.
- Treat any QC snapshot validation error as a local fault boundary: keep the original bytes and do
  not fail `AdvanceForRework`.
- Reset `Dispatch.BaseAnchorRef` only on a real base change.

## Files

- `internal/session/qc_ledger.go` — new snapshot-clearing helper.
- `internal/actor/node/actor.go` — shared baseline helper and both `AdvanceForRework` branches.
- `internal/session/qc_ledger_clear_test.go` — helper regression tests.
- `internal/actor/node/node_test.go` — actor checkpoint/ref/base/corrupt-snapshot regressions.
- `internal/worker/runner/runner_test.go` — fail-closed corrupt snapshot regression.

## TDD Order

1. Red: add session helper tests and NodeActor/WorkerRunner regression tests.
2. Green: implement `ClearQCLedgerArbitrationState` and the shared baseline-change helper.
3. Refactor: remove duplicated branch logic; run targeted tests, then the full quality gate.

## Constitution Check

- Spec-first artifacts exist before production edits.
- Red tests precede production changes for every requirement.
- Pure domain logic stays in `internal/session`; actor state remains deterministic and fenced.
- No suspended Stage 7 Track A or `wontonsched` files are touched.
