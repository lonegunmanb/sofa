# Implementation Plan — Issue #90

## Constitution Check

- **Spec-first**: This specification, plan, and tasks live under
  `specs/fix-issue90-duo-review-consensus-and-max-arbitrations/` before code edits.
- **TDD**: Add failing unit tests for intersection routing, HCL decoding/validation,
  snapshot/export round-trips, and runner budget/exhaustion behavior before or with the
  minimal production changes.
- **Pure core**: `EvaluateDuoReview`, HCL decoding, cty decoding, and ledger accounting
  stay deterministic and side-effect-free. Runner tests use existing fakes.
- **Surgical**: Changes stay within arbitrator/session/worker runner/applyeval/diverge
  wiring and never touch `fix_issue_91` files.

## Design

### 1. Consensus router (`internal/session/arbitration.go`)

Replace `failedCriteriaSetsEqual` with normalized set-intersection logic:

- Normalize each expert's criteria (trim, drop empties, de-duplicate, sort).
- `criteriaIntersect(a, b)` returns true when any normalized criterion is present in both.
- On `uphold_qc` + `uphold_qc`, return `ArbitrationActionProceedE3` when intersecting;
  otherwise return `escalate_split_human` with `ArbitrationSplitReasonCriteriaMismatch`.

### 2. Schema and snapshots

- `internal/arbitrator/spec/registry.go`: add `DefaultMaxArbitrations = 2`.
- `internal/arbitrator/spec/schema.go`: add `MaxArbitrations int` to `DuoReviewConfig`,
  clone it, allow `max_arbitrations`, decode via `optionalWholeIntPtr`, reject `< 1`.
- `internal/arbitrator/spec/json_codec.go`: include `max_arbitrations` in wire struct,
  marshal/unmarshal, and normalize omitted zero to the default for backward compatibility.
- `internal/worker/spec/qc.go`: default and decode `max_arbitrations` from cty snapshots;
  validate `>= 1` in `ValidateQCArbitrator`.
- `internal/planner/export.go`: export `max_arbitrations` in `encodeArbitratorConfig`.
- `internal/applyeval/eval.go` / `context.go`: ensure snapshots round-trip through
  `DecodeArbitratorConfigValue` and `LookupArbitratorConfig`; add tests if a context/plan
  path drops the field.
- `internal/diverge`: ensure exported `arbitrator` plan data / cty override snapshots keep
  `max_arbitrations` (via planner/worker-spec decoding; adjust export helpers if an
  explicit arbitrator HCL writer drops it).

### 3. Runner budget and exhaustion

- Extend persisted QC ledger state with an explicit arbitration counter (for example
  `ArbitrationsUsed int`) while retaining legacy `ArbitrationExecuted` compatibility.
  Provide increment/read/restore helpers and include it in snapshots.
- Replace the single-shot gate in `maybeRunArbitration` with:
  - `duo == nil` -> skip;
  - `arbitrationsUsed >= maxArbitrations` -> skip to exhaustion handler;
  - `qcRound < trigger_after_round` -> skip;
  - otherwise run arbitration and increment the counter.
- Update `handleQCRevise` ordering:
  1. If budget remains and `qcRound >= trigger_after_round`, run arbitration.
  2. If budget is exhausted (`arbitrations_used >= max_arbitrations`), pause in
     `WAITING_HUMAN` with the exhaustion decision payload before `exhaustQC` /
     `MaxQCRounds` failure logic.
  3. Otherwise keep existing `MaxQCRounds` / negotiation / rework behavior.
- Generalize `pauseForArbitration` (or add a sibling helper) so exhaustion can save the
  current checkpoint and build a decision payload without expert opinions.
- Add `ArbitrationDirectiveFail = "fail"` (and payload exhaustion metadata) in
  `nib/worker/executor` (and aliases if needed). Update node actor card construction and
  directive validation to support the exhaustion card's three options.
- Update runner resume handling: `fail` -> `StatusFailed` with a clear reason;
  `approve_e2` -> existing exact-checkpoint publish; `clarify_and_rework` -> existing
  human-directive rework.
- Ensure `ArbitrationCompleted`/directive resume logic does not reset persisted
  `arbitrations_used` and does not re-run arbitration before the next QC rejection.

## Verification

- Targeted unit tests in `internal/session`, `internal/arbitrator/spec`,
  `internal/worker/spec`, `internal/planner`, `internal/applyeval`, `internal/diverge`,
  `internal/legacy/node` (if touched), and `internal/worker/runner`.
- `gofmt` on changed files.
- `go test ./internal/session/... ./internal/arbitrator/... ./internal/worker/spec/...
  ./internal/planner/... ./internal/applyeval/... ./internal/diverge/... ./internal/worker/runner/...`
- `go run ./scripts/check-go-quality.go`.
