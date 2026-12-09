# Feature Specification: `ProcessRegistryActor` Worker Taints, `Tainted` Placement Funnel and Four Lifecycle Events

Feature branch: `145-registry-worker-taints-placement-funnel-and-events`
Blueprint: `docs/stage9/145-registry-worker-taints-placement-funnel-and-events.md`

## Summary

Stage 9 Track E slice 145 teaches the singleton `ProcessRegistryActor` about worker taints so that
Track E tolerations (`143`/`144`) can actually steer placement, and publishes the four worker
lifecycle events the SEP-3415 fan-out (`149`) and CLI `wait-idle` gate (`150`) depend on.

The legacy package `internal/actor/registry` keeps owning the wire protocol only: it gains the
shared DTOs plus `ClientStub.UpdateTaints`. All state-machine behaviour lands in the model-driven
line (`contracts/actors/registry_spec.go` → `internal/actor/gen/registry/{*.gen.go,domain}`).
Nothing in `internal/third_party/wontonsched`, the `ConfigActor`, the `MCPEventJournalActor` or
the suspended Stage 7 Track A IM types is touched.

## User Stories

### US1 — Worker taint lifecycle RPC (P1)

As a cluster operator I can `PUT`/`PATCH` a worker's taint set, so that no new task lands on a
worker I am upgrading.

- A worker record carries a normalized, deduplicated, ascending taint set (`[]string`).
- `RegisterProcess` writes the initial taint set for a NEW process and **preserves** the existing
  taints when the same live `process_id` simply refreshes its capacity.
- `UpdateTaints` supports `Mode = set|add|remove` (default `set`) plus `Add`/`Remove` combinations.
  - Validation: token grammar (`internal/spec.ValidateTaintToken`), `<= 64` entries,
    `add ∩ remove == ∅`.
  - `ErrWorkerNotFound` for an unknown `process_id`, `ErrWorkerDead` for a retired one.
- After a real change the drain reservation is revalidated (`reconcileDrain`) and, when no
  reservation survives, immediately re-established for the oldest satisfiable queued claim
  (`ensureDrainReservation` + `drainEligibleClaim`).
- `Heartbeat` echoes the authoritative taint snapshot (`Taints`, `TaintsKnown`) so a restarting
  worker never loses in-memory taints: `TaintsKnown = true` for HEALTHY and for a retained DEAD
  record (`FenceRequired`), `false` for an unknown `process_id`.

### US2 — Taint-aware placement funnel (P1)

As the scheduler I reject a candidate worker whose taints are not a subset of the claim's
tolerations, so taints act as a `NoSchedule` gate rather than a hint.

- `PlacementRejections.Tainted` is the 7th dimension, evaluated **after** `HostDisabled` and
  **before** `Constraint`; `Summary()` renders `tainted=%d`.
- `hostsClaimOnEmpty` (the drain-target predicate) applies the same subset test, so a reservation
  can never target a worker whose taints the queued claim does not tolerate.
- `ClaimSlotReq` carries `Tolerations`, `TaskKind` (default `worker`) and `NoQueue`;
  `PendingClaim` persists `Tolerations` and `TaskKind`.
- `NoQueue = true` never appends to the pending queue and never opens a drain reservation, and a
  probe that changed nothing performs **zero** StateStore writes.
- `EphemeralSyncOwnerActorType = "TaskDispatcher"` leases that are purged when a worker turns DEAD
  release their slots but generate no `PendingDeadAcks`/`OnWorkerDead` notice.

### US3 — Four lock-outside lifecycle events (P1)

As an operator I receive `sofa.worker.events` messages so the UI/CLI can react to worker state
without polling.

- Kinds: `task_started`, `drained`, `taints_cleared`, `liveness_changed`.
- `NextEventSeq` is persisted and monotonic; the sequence number and event payload are produced
  inside the turn lock, publishing happens **after** the successful save and after the turn mutex
  is released, is best effort, and never rolls back committed state.
- Triggers:
  - `task_started` only for a NEW grant (never an idempotent replay).
  - `drained` only on `ReleaseSlot` `>0 → 0` (`reason=tasks_completed`) and on the first new taint
    while `ActiveSlots == 0` (`reason=tainted_while_idle`); hard-suppressed for identical re-sets,
    untaints and DEAD purges.
  - `taints_cleared` only for a live worker whose `len(prev) > 0 && len(next) == 0`.
  - `liveness_changed` on HEALTHY→SUSPECT, SUSPECT→DEAD (with `purged_leases`) and
    SUSPECT→HEALTHY (heartbeat, same-process refresh, probe success).
- `Taints` always serializes as `[]`, never `null`; `Hostname` comes from
  `proc.Attributes["hostname"]`.

## Functional Requirements

- FR-1: every new/changed shared type lives in `internal/actor/registry/types.go`;
  `ClientStub.UpdateTaints` is the only change in `internal/actor/registry/actor.go`.
- FR-2: the TLA+ control projection only gains the 1-bit zero-safe `WorkerTainted map[string]bool`;
  no `[]string` may enter `RegistryCtrl`.
- FR-3: `OnUpdateTaints` is a generated RPC action with an exhaustive three-valued outcome switch;
  invalid input and the DEAD/not-found sentinels are returned by `DomainLogic` (never `s.Require`).
- FR-4: deep copies are complete — `State.Clone`, `clonePendingQueue` and `Project` clone `Taints`
  and `Tolerations` so a turn can never alias persisted slices.
- FR-5: the no-op-write guarantee is implemented by suppressing an unchanged envelope save in
  `internal/actorrt` behind an opt-in `SkipUnchangedSave` flag used only by the registry actor.
- FR-6: `gofmt`, `go vet ./...`, `hookspurity` (0 warnings) and the whole `go test ./...` suite pass.

## Out of Scope

- REST/MCP/CLI/WebUI surfaces (`148`–`151`), worker-side taint flags (`147`), merge/action/trap
  toleration wiring (`146`), SEP-3415 event journal registration (`149`).
- Any change to `internal/third_party/wontonsched`, `ConfigActor`, `MCPEventJournalActor`, or the
  suspended Stage 7 Track A IM slices.

## Acceptance Scenarios (see `tasks.md` for the executable matrix)

1. Untolerated claim skips a tainted worker; partial tolerations are still rejected; a superset
   toleration schedules onto it.
2. Tainting the `ActiveDrain` target withdraws/migrates the reservation; untainting the last
   blocked worker immediately re-establishes it in the same `UpdateTaints` turn.
3. `NoQueue` miss returns `Granted=false, Pending=false`, leaves the queue empty and performs no
   `StateManager.Save`; `TaskDispatcher` leases leave `PendingDeadAcks` empty on DEAD.
4. The full event matrix: one `task_started` per grant, no replay duplicates, `drained` only on the
   two positive transitions, `taints_cleared` exactly once, `liveness_changed` on every status
   transition, and no `drained` when a DEAD purge empties the slots.
5. `Heartbeat` taint echo and `ErrWorkerDead` from `UpdateTaints` on a DEAD worker.
