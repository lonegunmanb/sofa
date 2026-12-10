# Tasks: Issue #49 — TLA+ state space, liveness and TLC runner

**Feature Directory**: `specs/fix-issue49-tla-state-space-and-tlc/`
**Spec**: `spec.md` · **Plan**: `plan.md`

All tasks are complete (`[x]`). Test tasks precede their implementation task in each phase.

## Phase 1 — TLC runner parallelism, heap bound and deferred liveness (FR-1)

- [x] T001 Update `internal/tlcrunner/smart_test.go`'s expected container arguments to require
      `java -Xmx<heap>`, `-workers <n>`, `-lncheck final` before `-deadlock`, and confirm the test
      fails (`TestRunnerVerifyBuildsDeterministicContainerCommand`).
- [x] T002 Add `DefaultMaxHeap = "4g"` and `DefaultWorkers = "auto"` plus the `Runner.MaxHeap` /
      `Runner.Workers` overrides in `internal/tlcrunner/runner.go`.
- [x] T003 Emit `-Xmx<heap>`, `-workers <n>` and `-lncheck final` in `Runner.Verify`, keeping every
      new flag ahead of `-deadlock`; T001 now passes.

## Phase 2 — TLA backend: idle argument reset, `MaxOutbox` override, scoped fairness (FR-2–FR-4)

- [x] T004 Add `internal/specgen/issue49_regression_test.go` with
      `TestGenTLA_IdleStageZeroTransitionResetsStageZeroArgs`,
      `TestGenTLA_MaxOutboxDefaultsAndHonoursBound`,
      `TestGenTLA_FairnessStaysOffExternalRPCs` and
      `TestGenerateCompose_DeclaresVariablesBeforeOperators`; confirm each fails for the expected
      reason against the pre-fix generator.
- [x] T005 In `internal/specgen/gen_tla.go` `renderPath`, emit `<sfarg>' = "none"` instead of
      `UNCHANGED <sfarg>` when `tr.pcNext == "IDLE"`.
- [x] T006 In `internal/specgen/gen_tla.go` `renderModule`, let `//tla:bound MaxOutbox = N` override
      the depth, keep the default at `3`, and skip `MaxOutbox` in the generic bounds loop so the
      operator is emitted exactly once.
- [x] T007 In `internal/specgen/gen_tla.go` `renderSpec`, attach `WF_vars` only to the `SingleFlight`
      Stage0/Resume pairs and to actions with a non-empty `Reminder`.
- [x] T008 In `internal/specgen/gen_compose_template.go`, move `VARIABLES` and `vars` ahead of
      `NONE == "none"` so no helper operator forward-references a state variable; T004 now passes.

## Phase 3 — Registry `SingleFlight` misuse and state corruption (FR-8–FR-11)

- [x] T009 Add `internal/actor/gen/registry/issue49_regression_test.go` with
      `TestClaimSlot_ConcurrentCallersEveryGetAVerdict` and
      `TestLivenessSweep_SkippedSweepKeepsTheDrainReservation`; confirm both fail against the pre-fix
      generated actor (concurrent claim coalesced to `(nil, nil)`; skipped sweep resets
      `DrainPhase`).
- [x] T010 Remove `s.SingleFlight()` and `actorspec.PinID(...)` from `OnClaimSlot` and
      `OnReportProbeResults` in `contracts/actors/registry_spec.go`.
- [x] T011 Guard every `SetPeek`-derived write with `SetLen(...) > 0`, require
      `0 < ctrl.WorkerMaxSlots[workerID]` before `ProbeHealed` returns a worker to `ReadyWorkers`, and
      distinguish an already-held lease from a first grant in `ClaimIdempotent`.
- [x] T012 Make `case ProbeStale:` and `case SweepSkipped:` no-ops.
- [x] T013 Bound the registry model to `1` for `MaxMaxConcurrency`, `MaxWorkerMaxSlots`,
      `MaxWorkerSlots`, `MaxProbeNonce`, `MaxEpoch` and `MaxDrainEpoch`.

## Phase 4 — Merge state explosion: bounds and ghost-effect guards (FR-6–FR-7)

- [x] T014 Bound the merge model with `//tla:bound MaxOutbox = 1`, `MaxEpoch = 1`,
      `MaxLatestEpoch = 1` and `MaxFaults = 1` in `contracts/actors/merge_spec.go`.
- [x] T015 Gate the `MergeLaunchNoDispatcher` effects in `OnLaunchClaimed` on
      `ctrl.InFlight == ticketID && ctrl.InFlightClaim == claimKey`.
