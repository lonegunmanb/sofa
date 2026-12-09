# Tasks: Slice 145 — Registry Worker Taints, `Tainted` Funnel and Lifecycle Events

Blueprint: `docs/stage9/145-registry-worker-taints-placement-funnel-and-events.md`
Spec: `spec.md` · Plan: `plan.md`

TDD order: every story lists its failing (Red) tests **before** the implementation tasks that make
them pass (Green), followed by the shared refactor/verification gates. `T0xx` tasks are shared
plumbing that both stories need; they are still test-first where a test can be written first.

## Phase 1 — Shared contracts & generated plumbing

- [x] T001 Red: assert the shared wire surface from the consuming side —
      `TestSchedulerFunnelCountsFirstFailureOncePerWorker` (the `Summary()` renders `tainted=%d`
      between `host_disabled` and `constraint`) and `TestRegistryEvents*` (the events default to
      `DefaultWorkerEventsTopic` / `daprhost.PubSubComponentName`) fail until the constants and the
      7th counter exist.
- [x] T002 Add the slice-145 DTOs to `internal/actor/registry/types.go`: `Taints` on
      `ProcessRecord`/`RegisterProcessReq`, `Taints`+`TaintsKnown` on `HeartbeatResp`,
      `Tolerations`/`TaskKind`/`NoQueue` on `ClaimSlotReq`, `Tolerations`/`TaskKind` on
      `PendingClaim`, `Tainted` on `PlacementRejections` (+ `Summary()`), `UpdateTaintsReq/Resp`,
      `ErrWorkerNotFound`/`ErrWorkerDead`, `WorkerLifecycleEvent`, `WorkerEventPublisher`, the
      `WorkerEvent*`/`WorkerDrainReason*`/`TaskKind*` constants.
- [x] T003 Add `ClientStub.UpdateTaints` to `internal/actor/registry/actor.go` (protocol-only change;
      no state-machine logic in the legacy package).
- [x] T004 Extend `contracts/actors/registry_spec.go`: `WorkerTainted map[string]bool` 1-bit ctrl
      projection, `//tla:model_set`-free `WorkerTainted` zero-safe flag, `UpdateTaintsOutcome`
      (`TaintsApplied`/`TaintsCleared`/`TaintsUnchanged`), `RegistryDomain.UpdateTaints`, and the
      `//sofa:rpc method=UpdateTaints` action `OnUpdateTaints` with an exhaustive three-branch
      switch.
- [x] T005 Add the `ClaimNoFit ClaimOutcome` verdict (empty `case` in `OnClaimSlot`, a documented
      no-op TLA disjunct) so `NoQueue` misses are distinguishable from ordinary queueing.
- [x] T006 Regenerate `internal/actor/gen/registry/{domain_iface,process_registry_actor}.gen.go` with
      `go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out
      internal/actor/gen/registry` (8 RPC turns + the `ListProcesses` query, 13 ctrl fields,
      9 domain methods; never hand edited).
- [x] T007 Regenerate `verification/tla/generated/ProcessRegistry.tla` + `.cfg` and refresh
      `proofs.lock.json` fingerprints (`--tla-out verification/tla/generated --update-lock` path;
      the host has no container runtime so `distinct_states` stays at its documented `0`).

## Phase 2 — US1: worker taint lifecycle RPC (P1)

- [x] T101 Red: `TestSchedulerRegisterRefreshPreservesTaints` — a NEW registration stores the
      normalized ascending, deduplicated set; a same-`process_id` refresh keeps it.
- [x] T102 Red: `TestRegistryHeartbeatEchoesAuthoritativeTaints` — `Taints`+`TaintsKnown:true` for
      HEALTHY and for a retained DEAD record, `TaintsKnown:false` (known `nil`) for unknown ids.
- [x] T103 Red: `TestRegistryUpdateTaintsRejectsInvalidRequests` — bad token, `> 64` entries,
      `add ∩ remove ≠ ∅`, unknown mode, unknown `process_id` (`ErrWorkerNotFound`) and DEAD
      (`ErrWorkerDead`); every message mentions `taint`.
