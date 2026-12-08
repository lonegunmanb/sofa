# Spec: Slice 129c — `MergeActor` leaves `compose_only`, generates `internal/actor/gen/merge` and hard-wires every host

**Feature**: `specs/129c-gen-merge-actor-cutover-and-lease-leak-fix/`
**Blueprint**: `docs/stage9/129c-gen-merge-actor-cutover-and-lease-leak-fix.md`
**Design**: `docs/stage9/model-driven-actor-codegen-design.md` (§1 markers, §3 envelope/runtime, §4 Go backend, §5 TLA+ backend)
**Depends on**: `129b` (compiler + `actorrt` completeness), `127`/`128` (generated actor packages), `129` (`--compose`)

## 1. Problem statement

`MergeActor` is the last Track A actor that still ships **two different programs for one protocol**:

* the TLA+ model under `verification/tla/generated` is produced from `contracts/actors/merge_spec.go`,
  which is frozen as `//sofa:compose_only` — it only exists so the joint
  `MergeActor × ProcessRegistryActor` cluster can be model-checked;
* production runs the 2,104-line hand-written `internal/actor/merge/actor.go`.

Nothing keeps the two in sync, and the hand-written dispatch loop has a **slot-leak class of bug**: six
`ReleaseSlot` calls in `tryDispatchNext` discard their error and never record the claim key in a durable
pending-release set, so a transient registry failure permanently burns one concurrency slot of a worker.

This slice closes both gaps at once: the specification becomes the production source of truth, the generated
state machine is hard-wired into every cross-package host, and the compensation backlog is durable.

### 1.1 The six swallowed releases (measured, not guessed)

`internal/actor/merge/actor.go` `tryDispatchNext`:

| line | path | current behaviour |
| --- | --- | --- |
| 1113 | claimed ticket cancelled while the slot was being acquired | `_ = ReleaseSlot(...)`, claim lost |
| 1119 | queue head changed while the slot was being acquired | same |
| 1124 | stale granted claim after re-reading state | same |
| 1143 | grant observed for a ticket that is no longer in flight | same |
| 1149 | worker dispatcher unavailable | same |
| 1191 | dispatcher rejected the candidate | same |

Each leaks one slot on any transient gRPC error. The generated model replaces all six with
`ctrl.PendingReleases` + the durable `merge-claim-release-retry` reminder, drained by one idempotent
`SweepReleases` action that TLC proves eventually empties (`Live_SweepReleasesProgress`).

## 2. Scope

### In scope

1. `contracts/actors/merge_spec.go` — remove `//sofa:compose_only`; declare `MergeCtrl`, the 9 `MergeDomain`
   decisions, the 4 `MergeEffects` operators, 8 actions and the two-stage `DispatchPhase` transition.
2. Generated production actor `internal/actor/gen/merge/{domain_iface.gen.go,merge_actor.gen.go}` with
   `Type() == "MergeActor"`, `AckOutbox`, `DispatchReminder`, single-key `sofa:actor:envelope` persistence.
3. Pure domain `internal/actor/gen/merge/domain` (`state.go`, `logic.go`) with `0` `hookspurity` findings.
4. Hand-written adapter layer `internal/actor/gen/merge/{effects.go,actor.go}`: out-of-lock staging table,
   `mergeLogicAdapter`, `NewMergeActor(Options)`, `SetStateManager`, `ReminderCall`, `TransformOutgoing`,
   `Fallback.DeliverOutbox`.
5. Generated formal models `verification/tla/generated/Merge.{tla,cfg}` and
   `MergeRegistryCluster.{tla,cfg}` + refreshed `proofs.lock.json`.
6. Hard-wire the **three** cross-package hosts (`internal/cli/server_cmd.go`,
   `internal/server/server_integration_test.go`, `internal/actor/run/run_integration_test.go`).
7. Tests: unit, `//go:build integration`, `//go:build formal`, plus the multi-instance delayed `SetID`,
   no-`MessageID`-collision and six-rollback-path lease-retention regressions.

### Out of scope (non-negotiable)

* **Deleting or editing `internal/actor/merge`** — sources *and* its own tests stay byte-identical. Its
  `types.go` DTOs (`EnqueueCandidateReq`, `CancelByRunReq`, `GetMergeStateReq`, `OnWorkerDeadResp`,
  `MergeCandidateNotification`, …) remain the shared protocol anchors of the whole repository.
* `internal/actor/registry`, `wontonsched`, and every other actor package.
* Rewriting `internal/actor/run`'s `daprMergeController` to the new DTOs: the generated actor keeps the legacy
  wire method names through thin facades, so no downstream consumer changes.

## 3. User stories

