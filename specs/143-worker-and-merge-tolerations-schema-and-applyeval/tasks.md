# Tasks: Taint/Toleration Primitives and `tolerations` HCL Schema, Apply-Time Evaluation, and `diverge` Contract (`143-worker-and-merge-tolerations-schema-and-applyeval`)

**Input**: Design documents from `/specs/143-worker-and-merge-tolerations-schema-and-applyeval/`
**Prerequisites**: `spec.md`, `plan.md`
**Blueprint**: `docs/stage9/143-worker-and-merge-tolerations-schema-and-applyeval.md`

## Phase 1: Tests First (Red Phase — MUST fail before implementation)

- [x] T001 [US1][US2][US5] Add `internal/spec/taints_test.go`: valid/invalid token tables (including the 128/129-byte boundary), `NormalizeTaintSet` dedupe/sort/64-vs-65 cap with duplicate-aware cap, `ToleratesAll` table, and `EvalTolerationsValue` known/null/wholly-unknown/typed-unknown/null-element/non-string/illegal-token table.
- [x] T002 [US3][US4][US5] Add `internal/worker/spec` tests: static list normalizes (`["canary","gpu","canary"]` → `["canary","gpu"]`), illegal token fails at Plan, upstream-driven unknown tolerations decode without panic and produce a non-empty `DeferredExpression`, and outer `dynamic_worker` / `serialized_worker` top-level `tolerations` is rejected with `unsupported argument "tolerations"` while worker elements accept it.
- [x] T003 [US6] Add `internal/merge/spec/schema_test.go` cases: static `tolerations` normalized, deferred `tolerations` keeps a non-empty `TolerationsExpr` without failing Plan, and invalid static token fails.
- [x] T004 [US1][US6] Add `internal/planner` assertions that planned `worker` configs export `tolerations` and planned `merge` configs export `tolerations` + `tolerations_expr`.
- [x] T005 [US5][US6] Add `internal/applyeval` tests: deferred worker tolerations resolve from the injected upstream value, an illegal resolved token is rejected at Apply, and `EvalMergeBase`/`EvalReadyMerge` produce `MaterializedMerge.Tolerations` for static and dynamic merge tolerations.
- [x] T006 [US7] Add `internal/diverge` tests: static-worker export preserves `tolerations`, dynamic shards render them (and omit them when undeclared), `self.tolerations` is available for worker overrides and the `merge` `self` snapshot, and `tolerations = concat(self.tolerations, ["extra"])` works in merge-mode overrides.
- [x] T007 Run `go test ./internal/spec/... ./internal/worker/spec/... ./internal/merge/spec/... ./internal/planner/... ./internal/applyeval/... ./internal/diverge/... -count=1` and confirm the Red-phase failures for the expected reasons.

## Phase 2: Implementation (Green Phase)

- [x] T008 [US1][US2][US5] Create `internal/spec/taints.go` with `MaxTaintsPerEntity`, `TaintTokenPattern`, `ValidateTaintToken`, `NormalizeTaintSet`, `ToleratesAll`, and the order-sensitive `EvalTolerationsValue`.
- [x] T009 [US3][US5] Wire `internal/worker/spec`: add `"tolerations"` to `workerAttributes`, add `Config.Tolerations` + `Clone`, decode in `decodeCore` and set `*deferred = true` when unknown; keep `dynamicWorkerAttributes` / `serializedWorkerAttributes` untouched and accept `tolerations` in `DecodeWorkerObjectWithOptions` elements.
- [x] T010 [US6] Wire `internal/merge/spec`: add `"tolerations"` to `mergeAttributes`, add `Config.Tolerations` / `TolerationsVal` / `TolerationsExpr` + `Clone`, decode with `EvalTolerationsValue(..., allowUnknown=true)` and capture `attr.ExprString()`.
- [x] T011 [US6] Project the new fields in `internal/planner/export.go` (`encodeWorkerConfig`, `encodeMergeConfig`).
- [x] T012 [US5][US6] Evaluate at Apply in `internal/applyeval/eval.go`: `MaterializedMerge.Tolerations`, strict worker decode in both plan and deferred paths, `NormalizeTaintSet` validation in `validateMaterializedWorker`, and `EvalMergeBase` evaluation of `TolerationsExpr`.
- [x] T013 [US7] Implement `internal/diverge` support: `selfAttributeNames`, `fillWorkerSelf`, `buildSelfValue` merge branch, `exportAttributeOrder`, and shard expression rendering.

## Phase 3: Refactor & Full Verification

- [x] T014 [All] Refactor for clarity while green: keep the doc comments minimal, reuse `stringListValue` / `stringListExpression` / `stringListVal` helpers, and confirm no package reaches upward.
- [x] T015 [All] Run `gofmt -s -w` on the touched packages, `go vet ./...`, the six-package targeted test run, `go test ./... -count=1`, and `go run ./scripts/check-go-quality.go`.
- [x] T016 [All] Write `/.sofa/artifacts/summary.md` with the change map, frozen contracts, and verification evidence.
