# Tasks — Slice 158: WorkerRunner arbitration resume and fast publish

**Blueprint**: `docs/stage10/158-worker-runner-arbitration-resume-and-fast-publish.md`
**Spec**: `specs/158-worker-runner-arbitration-resume-and-fast-publish/spec.md`
**Plan**: `specs/158-worker-runner-arbitration-resume-and-fast-publish/plan.md`

Every story lists failing tests (Red) before implementation (Green), then shared verification.

## Phase 1 — US1: `approve_e2` lightweight fast publish

- [x] T001 [P] Red: `internal/worker/runner/arbitration_resume_test.go` — `TestWorkerRunnerApproveE2PublishesRestoredE2WithoutAnySession`
- [x] T002 [P] Red: `internal/worker/runner/arbitration_resume_test.go` — `TestWorkerRunnerApproveE2StartsNoNodeContainer`
- [x] T003 Green: `internal/worker/runner/worker_runner.go` — hoist `artifactDecls := sortedArtifactDecls(req.Worker.Artifacts)` above the container phase
- [x] T004 Green: `internal/worker/runner/worker_runner.go` — `approve_e2` Step 3 short-circuit before `newNestingWorkspace` / `artSvc.StageImports` / `startNodeContainerForEpoch`, restoring `directive.ResultJSON`
- [x] T005 Green: `internal/worker/runner/arbitration.go` — `(*WorkerRunner).publishApprovedE2` (scrubbed terminal diary, checkpoint advance guard, sorted artifact validation + publication, `publishWorkBranch`)

## Phase 2 — US2: `approve_e2` fails hard without a restorable e2 checkpoint

- [x] T006 [P] Red: `internal/worker/runner/arbitration_resume_test.go` — `TestWorkerRunnerApproveE2WithoutAlignedCheckpointFails`
- [x] T007 Green: `internal/worker/runner/worker_runner.go` — `recErr != nil || recRes.Record.Seq == 0` returns `StatusFailed` before the baseSHA fallback switch

## Phase 3 — US3: `adopt_expert1` / `adopt_expert2` resume into e3

- [x] T008 [P] Red: `internal/worker/runner/arbitration_resume_test.go` — `TestWorkerRunnerAdoptExpert1ResumesE3WithoutRepairHints`
- [x] T009 [P] Red: `internal/worker/runner/arbitration_resume_test.go` — `TestWorkerRunnerArbitrationResumeReworkDoesNotRerunExperts`
- [x] T010 Green: `internal/worker/runner/worker_runner.go` — resume setup (`arbitrationExecuted`, `resumeRound`, `forceFreshNextQC`, `MarkArbitrationExecuted` + persist) after the QC ledger restore
- [x] T011 Green: `internal/worker/runner/worker_runner.go` — `qcRound = resumeRound` seeding and the resume branch of the first Work turn prompt (timeline only, no `recoveredQCPrompt`)
- [x] T012 Green: `internal/worker/runner/arbitration.go` — `arbitrationResumePlan` / `arbitrationResumeDecision` / `arbitrationSelectedRole` / `arbitrationFreshQCHumanNotice` / `formatArbitrationResumeWorkPrompt`

## Phase 4 — US4: `clarify_and_rework` and the stateless fresh QC notice

- [x] T013 [P] Red: `internal/worker/runner/arbitration_resume_test.go` — `TestWorkerRunnerClarifyAndReworkInjectsHumanFeedback`
- [x] T014 Green: `internal/worker/runner/arbitration.go` — `HumanFeedback` mapping to the rework `HumanClarification` and the fresh-QC `HumanPlan`
- [x] T015 Green: `internal/worker/runner/worker_runner.go` — pass `freshQCHumanDecision` / `freshQCHumanPlan` into `session.FormatFreshQCArbitrationNotice`

## Phase 5 — Verification and artifacts

- [x] T016 `gofmt -l internal/worker/runner` clean
- [x] T017 `go vet ./...` clean
- [x] T018 `go test ./internal/worker/runner/... -count=1` green
- [x] T019 `go test ./... -count=1` green
- [x] T020 `go run ./scripts/check-go-quality.go` exits `0`
- [x] T021 Mutation check: disabling the `approve_e2` gate or the resume prompt branch makes the new tests fail
- [x] T022 No `web/` changes, therefore no `npm run typecheck` / `npx vitest run` / `npm run build` required
- [x] T023 Write the change summary artifact (`/.sofa/artifacts/summary.md`)