- [x] T104 Red: `TestRegistryCloneIsolatesTaintsAndTolerations` — `State.Clone`, `clonePendingQueue`
      and `Project` deep-copy the taint/toleration slices.
- [x] T105 Green: `domain/logic.go` `Register` stores normalized `req.Taints` for a new record and
      preserves them on refresh; blanks are trimmed and dropped via `normalizeTaintRequest`.
- [x] T106 Green: `domain/logic.go` `Heartbeat` echoes the authoritative snapshot
      (`TaintsKnown = exists`), retaining the DEAD-record `FenceRequired` contract.
- [x] T107 Green: `domain/logic.go` `UpdateTaints` — mode → existence → DEAD → normalize →
      overlap validation, `(base ∪ add) \ remove` application, `TaintsApplied`/`TaintsCleared`/
      `TaintsUnchanged` verdicts, `reconcileDrain` plus an immediate
      `ensureDrainReservation(drainEligibleClaim(...))` when no reservation survives.
- [x] T108 Green: `gen/registry/logic.go` `UpdateTaints` glue — domain-sentinel passthrough and
      verdict→outcome mapping, `stageEvents` after the transition.

## Phase 3 — US2: taint-aware placement funnel (P1)

- [x] T201 Red: `TestSchedulerTaintFunnelAdmissionMatrix` — untolerated tainted worker skipped,
      partial tolerations rejected, superset toleration scheduled.
- [x] T202 Red: `TestSchedulerTaintFunnelCountsEveryDimension` /
      `TestSchedulerFunnelCountsFirstFailureOncePerWorker` — `Tainted` is the 7th counter, ordered
      after `host_disabled` and before `constraint`.
- [x] T203 Red: `TestSchedulerTaintWithdrawsAndRestoresDrainReservation` — tainting the
      `ActiveDrain` target withdraws the reservation, untainting the last blocked worker
      re-establishes it inside the same `UpdateTaints` turn.
- [x] T204 Red: `TestSchedulerNoQueueProbeNeverQueuesOrPersists` —
      `Granted=false`/`Pending=false`/`PendingQueueLen=0`, `Reason` contains `no_queue`, no
      `PendingQueue` entry, no `ActiveDrain`, and zero `StateManager.Save` calls.
- [x] T205 Red: `TestSchedulerEphemeralSyncOwnerSkipsDeadAcks` — a `TaskDispatcher` lease purged on
      DEAD still zeroes `ActiveSlots`/removes the lease but leaves `PendingDeadAcks` empty.
- [x] T206 Green: `domain/scheduler.go` `rankCandidates` rejects with `Tainted` immediately after
      `HostDisabled` and before `Constraint` via `corespec.ToleratesAll`.
- [x] T207 Green: `domain/scheduler.go` `hostsClaimOnEmpty` applies the same subset predicate, so a
      drain target is never chosen for a claim that does not tolerate its taints.
- [x] T208 Green: `domain/scheduler.go` persists `Tolerations`/`TaskKind` on `PendingClaim` and
      clones them in `clonePendingQueue`.
- [x] T209 Green: `domain/logic.go` `Claim` honours `TaskKind`/`Tolerations`/`NoQueue` and returns
      `ClaimNoFit` with a `no_queue: no fit (...)` reason without queueing or persisting.
- [x] T210 Green: `domain/logic.go` `purgeProcessLeases` skips `appendDeadAck` for
      `regtypes.EphemeralSyncOwnerActorType`.
- [x] T211 Green: `internal/actorrt/runtime.go` `Config.SkipUnchangedSave` + JSON-envelope baseline
      in `Runtime.SaveAtomic`, enabled only by `NewProcessRegistryActor`, delivering the zero-write
      guarantee generically.

## Phase 4 — US3: four lock-outside lifecycle events (P1)

- [x] T301 Red: `TestRegistryEventsTaskStartedOncePerGrant` — exactly one `task_started` per new
      grant, none on an idempotent replay.
