# Tasks — Slice 157: NodeActor arbitration decision and resume directive

**Blueprint**: `docs/stage10/157-node-actor-arbitration-decision-and-resume-directive.md`
**Spec**: `specs/157-node-actor-arbitration-decision-and-resume-directive/spec.md`
**Plan**: `specs/157-node-actor-arbitration-decision-and-resume-directive/plan.md`

Every story lists failing tests (Red) before implementation (Green), then shared verification.

## Phase 1 — US1: structured arbitration card

- [x] T001 [P] Red: `internal/actor/node/arbitration_decision_test.go` — `TestNodeActor_ReportNodeOutcomeBuildsArbitrationCard`
- [x] T002 Green: `internal/actor/node/types.go` — `DecisionKindArbitration`, `ArbitrationDecisionContext`, `DecisionCard.Arbitration`
- [x] T003 Green: `internal/actor/node/actor.go` — `buildDecisionCard` arbitration case with fixed options, `release-gate` category, `qc`/`duo-review` tags and payload mirroring
- [x] T004 Green: `internal/actor/node/actor.go` — `persistedNodeState.pendingArbitrationDirective` / `arbitrationCompleted` persistence and deep clone

## Phase 2 — US2: option validation returns HTTP 400

- [x] T005 [P] Red: `internal/actor/node/arbitration_decision_test.go` — `TestNodeActor_SubmitDecisionArbitrationRejectsInvalidOptions`
- [x] T006 [P] Red: `internal/actor/node/arbitration_decision_test.go` — `TestNodeActor_SubmitDecisionArbitrationClarifyRequiresAnswerText`
- [x] T007 Green: `internal/actor/node/actor.go` — `SubmitDecision` `case DecisionKindArbitration` with dual-sentinel errors

## Phase 3 — US3: durable directive and dispatch forwarding

- [x] T008 [P] Red: `internal/actor/node/arbitration_decision_test.go` — `TestNodeActor_SubmitDecisionArbitrationAdoptExpertPersistsDirective`
- [x] T009 [P] Red: `internal/actor/node/arbitration_decision_test.go` — `TestNodeActor_SubmitDecisionArbitrationApproveE2PersistsResultJSON`
- [x] T010 [P] Red: `internal/actor/node/arbitration_decision_test.go` — `TestNodeActor_ArbitrationDirectiveClearsOnNewPauseKeepsCompleted`, `TestNodeActor_TerminalStatusClearsDirectiveKeepsCompleted`, `TestNodeActor_ResetForRerunClearsArbitrationState`, `TestNodeActor_AdvanceForReworkClearsArbitrationState`
- [x] T011 [P] Red: `internal/actor/node/arbitration_decision_test.go` — `TestNodeActor_ArbitrationDirectiveSurvivesWorkerCrashRetry` (dispatch forwarding) and `TestNodeActor_ArbitrationCardWinsOverDecisionRequest` (precedence)
- [x] T012 Green: `internal/worker/runner/types.go` — `ArbitrationDirectiveAction`, `ArbitrationResumeDirective`, `NodeExecutionRequest` fields
- [x] T013 Green: `internal/worker/daemon/daemon.go` — `StartNodeRequest` fields and `NodeExecutionRequest` passthrough
- [x] T014 Green: `internal/actor/node/actor.go` — directive construction, cleanup in `ReportNodeOutcome` / `ResetForRerun` / `AdvanceForRework`, `buildDaemonStartNodeRequest` forwarding

## Phase 4 — US4: board chat cannot bypass the gate

- [x] T015 [P] Red: `internal/actor/node/arbitration_decision_test.go` — `TestNodeActor_ArbitrationPendingBlocksBoardChat`
- [x] T016 Green: `internal/actor/node/actor.go` — `isSubmitDecisionOnlyKind` + `pendingSubmitDecisionOnlyCardLocked` gates in `EnqueueInterjection` / `PostBoardMessage`, arbitration skip in `answerPendingCardsWithMessageLocked`

## Phase 5 — Verification and artifacts

- [x] T017 `gofmt -l internal/actor/node internal/worker/runner internal/worker/daemon` clean
- [x] T018 `go vet ./...` clean
- [x] T019 `go test ./internal/actor/node/... ./internal/worker/daemon/... ./internal/server/... -count=1` green
- [x] T020 `go test ./... -count=1` green
- [x] T021 `go run ./scripts/check-go-quality.go` exits `0`
- [x] T022 No `web/` changes, therefore no `npm run typecheck` / `npx vitest run` / `npm run build` required
- [x] T023 Write the change summary artifact (`/.sofa/artifacts/summary.md`)