* **US1 — one program, one protocol.** As the control-plane maintainer, production runs the *generated*
  `MergeActor`, so a spec change can no longer silently diverge from what ships.
* **US2 — zero protocol churn.** As the owner of `internal/actor/run`/`node`/`server`, I keep calling
  `EnqueueCandidate`, `CancelByRun` and `GetState` with the existing `internal/actor/merge` DTOs; the generated
  actor answers with the same JSON on the same Dapr method names.
* **US3 — no leaked slots.** As a worker owner, every post-claim failure path retains the claim key and retries
  `ReleaseClaim` until the registry confirms the slot is free, so a flake can never permanently shrink a
  worker's concurrency.
* **US4 — crash-safe dispatch.** As an operator, an actor process that dies between `CLAIMED` and `RUNNING`
  resumes the launch on the next slot reminder instead of parking the queue forever.
* **US5 — the purity gate keeps the model honest.** As a reviewer, `cmd/hookspurity` reports zero findings on
  `internal/actor/gen/merge/...`, so no decision can hide transport or mutable struct state.
* **US6 — formal proof of the compensation loop.** As a reviewer, TLC proves `TypeOK` and the three progress
  properties of `Merge.tla`, and the joint `MergeRegistryCluster.tla` cluster is verified in the same ledger as
  `ProcessRegistry`.
* **US7 — multi-instance correctness.** As the Dapr runtime, the actor resolves its own id lazily, so two
  instances created before `SetID` still flush their own outbox and ack their own reminders.

## 4. Functional requirements

* **FR-1** `sofa-spec-gen` compiles `contracts/actors/merge_spec.go` into Go **and** TLA+ with zero findings.
* **FR-2** The generated `Type()` is `MergeActor`; the actor persists through one `actorrt.KeyActorEnvelope`
  key and never reads the legacy `merge_queue_v1` key.
* **FR-3** `TryDispatch` contains exactly **one** cut point (`eff.ClaimSlot(pinned claim key)`) and splits the
  verdict `{PrepFault, Saturated, Granted}` into exhaustive branches with the post-claim re-read guard.
* **FR-4** `LaunchClaimed` contains exactly **one** cut point (`eff.LaunchWorker(ticket, claim)`) and splits
  `{Accepted, Rejected, NoDispatcher}`; `Rejected` and `NoDispatcher` **must** add the claim to
  `PendingReleases` and arm `merge-claim-release-retry`.
* **FR-5** `SweepReleases` contains exactly **one** cut point (`eff.ReleaseClaim(peeked claim)`) and re-wakes
  itself while `PendingReleases` is non-empty, cancelling the reminder only when the set is empty.
* **FR-6** Every other RPC (`AdmitTicket`, `ReportOutcome`, `CancelTicket`, `WorkerDeadTicket`, `GetMergeState`)
  is a zero-cut fast action whose validation errors surface as `error` values, never as a `s.Require` guard.
* **FR-7** `MergeDomain` mutations never run inside the cut point: the generated actor clones the domain and
  calls `MergeDomainLogic` while holding the turn lock, with no I/O in the call.
* **FR-8** The hand-written facade exposes `EnqueueCandidate`, `ReportCandidateResult`, `CancelByRun`,
  `OnWorkerDead`, `GetState`, `AckOutbox`, `ReminderCall`, `SetStateManager` and `Type` with the legacy
  signatures and JSON.
* **FR-9** `ReminderCall` routes `merge-ack-retry` → `flushOutbox`, `merge-claim-release-retry` →
  `DispatchReminder` (unregister when the backlog is empty), `merge-slot-retry` → `DispatchReminder` **and**
  `LaunchClaimed(ctx, nil)` so a crash in `CLAIMED` self-heals, and everything else to `DispatchReminder`.
* **FR-10** `TransformOutgoing` refreshes `LatestTargetSHA` from `PendingNotices` for the same merge epoch
  before the outbox row is serialised; with no `RelayPublisher` the fallback delivery calls
  `runNotifier.OnMergeCandidateFinished` synchronously.
* **FR-11** The three hosts construct the actor only through `genmerge.NewMergeActor(genmerge.Options{...})`.
* **FR-12** `MergeRegistryCluster.{tla,cfg}` regenerates from the unchanged compose file and keeps the
  `ClaimSlot`/`ReleaseClaim`/`ReportSuspect` wiring plus the `REGISTRY_TO_OWNER → OnWorkerDead` outbox.

## 5. Non-functional requirements

* **NFR-1** `go run ./scripts/check-go-quality.go` passes (gofmt, vet, tests, no generated-file drift).
* **NFR-2** `go run ./cmd/hookspurity ./internal/actor/gen/merge/...` reports zero findings.
* **NFR-3** Containerised TLC lives behind `//go:build formal`, so plain `go test ./...` has no external
  dependency.
