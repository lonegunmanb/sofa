# Tasks — Issue #61 Slice 3

## Phase 1 — Spec-First

- [x] T001 Author `spec.md` with functional requirements, non-goals, and scenarios A/B/C.
- [x] T002 Author `plan.md` with the production adapter, RunActor gate, Merge SHA verification, and test strategy.
- [x] T003 Author this TDD task list.

## Phase 2 — Red

- [x] T004 **(RED)** Add controllable Git fault tests for stale epoch-1 publication and restart/ack-loss resume.
- [x] T005 **(RED)** Add a Merge candidate-version mismatch test expecting `expected` vs `actual` in the error.
- [x] T006 **(RED)** Add a real temporary bare-repository E2E asserting the work-branch tip and merged commit are `v2`.

## Phase 3 — Green: Publication adapter

- [x] T007 Add `publication.Controller` with a scoped state manager, modeled-version/SHA persistence, and an idempotent `Ensure`.
- [x] T008 Implement the Git effect as verify-or-push only, mapping Git results to generated push outcomes.
- [x] T009 Route admission, authorization, issue, remote update, acknowledgement, reconciliation, and both releases through `PublicationActor`.

## Phase 4 — Green: RunActor wiring

- [x] T010 Add `RunOptions.PublicationFactory` and durable pending-publication fields.
- [x] T011 Create pending publications from successful worker-like node events and retry them from `Reconcile`.
- [x] T012 Gate Merge candidate collection, downstream dependency satisfaction, module children, and run success on confirmed release.
- [x] T013 Add idempotent `OnPublicationConfirmed` / `OnPublicationReleased` entrypoints.
- [x] T014 Thread the confirmed SHA into Merge enqueue as `CandidateCommitSHA`.

## Phase 5 — Green: Merge verification

- [x] T015 Add `CandidateCommitSHA` to Merge request/ticket/dispatch DTOs.
- [x] T016 Add `CLIAdapter.IntegrateCandidateAt` and verify the fetched candidate SHA before integration.
- [x] T017 Make `ExecuteMergeCandidate` use the expected-version integrator and return a clear mismatch error.

## Phase 6 — Wiring & Verification

- [x] T018 Inject the production publication factory from `server_cmd.go`.
- [x] T019 Run the targeted publication, RunActor, Merge, and bare-repo tests.
- [x] T020 Run `go run ./cmd/hookspurity ./internal/actor/...`.
- [x] T021 Run the required `sofa-spec-gen --check` invocation.
- [x] T022 Run `go run ./scripts/check-go-quality.go`.
- [x] T023 Write `/.sofa/artifacts/summary.md`.
