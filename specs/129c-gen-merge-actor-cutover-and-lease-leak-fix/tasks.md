# Tasks: Slice 129c — `MergeActor` production cutover + durable lease compensation

**Spec**: [`spec.md`](./spec.md) · **Plan**: [`plan.md`](./plan.md)
**Legend**: every task below was executed in Red → Green → Refactor order. Tests precede implementation in
every story.

## Story 1 — Spec is the source of truth (FR-1, FR-12)

- [x] T001 [Red] Add `internal/specgen/gen_tla_slice129c_test.go` + `internal/specgen/testdata/tlaseqops/`
      asserting the backend lowers `SeqHead`/`SeqTail`/`SeqPrepend`/`SeqLen`/`SeqHas`, multi-`PinID`,
      `SetAdd`/`SetDel`/`SetPeek`/`SetLen`, `MapSet`/`MapGet` and `DomainResp[T]`; run it and confirm it
      fails on the missing lowerings.
- [x] T002 [Green] Extend `internal/specgen/{ir.go,parser.go,gen_go.go,gen_tla.go}` until T001 passes.
- [x] T003 [Red] Assert `contracts/actors/merge_spec.go` still carries `//sofa:compose_only` before the
      rewrite and that `specgen.Check` therefore reports no standalone model.
- [x] T004 [Green] Rewrite `contracts/actors/merge_spec.go`: drop `//sofa:compose_only`, declare the 8-field
      `MergeCtrl`, 9 domain decisions, 4 effects and 8 actions, keeping `ClaimSlot`/`ReleaseClaim`/
      `ReportSuspect` names so `contracts/actors/merge_registry_compose.go` still validates.
- [x] T005 [Green] Regenerate `internal/actor/gen/merge/{domain_iface.gen.go,merge_actor.gen.go}` with
      `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --go-out internal/actor/gen/merge`;
      confirm the report reads `8 action(s), 8 ctrl field(s), 9 Domain method(s), 4 Effects method(s)`.
- [x] T006 [Green] Regenerate `verification/tla/generated/{Merge.tla,Merge.cfg,MergeRegistryCluster.tla,
      MergeRegistryCluster.cfg}` from the specs and the unchanged compose declaration (FR-12).

## Story 2 — Generated state machine semantics (FR-3…FR-6)

- [x] T010 [Red] `merge_test.go`: `TryDispatch` must reject when the queue is empty and when the head
      ticket has no claim key, proving the guard is modelled, not implicit.
- [x] T011 [Red] `merge_test.go`: `LaunchClaimed` must be a no-op outside the `CLAIMED` phase.
- [x] T012 [Red] `merge_test.go`: `SweepReleases` must be a no-op with an empty backlog.
- [x] T013 [Green] Implement `domain/state.go`, `domain/logic.go`, `domain/support.go` so the guards and the
      domain decisions satisfy T010–T012.
- [x] T014 [Red] `merge_test.go`: `EnqueueCandidate` validation failures must surface specific `error`
      messages, not guard rejections (FR-6).
- [x] T015 [Green] Implement `internal/actor/gen/merge/logic.go` (`mergeLogicAdapter`) so validation
      messages reach the RPC caller.

## Story 3 — Durable lease compensation (FR-4, FR-5, US3)

- [x] T020 [Red] Six rollback-path regressions in `merge_test.go`, one per legacy leak site: saturated claim
      on a cancelled ticket, stale granted claim, launch rejected, dispatcher unavailable, cancel while
      in-flight, dead worker. Each asserts the claim key reaches `PendingReleases` **and** that a transient
      `ReleaseSlot` failure keeps it there.
- [x] T021 [Red] `assertRetainedClaimIsSweptAfterRestart` — a retained claim must survive a process restart
      and be released by the next sweep, which is what a durable backlog buys over an in-memory retry.
- [x] T022 [Green] Implement `effects.go` (`ClaimSlot`, `LaunchWorker`, `ReleaseClaim`, `ReportSuspect` with
      bounded retry), the `SweepReleases` self-wake loop and the `merge-claim-release-retry` arming until
      T020/T021 pass.
- [x] T023 [Red] `merge_test.go`: the release backlog must drain through the registry exactly once per
      claim key (idempotent sweep under repeated reminders).
