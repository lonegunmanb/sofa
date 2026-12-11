# Issue #57 Slice 2e — Run cold recovery and end-to-end convergence

## Summary

Merge instances can be left in a torn cold snapshot: the rich domain has already settled or
cancelled a ticket, while the control projection still names it as in flight, the lease release is
only partially recorded, and no reminder, wake, enqueue, or worker report will ever arrive. A Run
recovered by `OperatorActor.RecoverActiveRuns` must drive `MergeActor.Recover` for every
non-terminal merge tracking record so the merge actor repairs its own control projection, release
obligations, outbox notifications, and reminders without new external events.

## User Scenarios

### US-1 — Single-slot rework converges after dropped async signals

On a harness with `max_concurrency = 1` and no competing work, the first merge attempt (`e1`) for
`worker.issue56` returns `ReworkSource`. The settlement wake is dropped, settlement-reminder
registration fails, and the merge actor restarts. The old `e1` lease is eventually released; the
upstream `e2` attempt may queue briefly (`QUEUED_SLOT` in the Run projection) but acquires the only
slot and completes the merge.

### US-2 — Cold torn snapshot self-heals on startup

The service boots from a persisted pre-upgrade snapshot where either a settled or a cancelled
ticket remains in the stale control in-flight/queue projection. There are zero reminders, zero new
enqueues, and zero worker re-reports. `RecoverActiveRuns` → `RunActor.Reconcile` →
`MergeActor.Recover` must repair the control projection, release the stale claim, and restore any
missing settled notification. A cancelled ticket must never emit a spurious result notification.

## Functional Requirements

- **FR-1** `MergeActor` exposes an idempotent `Recover` RPC that reads the single actor envelope and
  rebuilds the control queue, in-flight identity, claim/run projections, and dispatch phase from the
  authoritative domain state.
- **FR-2** For every terminal domain ticket still referenced by a stale control projection, `Recover`
  records its stale claim as a release obligation, arms the release-retry reminder, and drives the
  compensation sweep outside the turn lock.
- **FR-3** For every settled (completed, reworked, failed) terminal ticket that has no durable outbox
  row, `Recover` appends the missing `MERGE_TO_RUN` notification and flushes the outbox outside the
  turn lock. Cancelled tickets never produce a notification.
- **FR-4** `Recover` re-arms the slot-retry and acknowledgement-retry reminders needed by any queue,
  in-flight launch, pending release, or outbox row it finds, and wakes the corresponding self-turns.
- **FR-5** `RunActor` collects a recovery action for a merge node whenever reconcile sees at least
  one non-terminal merge track (`ENQUEUING`, `ENQUEUED`, `REWORK_ADVANCING`) and invokes
  `MergeController.Recover` outside the actor lock. `UNTRACKED`, `MERGED`, and `FAILED` tracks do not
  schedule recovery.
- **FR-6** `daprMergeController` and the shared `merge.ClientStub` expose the same `Recover` boundary,
  so embedded and Dapr hosts use one code path.

## Success Criteria

- **SC-1 (S2-1)** The full single-slot async-fault scenario releases the `e1` lease, lets `e2` pass
  through the queued-slot phase, and reaches a `COMPLETED` merge with no remaining active lease.
- **SC-2 (S2-9)** Both settled and cancelled torn snapshots recover with zero external events:
  stale control state is cleared, the release succeeds, the settled notification is delivered
  exactly once, and the cancelled variant delivers no notification.
- **SC-3** `go run ./cmd/hookspurity ./internal/actor/...`,
  `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --spec
  contracts/actors/registry_spec.go --compose contracts/actors/merge_registry_compose.go --check`,
  and `go run ./scripts/check-go-quality.go` pass.

## Constraints

- Zero changes to suspended Stage 7 Track A IM types (`082`–`093`) or
  `internal/third_party/wontonsched`.
- No new generated actor action is required: `Recover` is an idempotent facade over the existing
  persisted envelope, so the TLA+ model and `contracts/actors/merge_spec.go` remain unchanged.
- Recovery must never run a cross-actor call while holding the actor turn lock or the Run actor lock.

## Out of Scope

- Scheduler funnel dimension changes (Slice 1 / S1-1).
- Worker generation-ordering, launch-uncertainty, and orphan-lease reconciliation scenarios S2-2
  through S2-8; this slice only wires the explicit cold-recovery entry point and covers S2-1/S2-9.