* **NFR-4** No production package under `cmd/sofa`, `internal/server` or `internal/actor/*` imports
  `contracts/actors` or `internal/actorspec`.
* **NFR-5** Generated `*.gen.go` / `*.tla` / `*.cfg` are never hand-edited; ledger fingerprints are only
  refreshed from a real TLC run.
* **NFR-6** `internal/actor/merge` keeps passing its own unit and integration suites unchanged.

## 6. Deviations from the blueprint (recorded, deliberate)

| # | Blueprint wording | Implemented | Why |
| --- | --- | --- | --- |
| D1 | `req=*mergetypes.TryDispatchReq` | spec-local `TryDispatchRequest` value | the TLA backend cannot resolve fields of a pointer request type |
| D2 | `//tla:bound MaxEpoch = 2` | `MaxEpoch` **and** `MaxLatestEpoch` | the numeric ctrl field `LatestEpoch` needs a bound named after the field |
| D3 | shared `ClaimOutcome`/`LaunchOutcome`/`ReleaseOutcome` | merge-local `MergeClaimOutcome`, `MergeLaunchOutcome`, `MergeReleaseOutcome`, … | extending the frozen shared registry enum would break `[SPEC003]` exhaustiveness in the registry spec |
| D4 | `TicketClaims` only | plus `TicketRuns` | `s.Emit` needs the owning run id at the cut point and the blueprint forbids string concatenation in specs |
| D5 | `s.Emit(..., correlationID)` positional correlation | `s.Emit` with 4 args; notices keyed by `env.TargetActorID` | the frozen TLA backend accepts exactly 4 emit arguments; the target actor id *is* the correlation |
| D6 | effects resolve config inline | thin adapter reads the staged snapshot; effects add `context.Background()` + `DefaultStepRPCTimeout` | the generator passes no `ctx` into the effects boundary |
| D7 | `MaxOutbox` declared in the spec header | removed | the generator already emits `MaxOutbox == <derived>`; a second declaration is a TLA+ redefinition error |
| D8 | liveness `Live_<Action>Progress` as `<>(pc # "IDLE")` | `<>(pc # "IDLE" \/ ~guard)` | with an externally drainable queue (`CancelByRun`, `ReportOutcome`) the original shape reports *false* violations; the extended shape still catches real starvation and keeps the `tlamin_nowake` negative control red |
| D9 | `nextClaimKey` recomputed with `MapSet` before the cut point | stable base claim key in `ctrl.TicketClaims`, attempt-fenced lease keys in the domain | the spec would need string concatenation, which the frozen IR rejects |
| D10 | zero-cut actions (`AdmitTicket`, `ReportOutcome`, `CancelTicket`, `WorkerDeadTicket`) still lowered with a cut around the domain call | a zero-cut action runs as one atomic turn: the generator cuts only when the action reaches an effect (`len(action.EffectsCalls) > 0`) | the domain is a whole-value result, so a pre-cut clone plus a post-cut replace drops any domain write a concurrent turn made in the window (reproduced as a lost ticket in `TestGeneratedMergeActor_SerialDispatchAndDeduplication`) |
| D11 | `var lastResp <Resp>` + nil check | `var lastResp <Resp>` + `var hasLastResp bool` | a value-typed response makes `lastResp != nil` uncompilable, and the flag keeps the re-drive tolerance for pointer and value responses alike |
| D12 | drift gate matches any generated file name | drift gate identifies a package by its `<snake>_actor.gen.go`, and by directory name for the spec's own package | `domain_iface.gen.go` is emitted for every actor, so once the cutover package `internal/actor/gen/merge` existed next to `internal/actor/process` the gate reported "generated Go exists in more than one package" and `--check-lock` could not run at all. Keeping directory-name matching preserves the intended fail-closed behaviour for a package that holds only some of its generated files |
| D13 | nothing | `internal/actor/process/*.gen.go` regenerated | that package is imported by no production code (only comments mention it; slice `129d` deletes it), and its committed generated files lagged the current spec and generator. The gate correctly reports the drift, so the artifacts were regenerated from the spec rather than hand-edited |
| D14 | `proofs.lock.json` gains the `Merge` record via the documented placeholder | the record is stamped by `tlcrunner.UpdateLock(models, nil, jarSHA)` through the production serialiser | promoting `MergeActor` out of `//sofa:compose_only` makes `Merge` a required single model, and `CheckModelDrift` fails for a passed model with no record. No container runtime exists on the authoring host, so `distinct_states: 0` is the sanctioned unproven placeholder that `SelectAffectedModels` re-verifies |
