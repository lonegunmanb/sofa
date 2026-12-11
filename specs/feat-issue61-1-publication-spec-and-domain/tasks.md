# Tasks — Issue #61 Slice 1: Publication Spec & Pure Domain

**Feature directory**: `specs/feat-issue61-1-publication-spec-and-domain/`

Dependency-ordered. Every RED task precedes the GREEN change that makes it pass
(Constitution Principle II). All tasks are complete.

## Phase 1 — Study and specification freeze

- [x] T001 Study `contracts/actors/merge_spec.go`,
      `internal/actor/gen/merge/{domain_iface.gen.go,types.go,logic.go,actor.go}`,
      `internal/actorspec/`, and `internal/specgen/` to reuse the exact
      `actorspec` + `sofa-spec-gen` patterns.
- [x] T002 Author `spec.md` with US-1..US-3, FR-001..FR-012, safety invariants
      Inv-1..Inv-7, liveness Live-1..Live-3, scale/fault/fairness assumptions,
      and non-goals.
- [x] T003 Author `plan.md` with the contract/domain/generated/protocol/test
      design and the verification evidence table.

## Phase 2 — Contract and pure domain (Red → Green)

- [x] T004 Author `contracts/actors/publication_spec.go`: finite bounds, control
      projection, all actions/effects/reminders, and the documented fault and
      fairness assumptions.
- [x] T005 **(RED)** Author `internal/actor/gen/publication/domain/logic_test.go`
      covering admission binding, authorization persistence, stale identity,
      ABA version reuse, landed/absent reconciliation, and release gates.
      First run was RED: the test reused one `outcome` variable across different
      outcome types (`cannot use domain.RemoteUpdateOutcome as
      domain.RepointOutcome`, etc.). Fixed the test to use distinct variables.
- [x] T006 **(GREEN)** Implement `domain/state.go` and `domain/logic.go` so the
      T005 suite passes.
- [x] T007 **(RED)** Add
      `TestState_ConfirmRestoresRemoteStability`: after an ABA period a fresh
      confirmation must restore `RemoteStable=true`. With the fix removed the
      domain test failed (`Should be true`) — captured RED evidence.
- [x] T008 **(GREEN)** Make `Confirm` set `next.RemoteStable = true`; the domain
      suite is green again.

## Phase 3 — Codegen, purity, and TLA+

- [x] T009 Add the liveness environment-break clauses to
      `Live_ReconcileProgress`, `Live_ConfirmAfterRemoteUpdate`, and
      `Live_ReleasesFollowConfirmation`, so unfair external re-points or
      unreadable remotes cannot refute progress claims.
- [x] T010 Generate
      `internal/actor/gen/publication/{domain_iface.gen.go,publication_actor.gen.go}`
      and `verification/tla/generated/Publication.{tla,cfg}` with
      `go run ./cmd/sofa-spec-gen --spec contracts/actors/publication_spec.go
      --go-out internal/actor/gen/publication --tla-out verification/tla/generated`
      (no `--verify`).
- [x] T011 Verify `go run ./cmd/hookspurity ./internal/actor/...` passes.
- [x] T012 Verify
      `go run ./cmd/sofa-spec-gen --spec contracts/actors/publication_spec.go --check`
      passes (12 actions, 25 control fields, 10 domain methods, 1 effects method).
- [x] T013 Implement the hand-written adapters `types.go`, `logic.go`, and
      `actor.go` (`Options`, `NewPublicationActor`, `SetStateManager`, inert
      effects).

## Phase 4 — Actor Tier 1 tests on `actorrt.MemHarness` (Red → Green)

- [x] T014 **(RED)** Author `publication_actor_test.go` with:
      fake Git effects that inspect the persisted envelope at call time, happy
      path confirm/release, timeout → reconcile → confirm, absent outcome →
      fresh CAS, ABA + late old-epoch pushes, restart during `ISSUED`, and
      release-before-confirm / duplicate-release checks.
- [x] T015 **(RED)** The duplicate-release assertion failed: the same outbox
      `MessageID` was delivered twice because `PUBLICATION_TO_MERGE` /
      `PUBLICATION_TO_DOWNSTREAM` had no rows in the shared outbox table, so
      `AckAccepted` never cleared the durable row.
- [x] T016 **(GREEN)** Add `BoundaryPublicationToMerge` /
      `BoundaryPublicationToDownstream` constants and their 24 settle/retry rows
      in `internal/protocol/{handoff.go,table.go}`; route the actor boundary
      through `protocol.BoundaryPublicationToMerge`.
- [x] T017 **(GREEN)** Confirm a real RED→GREEN cycle for stability: temporarily
      removing `next.RemoteStable = true` made
      `TestPublicationActor_ReconfirmAfterRepointRestoresStableProjection` fail
      (`Should be true`); restoring it made the publication suite green.
- [x] T018 Assert the durable operation record exists before the Git write by
      capturing `PublicationCtrl{OpID,TargetVersion,ExpectedOldVersion,
      ExpectedGeneration}` inside the fake effects callback.

## Phase 5 — Final gates and handoff

- [x] T019 Run `go run ./cmd/hookspurity ./internal/actor/...` — pass.
- [x] T020 Run `go run ./cmd/sofa-spec-gen --spec contracts/actors/publication_spec.go --check`
      — pass.
- [x] T021 Run `go test ./internal/actor/gen/publication/... -count=1` — pass
      (domain + actor packages).
- [x] T022 Run `go test ./internal/protocol/... -count=1` — pass.
- [x] T023 Run `go run ./scripts/check-go-quality.go` — pass (gofmt, `go vet
      ./...`, full `go test ./... -count=1`).
- [x] T024 Write the concise implementation and verification summary to
      `/.sofa/artifacts/summary.md`.

## Notes

- `verification/tla/generated/proofs.lock.json` is not refreshed here; the host
  runs the containerized TLC gate before final merge.
- No server/CLI/UI wiring, existing `MergeActor`/`NodeActor` change, or suspended
  Stage 7 Track A (`082`–`093`) dependency was introduced.
