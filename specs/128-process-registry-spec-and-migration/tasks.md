# Tasks — 128 `ProcessRegistry` spec-driven migration (M2a)

Strict Red → Green → Refactor. Tests are never optional: every story lists failing test tasks before
implementation tasks. All tasks below are complete.

## Phase 1 — Investigate the frozen pipeline (no code)

- [x] T001 Read `docs/stage9/README.md`, `model-driven-actor-codegen-design.md` and the slice-128 blueprint end to end, plus `internal/actorspec/markers.go`, `internal/actorrt/{envelope,runtime}.go`, `internal/actor/registry/{types,actor,scheduler}.go` and `internal/third_party/wontonsched`.
- [x] T002 Run `sofagen`/`sofa-spec-gen` over `internal/specgen/testdata/tlaactor` and record the exact generated shapes: `renderEmit` requires 4 args and hard-codes `MessageID: strconv.Itoa(len(nextOutbox))` with no `Payload`; `renderDomainMutation` binds the domain response as `_`.
- [x] T003 Record the zero-value asymmetry between `default<Ctrl>()` (Go `""`/`0`/`false`) and TLA+ `Init` (first declared literal) and derive the guard rule that all later tasks depend on (`research.md` §R2).
- [x] T004 Map the import graph of `internal/actor/registry` (merge, node, run, cli, server, mcpserver, worker/daemon, uidemo) and decide the migration ships as `internal/actor/process` so no call site changes (`research.md` §R1).

## Phase 2 — Red: the domain does not exist (US1–US4)

- [x] T005 Write `internal/actor/process/domain/state_test.go` first: `TestDeadProcessCannotReRegister`, `TestHeartbeatRotatesProbeFence`, `TestWorkerMaxSlotsIsDynamic`, `TestWorkerMaxSlotsGrowsOnRefresh`, `TestClaimIsIdempotentPerOwner`, `TestProbeFailureClearsLoadAndPublishesDeadNotice`, `TestDrainReservationBlocksClaimsUntilReleased`, `TestSweepClosesOnlyTheRemindedGeneration`, `TestPlaceUsesWontonschedBinPack`, `TestPlaceSkipsUnhealthyWorkers`, `TestListProcessesIsSortedAndReportsDrain`, `TestCloneIsDeep`.
- [x] T006 Capture the Red: `go test ./internal/actor/process/domain/` → `no non-test Go files in …`.

## Phase 3 — Green: pure domain (US1–US4)

- [x] T007 Implement `state.go`: `Status`, `Resources` (`Tuple`/`Add`), `ProcessRecord.Clone`, `SlotLease`, `PendingClaim`, `DrainReservation`, `DeadNotice`, `DeadNoticeID`, `State`, `NewState`, `Clone`, `ProcessIDs`, `LeasesOf`, `Used`, `SlotCount`, `nextLeaseID`, `dropLeases`.
- [x] T008 Implement `scheduler.go` transitions with value receivers: `Register`, `Heartbeat`, `Suspect`, `Claim`, `Release`, `ReserveDrain`, `Probe`, `SweepDrain`, `AckNotice`.
- [x] T009 Implement the reads and the frozen-scheduler bridge: `PendingNotices`, `ListProcesses`, `SortedLeaseIDs`, and `Place` delegating to `wontonsched.SelectCandidate(..., ScoringBinPack)` without mutating `internal/third_party/wontonsched`.
- [x] T010 Run `go test ./internal/actor/process/domain -count=1` and confirm all 12 tests pass.
- [x] T011 Run `go run ./cmd/hookspurity ./internal/actor/process/domain` and confirm zero findings (value receivers only, no `time.Now`, no `context`).

## Phase 4 — Author the spec and generate both backends (US1–US5)

