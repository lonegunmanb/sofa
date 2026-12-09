# Tasks — Slice 156: WorkerRunner duo-review execution and fresh QC

**Blueprint**: `docs/stage10/156-worker-runner-duo-review-execution-and-fresh-qc.md`
**Spec**: `specs/156-worker-runner-duo-review-execution-and-fresh-qc/spec.md`
**Plan**: `specs/156-worker-runner-duo-review-execution-and-fresh-qc/plan.md`

Every story lists failing tests (Red) before implementation (Green), then shared verification.

## Phase 1 — US1: isolated concurrent experts

- [x] T001 [P] Red: `internal/worker/runner/arbitration_test.go` — `TestWorkerRunnerDuoReviewGatekeeperVetoSkipsExperts` (failed e2 Gatekeeper never launches experts)
- [x] T002 [P] Red: `internal/worker/runner/arbitration_test.go` — `TestWorkerRunnerDuoReviewHostTamperFails` (barrier-proven concurrency + host expert write fails)
- [x] T003 [P] Red: `internal/worker/runner/arbitration_internal_test.go` — `TestHostQCWorkspaceDirNameRoleScoped` + `TestContainerQCWorkspaceVerifyStrictRejectsWorkspaceWrites`
- [x] T004 Green: `internal/worker/runner/types.go` — `ArbitrationDecisionPayload` and `NodeOutcome.ArbitrationDecision`
- [x] T005 Green: `internal/worker/runner/host_qc.go` — role-parameterized host QC clone, `hostQCWorkspaceDirName`, `StrictWorkspace`, `captureStrictWorkspace`, `verifyStrict`
- [x] T006 Green: `internal/worker/runner/arbitration.go` — `expertRolePathsFor`, expert resolution, errgroup launch, guard/reap/verify outside `Wait`, role prompt and Gatekeeper summary
- [x] T007 Green: `internal/worker/runner/worker_runner.go` — expert directories, `0711` tool-IPC dirs, expert harness/role mounts on the node container

## Phase 2 — US2: once-only arbitration and no negotiation

- [x] T008 [P] Red: `internal/worker/runner/arbitration_test.go` — `TestWorkerRunnerDuoReviewDisablesNegotiation` (no extra Work/QC negotiation sessions)
- [x] T009 [P] Red: `internal/worker/runner/arbitration_test.go` — `TestWorkerRunnerDuoReviewArbitratesOnlyOnce` (`max_qc_rounds = 4`, `trigger_after_round = 2`)
- [x] T010 Green: `internal/worker/runner/worker_runner.go` — ledger-restored `arbitrationExecuted` / `forceFreshNextQC`, negotiation bypass when `duo != nil`, trigger guard
- [x] T011 Green: `internal/worker/runner/worker_runner.go` — capture only fully passing `GatekeeperRunResult` batches and feed them to arbitration/fresh QC

## Phase 3 — US3: scene routing and durable pause payload

- [x] T012 [P] Red: `internal/worker/runner/arbitration_test.go` — `TestWorkerRunnerDuoReviewPassOverridePublishes`
- [x] T013 [P] Red: `internal/worker/runner/arbitration_test.go` — `TestWorkerRunnerDuoReviewOverrideRequiresHumanPauses`
- [x] T014 [P] Red: `internal/worker/runner/arbitration_test.go` — `TestWorkerRunnerDuoReviewSplitPauses` (both split reasons)
- [x] T015 Green: `internal/worker/runner/worker_runner.go` — scene switch, ledger persistence, `break workQCLoop` for pass override, pause checkpoint and `StatusWaitingHuman` payload
- [x] T016 Green: `internal/worker/runner/arbitration.go` — build the payload from both opinions, union failed criteria, retain `ResultJSON`

## Phase 4 — US4: proceed-e3 and stateless fresh QC

- [x] T017 [P] Red: `internal/worker/runner/arbitration_test.go` — `TestWorkerRunnerDuoReviewProceedE3AndFreshQC` (RepairHint stripped, both plans present, empty session, arbitration notice, pass converges)
- [x] T018 [P] Red: `internal/worker/runner/arbitration_internal_test.go` — `TestRunWorkspaceGitDiffTruncatesAtCap` + `TestUnionFailedCriteriaStableAndDeduplicated`
- [x] T019 Green: `internal/worker/runner/arbitration.go` — `FormatArbitrationReworkPrompt` input, 64 KiB `runWorkspaceGitDiff` / `captureWorkspaceDiff`
- [x] T020 Green: `internal/worker/runner/worker_runner.go` — `qcRoundParams.PromptOverride`, `SupersedeAllOpenIssues` + persist before fresh QC, `FormatFreshQCArbitrationNotice`

## Phase 5 — Verification and artifacts

- [x] T021 `gofmt -l internal/worker/runner` clean
- [x] T022 `go vet ./internal/worker/runner/` clean
- [x] T023 `go test ./internal/worker/runner/ -run DuoReview -count=1 -race` green
- [x] T024 `go test ./internal/worker/runner/ -count=1` green
- [x] T025 `go test ./... -count=1` green
- [x] T026 `go run ./scripts/check-go-quality.go` exits `0`
- [x] T027 No `web/` changes, therefore no `npm run typecheck` / `npx vitest run` / `npm run build` required
- [x] T028 Write the change summary artifact (`/.sofa/artifacts/summary.md`)
