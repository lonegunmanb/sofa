# Tasks — Slice 153: `qc.arbitrator` binding, validation, `applyeval` and `diverge` support

**Blueprint**: `docs/stage10/153-qc-arbitrator-binding-validation-and-diverge.md`
**Spec**: `specs/153-qc-arbitrator-binding-validation-and-diverge/spec.md`
**Plan**: `specs/153-qc-arbitrator-binding-validation-and-diverge/plan.md`

Every story lists its failing tests (Red) before the implementation tasks (Green), followed by
the shared refactor/verification gates.

## Phase 1 — US1/US2: `qc.arbitrator` decode and negotiation disabling

- [x] T001 [P] Red: `internal/worker/spec/qc_arbitrator_test.go` — `TestDecodeQCWithoutArbitratorKeepsNegotiationDefault` (omitted + `null` keep the `10` default and pass validation unchanged)
- [x] T002 [P] Red: `TestDecodeQCArbitratorOmittedNegotiationRoundsResolvesToZero` (snapshot inlined from the eval context, effective `0`)
- [x] T003 [P] Red: `TestDecodeQCArbitratorExplicitNegotiationRounds` (explicit `0` accepted, explicit `2` rejected with the frozen message)
- [x] T004 [P] Red: `TestDecodeQCArbitratorMustReferenceArbitratorBlock` (`arbitrator = harness.local` rejected)
- [x] T005 [P] Red: `internal/worker/spec/deferred_qc_test.go` — arbitration present/absent marker + explicit zero round-trip
- [x] T006 Green: add `arbitrator` to `qcAllowedAttrs`; extend `QCConfig` with `MaxQCNegotiationRoundsSet`, `Arbitrator`, `ArbitratorAddr`, `ArbitratorConfig`; deep-copy them in `Clone()`
- [x] T007 Green: track the `max_qc_negotiation_rounds` "was set" flag via `optionalWholeIntPtr` and resolve the arbitrator snapshot in `decodeQC`
- [x] T008 Green: `decodeQCArbitrator` + `ArbitratorReferenceAddress` (cty `kind`/`address` inspection, never AST roots)
- [x] T009 Green: `QCConfig` JSON codec round-trips the new fields; `writeDeferredQC` always emits `max_qc_negotiation_rounds_set` and never injects the default `10`

## Phase 2 — US3/US4: criteria, round budget and trio heterogeneity

- [x] T010 [P] Red: `TestValidateQCArbitratorRoundBudgetAndCriteria` (criteria guard + `max_qc_rounds >= trigger_after_round + 1`)
- [x] T011 [P] Red: `TestValidateQCArbitratorTrioHeterogeneity` (`qc` vs `expert1`, `qc` vs `expert2`, `expert1` vs `expert2`, distinct accepted)
- [x] T012 [P] Red: `TestEffectiveQCArbitratorHarnessModelInheritsWorker` (qc-level overrides win, otherwise inherit worker pair)
- [x] T013 Green: `ValidateQCArbitrator` implementing the frozen 6-step order and exact `%s: `-prefixed messages
- [x] T014 Green: `EffectiveQCArbitratorHarnessModel` + `ReferenceName` + `hasNonEmptyQCCriteria` helpers
- [x] T015 Green: `LookupArbitratorConfig` / `DecodeArbitratorConfigValue` / `DecodeExpertConfigValue` reject incomplete plan-time snapshots and resolve full ones
- [x] T016 Green: `ModuleRegistry.LookupArbitrator` + `validatePlannedQCArbitrator` wired into `WorkerBlock.ExecuteDuringPlan`, `dynamic_worker` and `serialized_worker` item loops

## Phase 3 — US5: plan export, skill normalization and apply-time enforcement

- [x] T017 [P] Red: `internal/planner/qc_arbitrator_test.go` — `TestPlanBindsQCArbitratorAndExportsSnapshot`, `TestPlanRejectsQCArbitratorViolations` (5 subtests), `TestPlanDynamicAndSerializedWorkerQCArbitrator`
- [x] T018 [P] Red: `internal/applyeval/qc_arbitrator_test.go` — `TestQCArbitratorDelayedDynamicApplyValidation` (legal binding, explicit rounds, empty criteria, expert/qc clash)
- [x] T019 Green: `planner.(*SofaConfig).LookupArbitrator` scanning `golden.Blocks[*arbitratorspec.ArbitratorBlock]`
- [x] T020 Green: `encodeWorkerConfig` exports `max_qc_negotiation_rounds_set`, `qc.arbitrator` (address ref) and `qc.arbitrator_config` (full snapshot)
- [x] T021 Green: `internal/plan/skills.go` normalizes both experts' `skill_directories` through the shared `normalizeExpertSkillDirs`
- [x] T022 Green: `applyeval` decodes the new plan fields, resolves a missing snapshot from the evaluation context and re-runs `ValidateWorkerQCArbitrator`

## Phase 4 — US6: zero-trust credentials and `diverge`

- [x] T023 [P] Red: `internal/actor/config/plan_refs_arbitrator_test.go` — both experts' `harness.env_refs` and `model_provider.api_key_ref` are collected for the worker and for the arbitrator node; unrelated keys stay hidden
- [x] T024 [P] Red: `internal/diverge/qc_arbitrator_test.go` — `TestDivergeDynamicExportRendersArbitratorReference` and `TestDivergeOverrideValidatesQCArbitrator`
- [x] T025 Green: `plan_refs.go` treats `arbitrator` as a three-segment root, collects worker/arbitrator/expert references, and handles the `arbitrator` node kind
- [x] T026 Green: `applyeval` eval context publishes the `arbitrator` variable tree (`buildArbitratorValue`)
- [x] T027 Green: `diverge` `AvailableSymbols.Arbitrators` + `SymbolsFromPlan` `case "arbitrator"`
- [x] T028 Green: `diverge` `self.qc.arbitrator` ref object and override-time `validateOverrideQCArbitrator`
- [x] T029 Green: `diverge` exports the `arbitrator = arbitrator.<type>.<name>` reference and omits the forced `max_qc_negotiation_rounds = 0`

## Phase 5 — Verification and artifacts

- [x] T030 `gofmt -l internal cmd pkg` clean
- [x] T031 `go vet ./...` clean
- [x] T032 `go test ./... -count=1` green
- [x] T033 `go run ./scripts/check-go-quality.go` exits `0`
- [x] T034 No `web/` changes, therefore no `npm run typecheck` / `npx vitest run` / `npm run build` required
- [x] T035 Write the change summary artifact (`.sofa/artifacts/summary.md`)
