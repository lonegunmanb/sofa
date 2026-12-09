# Tasks — Slice 154: Expert opinion protocol tool, deterministic router and arbitration prompts

**Blueprint**: `docs/stage10/154-arbitration-protocol-tool-and-routing-engine.md`
**Spec**: `specs/154-arbitration-protocol-tool-and-routing-engine/spec.md`
**Plan**: `specs/154-arbitration-protocol-tool-and-routing-engine/plan.md`

Every story lists its failing tests (Red) before the implementation tasks (Green), followed by
the shared refactor/verification gates.

## Phase 1 — US1/US2: opinion validation and deterministic routing

- [x] T001 [P] Red: `internal/session/arbitration_test.go` — `TestValidateArbitratorOpinion` table (verdict, summary, overrule failed_criteria/evidence, uphold unknown criterion/remediation plan, dedupe+sort normalization)
- [x] T002 [P] Red: `TestEvaluateDuoReviewRoutes` (Gatekeeper veto error + all six routing rows incl. `criteria_mismatch` / `verdict_conflict`)
- [x] T003 Green: `internal/session/arbitration.go` — value types, constants, `ValidateArbitratorOpinion`, normalization helpers, `EvaluateDuoReview`

## Phase 2 — US3: deterministic prompt builders

- [x] T004 [P] Red: `TestFormatArbitratorExpertPrompt` (Spec + criteria + Gatekeeper summary + QC ledger + submit-opinion instruction, no sibling expert)
- [x] T005 [P] Red: `TestFormatArbitrationReworkPromptStripsRepairHint` (`DO_NOT_LEAK_OLD_QC_HINT_XYZ` sentinel, kept fields, injected plans/clarification)
- [x] T006 [P] Red: `TestFormatFreshQCArbitrationNotice` (truncated `BaseSHA..HEAD` diff + human final-decision declaration for `adopt_expert1`/`adopt_expert2`/`clarify_and_rework`)
- [x] T007 Green: `internal/session/arbitration_prompts.go` — the three pure formatters

## Phase 3 — US4: ledger supersede and cross-epoch flags

- [x] T008 [P] Red: `TestQCLedgerSupersedeAllOpenIssues` (pass deadlock release, evidence, `PendingFreshQC` clearing, snapshot/restore flags)
- [x] T009 Green: `internal/session/qc_ledger.go` — `SupersedeAllOpenIssues`, `ArbitrationExecuted` / `PendingFreshQC` persisted fields and accessors

## Phase 4 — US5: protocol tool and read-only arbitration phase

- [x] T010 [P] Red: `TestArbitratorProtocolTool` (role force-overwrite, accepted/rejected submissions, host tool registered)
- [x] T011 [P] Red: `TestRunArbitratorPhaseRetriesThenAccepts` + `TestRunArbitratorPhaseExhaustsProtocolAttempts`
- [x] T012 Green: `internal/session/protocol_tools.go` — `ArbitratorProtocolTools` + schema + handler
- [x] T013 Green: `internal/session/runner.go` — `ArbitratorSessionConfig`, `ArbitratorResult`, `RunArbitratorPhase`, protocol reminder

## Phase 5 — Verification and artifacts

- [x] T014 `gofmt -l internal cmd pkg` clean
- [x] T015 `go vet ./...` clean
- [x] T016 `go test ./internal/session/... -count=1` green
- [x] T017 `go test ./... -count=1` green
- [x] T018 `go run ./scripts/check-go-quality.go` exits `0`
- [x] T019 No `web/` changes, therefore no `npm run typecheck` / `npx vitest run` / `npm run build` required
- [x] T020 Write the change summary artifact (`.sofa/artifacts/summary.md`)