- [x] T302 Red: `TestRegistryEventsDrainedOnlyOnPositiveTransitions` — `drained` only on
      `ReleaseSlot` `>0 → 0` (`tasks_completed`), never on identical re-sets/untaints/DEAD purge.
- [x] T303 Red: `TestRegistryEventsTaintedWhileIdleLifecycle` — `drained(tainted_while_idle)` for the
      first new taint on an idle worker, `taints_cleared` exactly once for a live worker emptying
      its set.
- [x] T304 Red: `TestRegistryEventsLivenessChangedTransitions` — HEALTHY→SUSPECT (suspect and
      sweep), SUSPECT→DEAD (`purged_leases`), SUSPECT→HEALTHY (heartbeat / refresh / probe heal);
      never `drained` on DEAD.
- [x] T305 Red: `TestRegistryEventPublicationIsBestEffort` — a failing publisher never fails the
      RPC and never rolls back committed state.
- [x] T306 Green: `domain/state.go` `NextEventSeq` (persisted, monotonic) + `PendingEvents`
      (`json:"-"`) and `Clone()` support.
- [x] T307 Green: `domain/events.go` — `nextWorkerEvent` id allocation (`evt_wtask_*`/`evt_wdrain_*`/
      `evt_wtclear_*`/`evt_wlive_*`), `Hostname` from `proc.Attributes["hostname"]`, `Taints` always
      serialized as `[]`, and the four emit helpers with their suppression rules.
- [x] T308 Green: `gen/registry/effects.go` — `stageWorkerEvents`/`takeWorkerEvents`/
      `publishWorkerEvents` on a mutex-guarded slot, deduplicated by `EventID`, defaulting to
      `daprhost.PubSubComponentName` / `sofa.worker.events`.
- [x] T309 Green: `internal/actorrt` `Config.AfterCommit` invoked after `mu.Unlock()` on both
      `FlushHeadOutbox` paths; `gen/registry/actor.go` wires `AfterCommit: publishWorkerEvents` and
      `Options.{EventPublisher,PubSubName,WorkerEventsTopic}`.

## Phase 5 — Refactor & verification gates

- [x] T401 Refactor: `gofmt -s -w` on every touched Go file (`internal/actor/gen/registry/**`,
      `internal/actor/registry/**`, `internal/actorrt/**`, `contracts/actors/registry_spec.go`).
- [x] T402 Purity: `go run ./cmd/hookspurity ./internal/actor/gen/registry/...` reports zero
      findings (`HP001`–`HP005`) — the domain package performs no I/O or clock access.
- [x] T403 `go vet ./...` clean; `go build ./...` clean.
- [x] T404 Tier 1: `go test ./internal/actor/gen/registry/... ./internal/actor/registry/...
      ./internal/actorrt/... -count=1` green (includes the `-race` run below).
- [x] T405 Tier 1 full: `go test -race ./internal/actor/gen/registry/... -count=1` green.
- [x] T406 Whole repo: `go test ./... -count=1` green.
- [x] T407 Formal: `go run ./cmd/sofa-spec-gen ... --verify --check-lock` reports
      `3 model(s) match proofs.lock.json`; TLC driven directly with the pinned
      `tools/tla/tla2tools.jar` (the containerised `scripts/verify-tla.sh` needs podman/docker,
      unavailable on this host).
      - `ProcessRegistry` reaches 5 632 distinct states (166 975 generated) at the same pre-existing
        temporal counter-example the committed baseline already produces (5 590 distinct states);
        the defect is a `Stage0_ClaimSlot`/`Live_ClaimSlotProgress` wake-gating artifact that
        predates slice 145 and is documented in `/.sofa/artifacts/summary.md`.
- [x] T408 Quality gate: `go run ./scripts/check-go-quality.go` green.
- [x] T409 Docs: `summary.md` written to `/.sofa/artifacts/summary.md` with implementation notes and
      verification evidence.