- [x] T012 Write `contracts/actors/registry_spec.go`: directive, model sets, bounds, the 22 DTOs, the 9 verdict enums, the 11-field zero-safe `RegistryCtrl`, the `RegistryDomain` interface, 9 `On*` actions, 2 `Query_*` actions, 3 invariants and `Live_DrainEventuallyClears`.
- [x] T013 Prove the spec is legal: `go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --check` → `[SPEC001]`–`[SPEC007]` clean, every `Eval` switch exhaustive, bounded `range`, one `MapSet` target per range.
- [x] T014 Fix the map-range violation the validator reported (`OnReportProbeResults` wrote `ClaimWorker` while ranging it) by ranging `ClaimHeld` and writing only `ClaimHeld`.
- [x] T015 Generate `internal/actor/process/{domain_iface.gen.go,process_registry_actor.gen.go}` and `verification/tla/generated/ProcessRegistry.{tla,cfg}`.
- [x] T016 Name the TLA+ module `ProcessRegistry` via `//sofa:actor name=…` while keeping the Go type `ProcessRegistryActor`, so both artefact names match the blueprint.

## Phase 5 — Red: the generated actor's guards are wrong (US1–US3)

- [x] T017 Write `internal/actor/process/{domain.go,types.go,logic.go,notices.go}` and `actor_test.go` with `TestActorGrantsUpToDynamicCapacity`, `TestActorNeverReRegistersDeadWorker`, `TestActorDrainFenceBlocksClaimsAndSweepsByEpoch`, `TestActorReleaseClosesReservation`, `TestActorQueriesProjectRegistry`, plus the `assertLockstep` helper.
- [x] T018 Capture the Red: `actorrt: domain outcome violated BranchRequire contract` on `Claim`/`Drain`/`Release`, and `PlacePlacement = no_capacity` because `RegisterProcessRequest` carried no resource vector.

## Phase 6 — Green: zero-value-safe guards and a resource-carrying register (US1–US3)

- [x] T019 Replace every `== "none"` / `!= "none"` / `== "NONE"` guard with the zero-safe twins `ClaimHeld map[string]bool` and `DrainActive bool`, and state `Inv_ConsistentDrainState` as `(DrainPhase == "RESERVED") == DrainActive`.
- [x] T020 Rewrite `HeartbeatUnknown`'s "status is unset" guard as a triple `!=` disjunction so it is true for Go's `""` and TLA+'s `"NONE"`.
- [x] T021 Add `MilliCPU/MemoryBytes/GPUCount` to `RegisterProcessRequest` with `//tla:bound`s, seed `ProbeNonce` to `0` on the accepted branch, and thread the resource vector through `domain.Register`, `logic.ClassifyRegister` and `types.go`.
- [x] T022 Teach `internal/specgen/gen_tla.go` the boolean map domain: `case val == "bool": c.ValSet = "BOOLEAN"` in `resolveCtrl` and `BOOLEAN → FALSE` in `zeroValue` (additive; no existing type changes).
- [x] T023 Regenerate and confirm `go test ./internal/actor/process/... -count=1` is green with `assertLockstep` holding on every path.

## Phase 7 — Red: the model refutes its own liveness claim (US3, US5)

- [x] T024 Run the pinned `tlc2.TLC` over the generated model: `Temporal properties were violated` (exit `13`) for `Live_DrainEventuallyClears`, because `Spec` has no fairness and a run may take `OnHeartbeat` forever.
- [x] T025 Add the `Always`/`Eventually`/`LeadsTo` predicate constructors to `internal/actorspec/markers.go` and temporal translation (`[]`, `<>`, `~>`) plus `Live_*` rendering in `PROPERTIES` and scalar map-range value binding in `internal/specgen/gen_tla.go`.

## Phase 8 — Green: the proof holds (US5)