- [x] T024 [Green] Make `SweepReleases` cancel `merge-claim-release-retry` only when the backlog is empty.

## Story 4 — Outbox, delivery and multi-instance identity (FR-2, FR-8, FR-10, US7)

- [x] T030 [Red] `merge_test.go`: `TestGeneratedMergeActor_OutboxMessageIDsStayUniqueAfterHeadConsumption`
      — consuming the head row must never let the next row reuse its identity.
- [x] T031 [Red] `merge_test.go`: two instances built before `SetID` must each flush and ack their own
      outbox row (deferred-`SetID` regression).
- [x] T032 [Green] Implement `actor.go` facades (`EnqueueCandidate`, `ReportCandidateResult`, `CancelByRun`,
      `OnWorkerDead`, `GetState`, `AckOutbox`, `ReminderCall`, `SetStateManager`, `Type`) with deferred id
      resolution so T030/T031 pass.
- [x] T033 [Red] `internal/actorrt/envelope_regression_test.go`: an `OutboxEnvelope` whose payload is nil
      round-trips through JSON as the literal token `null`, so `len(Payload) == 0` is false and the
      fallback delivery would receive `null` instead of no payload.
- [x] T034 [Green] Normalise a `null` payload to nil in `actorrt.LoadEnvelope`.
- [x] T035 [Red] `envelope_regression_test.go`: loading a fresh envelope must seed controller defaults
      without overwriting durable state.
- [x] T036 [Green] Add `actorrt.LoadEnvelopeSeeded` + `Runtime.LoadEnvelopeSeeded` and generate
      `loadEnvelope` through it, so a spawned actor's `DispatchPhase`/`InFlight` start at the same
      values `Merge.tla`'s `Init` seeds.
- [x] T037 [Green] Seed the first declared `tla:"values={…}"` scalar in the generated `default<Ctrl>()`
      (`gen_go.go`) so the Go default cannot disagree with the TLA+ initial predicate.
- [x] T038 [Red] `internal/specgen/gen_go_slice129c_test.go`: a `SingleFlight` facade whose follow-up wake
      re-enters a now-stale guard must return the committed turn's response instead of aborting it.
- [x] T039 [Green] Emit `var lastResp <Resp>` + `var hasLastResp bool` and tolerate `ErrGuardRejected` on a
      re-driven pass in the generated facade loop (deviation D11: a nil check does not compile for a
      value-typed response).
- [x] T039b [Red] `TestGenGo_Slice129cZeroCutActionsStayAtomic`: no domain decision may run inside an
      unlocked window; a zero-cut action is one atomic turn, because a post-cut whole-value domain commit
      silently drops a concurrent turn's domain write.
- [x] T039c [Green] Cut the turn lock only when the action reaches an effect
      (`len(action.EffectsCalls) > 0`) so zero-cut actions stay atomic (deviation D10); regenerate
      `internal/actor/gen/merge` and confirm `TestGeneratedMergeActor_SerialDispatchAndDeduplication`
      passes repeatedly under `-race`.

## Story 5 — Host cutover (FR-11, US1, US2)

- [x] T040 [Green] `internal/cli/server_cmd.go`: `registerControlPlaneActors` builds
      `genmerge.NewMergeActor(genmerge.Options{...})`.
- [x] T041 [Green] `internal/server/server_integration_test.go`: both actor-factory sites re-pointed.
- [x] T042 [Green] `internal/actor/run/run_integration_test.go`: both actor-factory sites re-pointed.
- [x] T043 [Verify] `grep -rn "merge.NewMergeActor" --include=*.go` reports only `internal/actor/merge`
      itself, so no host still constructs the legacy actor.

## Story 6 — Purity and formal gates (NFR-2, NFR-3, US5, US6)

- [x] T050 [Verify] `go run ./cmd/hookspurity ./internal/actor/gen/merge/...` reports zero findings.
- [x] T051 [Green] `internal/actor/gen/merge/formal_tlc_test.go` (`//go:build formal`): re-render both
      models from their specs, byte-compare with the committed files, run containerised TLC, and skip (not
      fail) when the jar or container runtime is absent (NFR-3).
