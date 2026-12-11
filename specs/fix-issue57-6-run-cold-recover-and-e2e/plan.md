# Implementation Plan — Issue #57 Slice 2e

## Phase 1 — Failing acceptance tests (Red)

1. Add controllable merge test seams:
   - a relay publisher that records but drops wakes;
   - a reminder scheduler that can fail the next registration while remembering what was armed.
2. Add `TestIssue57S21SingleSlotReworkConvergesAfterFaults`:
   - drive `e1` on a one-slot registry, fail its settlement reminder, restart the actor, run
     `Recover`, enqueue `e2`, and assert `e1` released → `e2` queued → `e2` completes.
3. Add `TestIssue57S29ColdTornSnapshotRecovers` with settled and cancelled table cases:
   - seed an envelope whose domain is terminal but whose control still names the ticket in flight;
   - boot with no reminders, run `Recover`, and assert the release plus exactly one settled notice or
     zero cancelled notices.
4. Add a Run-level test proving `RecoverActiveRuns` → `RunActor` calls `MergeController.Recover` for
   non-terminal tracks while terminal tracks are ignored.
5. Run the new tests and confirm they fail because `Recover` and the Run wiring do not exist.

## Phase 2 — Minimal implementation (Green)

1. Add shared `RecoverReq`/`RecoverResp` DTOs and the `ClientStub.Recover` boundary.
2. Implement `gen/merge.(*MergeActor).Recover`:
   - load the envelope under `turnMu`;
   - rebuild control from the domain;
   - detect terminal history rows still referenced by stale control;
   - add missing release obligations and settled notifications, preserving cancelled silence;
   - save atomically, then arm reminders, sweep releases, and flush the outbox outside the lock.
3. Add the domain `NoticeFor` helper that prefers retained notices and reconstructs a notice from a
   terminal history row when a pre-upgrade snapshot lost the notice ring.
4. Extend `run.MergeController`, `daprMergeController`, and the test fake with `Recover`.
5. Collect `mergeRecoveries` in `reconcileMergeNodeLocked` for non-terminal tracks and execute them
   after `Reconcile` releases the Run actor lock.

## Phase 3 — Refactor and verify

1. De-duplicate recovery actions per merge node per reconcile pass.
2. Keep all recovery effects best-effort from the Run actor's perspective: a transient merge-side
   failure must be logged and retried by the next reconcile/reminder, not fail the Run.
3. Run:
   - `go test ./internal/actor/gen/merge ./internal/actor/run -run 'Issue57|MergeActorRecover|RecoverActiveRuns' -count=1`
   - `go run ./cmd/hookspurity ./internal/actor/...`
   - `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --spec contracts/actors/registry_spec.go --compose contracts/actors/merge_registry_compose.go --check`
   - `go run ./scripts/check-go-quality.go`

## Design Notes

- `Recover` is deliberately a hand-written facade: the generated state machine already owns the
  atomic envelope and all normal transitions. Recovery only repairs persisted projections, so adding
  it to the TLA+ model would enlarge the model without changing any legal transition.
- The domain is authoritative for terminal outcomes. The stale control projection is evidence of
  what claim may still be leased and which notification may still be owed.
- `PendingReleases` is a durable obligation: recovery may add to it, never clear it without a
  confirmed `ReleaseClaim` result.