- [x] T026 Emit per-action `WF_vars(<action>)` when — and only when — a spec declares a liveness predicate, keeping every slice-125/126 fixture byte-identical.
- [x] T027 Re-run TLC: `Model checking completed. No error has been found.` with 107,364 distinct states at depth 21, exit `0`.
- [x] T028 Stamp `verification/tla/generated/proofs.lock.json` with the measured `distinct_states` and the pinned `tla2tools_sha256`, and validate it with `tlcrunner.CheckDrift`.
- [x] T029 Confirm the anti-forgery gate agrees: `bash scripts/verify-tla.sh` → `check-lock: 1 model(s) match verification/tla/generated/proofs.lock.json`, `ProcessRegistry: SKIP (proofs.lock.json fingerprint matched)`.

## Phase 9 — Formal-tagged tests (US5)

- [x] T030 Write `internal/actor/process/formal_tlc_test.go` behind `//go:build formal`: `TestFormal_ProcessRegistryModelIsGeneratedFromSpec`, `TestFormal_ProcessRegistryPassesSafetyAndDrainLiveness`, `TestFormal_ProcessRegistryLedgerMatchesCommittedArtifacts`.
- [x] T031 Confirm `go test ./... -count=1` never touches a container while `go test -tags formal ./internal/actor/process -run TestFormal` skips the container replay only when the jar or runtime is missing.

## Phase 10 — Documentation and gates

- [x] T032 Author `specs/128-process-registry-spec-and-migration/{spec.md,plan.md,research.md,data-model.md,quickstart.md,tasks.md}` and `contracts/{registry-spec.md,domain-scheduler.md,generated-actor.md,formal-model.md}`.
- [x] T033 Run `gofmt -l internal cmd`, `go vet ./...`, `go test ./... -count=1` and `go run ./scripts/check-go-quality.go` (exit `0`, `internal/specgen` 32 s, `hookspurity` linter suite green).
- [x] T034 Run `go run ./cmd/hookspurity ./internal/actor/process/domain` (zero findings) and verify `internal/third_party/wontonsched` and `internal/actor/registry` are untouched.
- [x] T035 Write `/.sofa/artifacts/summary.md` with the modified files, deviations from the blueprint and the verification evidence.

## Phase 11 — QC repair round 1 (QC-001 / QC-002)

- [x] T036 Verify QC-001 against the frozen blueprint before editing: `docs/stage9/128-process-registry-spec-and-migration.md` line 56 states `RegisterProcess` writes the real `req.MaxConcurrency` into `ctrl.WorkerMaxSlots[w]`, and §3.3 item 2 defines `OnHeartbeat` `HeartbeatAccepted` as status + `ProbeNonce` only. Capacity is registration-driven by design; the legacy `registry.HeartbeatReq` likewise carries no capacity.
- [x] T037 Correct the contradictory US1 wording in `spec.md` (and the summary table) so the active contract matches the blueprint: a later `RegisterProcess` re-advertises capacity (grow admits previously refused claims, shrink refuses new claims without evicting live leases); a heartbeat is liveness-only. This is the QC hint's explicitly authorised branch ("revise the active contract only if the blueprint explicitly authorizes registration-only capacity updates") — no new `HeartbeatRequest` field is added, because that would contradict the frozen action decomposition.
- [x] T038 Close the genuine coverage gap QC-002 identified: extend `TestWorkerMaxSlotsIsDynamic` to assert the three surviving leases after a `3 → 1` shrink and that they stay releasable, add `TestWorkerMaxSlotsGrowsOnRefresh` (a `1 → 4` refresh admits the previously rejected `c2` plus `c3`/`c4`, then refuses `c5`), and add actor-level `TestActorGrowsCapacityOnRegisterRefresh` (projection `WorkerMaxSlots` reaches `3`, the previously refused `c2` is granted, with `assertLockstep` after each step).
- [x] T039 Red-proof the new tests: deleting `record.MaxConcurrency = req.MaxConcurrency` from the refresh branch makes `TestWorkerMaxSlotsIsDynamic` and `TestWorkerMaxSlotsGrowsOnRefresh` fail; restoring it returns both to green.