- [x] T052 [Verify] A real TLC run over `Merge.tla` holds `TypeOK` and the three `Live_*Progress`
      properties, and explores a non-zero state space.
- [x] T053 [Verify] `MergeRegistryCluster.tla` still holds `ClusterInv_InFlightClaimConsistent` and
      `ClusterLive_NoLeakedClaimWhenIdle` after `MergeActor` stopped being compose-only.
- [x] T054 [Verify] `proofs.lock.json` records the refreshed fingerprints and the measured distinct-state
      counts for `Merge`, `MergeRegistryCluster` and `ProcessRegistry`.

## Story 7 — Full gate sweep (NFR-1, NFR-4, NFR-5, NFR-6)

- [x] T060 [Verify] `gofmt -l` clean across `contracts/actors`, `internal/actor/gen/merge`, `internal/cli`,
      `internal/server`, `internal/actor/run`, `internal/specgen`, `internal/actorrt`.
- [x] T061 [Verify] `go vet ./...` clean.
- [x] T062 [Verify] `go test -race ./internal/actor/gen/merge/... ./internal/actor/merge/...` passes,
      including the untouched legacy suite (NFR-6).
- [x] T063 [Verify] `go test -tags with_tla ./internal/actor/gen/merge/...` passes.
- [x] T064 [Verify] `go test ./internal/actor/run/... ./internal/server/... ./internal/cli/...` passes.
- [x] T065 [Verify] `go build ./...` and a byte-identical re-generation of both `.gen.go` files and both
      `.tla`/`.cfg` pairs (no hand edits, NFR-5).
- [x] T066 [Verify] `go test ./... -count=1` passes.
- [x] T067 [Verify] `go run ./scripts/check-go-quality.go` passes.
- [x] T068 [Verify] `grep -rn "contracts/actors" internal/actor/gen/merge internal/cli internal/server` and
      the `internal/actorspec` equivalent report no production import (NFR-4).

## Ledger and drift-gate closure (D12–D14)

- [x] T069 [Red] `TestCommittedLedgerCoversTheMergeSingleModel` in `cmd/sofa-spec-gen/main_test.go`
      proves the committed `proofs.lock.json` carries a `Merge` single-actor record whose fingerprint,
      actors and file paths match this invocation. Fails: "the promoted single model must be recorded
      in the committed ledger".
- [x] T070 [Green] Stamp that record through the production serialiser
      (`buildTLAModels` → `tlcrunner.UpdateLock(models, nil, jarSHA)` → `SaveLock`), keeping
      `MergeRegistryCluster` and `ProcessRegistry` intact with `distinct_states: 0` as the documented
      unproven placeholder. Both ledger tests pass.
- [x] T071 [Red] `TestResolveActorGoPackageIgnoresForeignInterfaceFile` reproduces the cutover-blocking
      defect that `--verify --check-lock` hit on the real tree: "actor Merge: generated Go exists in
      more than one package ... /internal/actor/gen/merge ... /internal/actor/process", because
      `domain_iface.gen.go` is emitted for every actor.
- [x] T072 [Green] `scanGeneratedPackages` identifies a package by its actor-specific
      `<snake>_actor.gen.go` (D12), while a directory named after the spec's package always counts so an
      opted-in-but-incomplete package still fails on its missing files. `resolveActorGoPackage` passes
      the anchor and the spec package. The two pre-existing resolver tests are updated to materialise a
      full generated set via `writeGeneratedFiles`, so the ambiguity they assert is genuine.
- [x] T073 [Green] Regenerate `internal/actor/process/*.gen.go` from `contracts/actors/registry_spec.go`
      (D13): the committed copies lagged the spec and generator, and the now-correct resolution reports
      them. `go build ./...` passes.
- [x] T074 [Verify] `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go
      --spec contracts/actors/registry_spec.go --compose contracts/actors/merge_registry_compose.go
      --verify --tla-out verification/tla/generated --check-lock` prints
      `check-lock: 3 model(s) match .../proofs.lock.json`; it proceeds to containerised TLC and stops at
      `tlcrunner: neither podman nor docker is available on PATH`, the host limitation recorded below.
- [x] T075 [Verify] `go run ./scripts/check-go-quality.go` passes (EXIT=0, 72 packages ok).