- [x] T016 Gate the accepted path of `OnAdmitTicket` on `ctrl.InFlight != req.TicketID`.
- [x] T017 Restructure `MergeReportSettled` in `OnReportCandidateResult` so the queue removal, release
      reminder, `SweepReleases`/`TryDispatch` wakes and the `MERGE_TO_RUN` emission all sit inside
      the `ctrl.InFlight == req.TicketID` guard.
- [x] T018 Gate `MergeCancelQueued` on `SeqHas(ctrl.Queue, req.TicketID)` and `MergeCancelInFlight`
      on `ctrl.InFlight == req.TicketID`, and clear `TicketRuns` in both.
- [x] T019 Gate `MergeWorkerDeadRequeued` on `ctrl.InFlight == req.TicketID`.
- [x] T020 Re-wake `TryDispatch` from `OnTryDispatch`'s `MergeClaimSaturated` branch when
      `DispatchPhase == "IDLE"` and the queue is still non-empty.
- [x] T021 Confirm no gate uses `BranchRequire` (a stale Go domain verdict must not surface
      `actorrt.ErrGuardRejected`).

## Phase 5 — Regenerate committed artifacts and stamp the ledger (FR-13)

- [x] T022 Regenerate `internal/actor/gen/merge/{domain_iface,merge_actor}.gen.go` and
      `internal/actor/gen/registry/{domain_iface,process_registry_actor}.gen.go` from the fixed
      contracts.
- [x] T023 Regenerate `verification/tla/generated/{Merge,ProcessRegistry,MergeRegistryCluster}.{tla,cfg}`.
- [x] T024 Pin `tools/tla/tla2tools.jar` via `scripts/fetch-tla2tools.sh`
      (sha256 `d532ba31aafe17afba1130f92410d9257454ff7393d1eb2fe032f0c07f352da5`).
- [x] T025 Run `tlc2.TLC` on all three models with the runner's exact flags
      (`-workers auto -lncheck final -Xmx4g`); `Merge` = 86,952, `ProcessRegistry` = 85,140,
      `MergeRegistryCluster` = 546 distinct states, all exit 0.
- [x] T026 Stamp `verification/tla/generated/proofs.lock.json` through
      `tlcrunner.LoadLock`/`ComputeModelArtifactSHA256`/`SaveLock` with those counts; all three
      fingerprints equal the Issue #49 reference values.
- [x] T026b Confirm regeneration is idempotent: re-running the TLA and both Go `--go-out` generations
      leaves zero tracked-file changes, so the committed artifacts are exactly the generator output.

## Phase 6 — Ledger and formal test adaptations (FR-14)

- [x] T027 Replace both `assert.Zero(t, recorded.DistinctStates, …)` assertions in
      `cmd/sofa-spec-gen/main_test.go` with `assert.Positive` and refresh their doc comments.
- [x] T028 Switch `internal/actor/gen/merge/formal_tlc_test.go` from `tlcrunner.CheckDrift` to
      `tlcrunner.CheckModelDrift`, matching the registry test (the merge test builds 2 of 3 models).
- [x] T029 Verify `go test -tags formal ./internal/specgen/... ./internal/actor/gen/merge/...
      ./internal/actor/gen/registry/... -run TestFormal -count=1` passes, with the containerised runs
      skipping cleanly and the generation/ledger drift tests passing.

## Phase 7 — CI trigger restoration (FR-12)

- [x] T030 Remove the `workflow_dispatch`-only comment and restore the `push` (`main`) and
      `pull_request` path triggers in `.github/workflows/formal-actor-specs.yml`.

## Phase 8 — Gates (FR-15)

- [x] T031 `go run ./cmd/hookspurity ./internal/actor/...` passes.
- [x] T032 `go test ./internal/tlcrunner/... ./internal/specgen/... ./cmd/sofa-spec-gen/...
      ./internal/actor/gen/merge/... ./internal/actor/gen/registry/... -count=1` passes.
- [x] T033 `go test -race ./internal/tlcrunner/... ./internal/actor/gen/registry/... -count=1`
      passes.
- [x] T034 Record that `TestGeneratedMergeActor_SerialDispatchAndDeduplication` is flaky under
      `-race` in the full `gen/merge` package **at baseline `5ff3154` too**, so it is pre-existing and
      out of scope; it passes 6/6 in isolation under `-race`.
- [x] T035 `go run ./scripts/check-go-quality.go` passes.
- [x] T036 Write `/.sofa/artifacts/summary.md` with the per-file changes, the TLC evidence table, the
      three fingerprints and the no-container-runtime note.
