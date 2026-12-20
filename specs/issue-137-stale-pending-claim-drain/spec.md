# Issue #137 — Stale PendingClaim after pause/resume

## Problem

A `TaskActor` in `QUEUED` or `QUEUED_SLOT` can have a `PendingClaim` queued in
`ProcessRegistryActor` while `lease_held == false`. Pausing or cancelling the
task transitions it to `PAUSED`/`CANCELED` without removing that pending claim.
After resume under a newer generation, the registry can retain the old
generation's pending claim at the head of the pending queue. That zombie claim
keeps acquiring an `ActiveDrain` reservation, permanently locking a slot and
starving other tasks (`last_rejections.active_drain > 0`).

## Required behavior

1. **TaskActor pending-claim tracking**
   - Track pending slot claims before a lease is bound.
   - Pausing, cancelling, or aborting a task while its claim is queued must
     enqueue a `ReleaseSlot`/release request for that claim key so the registry
     removes it and clears any matching `ActiveDrain`.

2. **ProcessRegistryActor superseding**
   - A `ClaimSlot` for the same non-empty `(run_id, node_addr)` with a newer
     `LeaseKey` (higher generation) evicts any older pending claim for that
     task/node.
   - If `ActiveDrain` pointed at the evicted claim, clear it.
   - `ReleaseSlot` removes a matching pending claim and clears matching
     `ActiveDrain` even when no active lease was held.
   - A claim that fits available capacity on a healthy worker is never left in
     `ActiveDrain`; a superseded/zombie claim cannot starve free slots.

3. **Formal verification**
   - Extend the Task / ProcessRegistry / TaskRegistryCluster TLA+ models to
     cover queued-claim pause/release and same-`(run_id, node_addr)` generation
     superseding.
   - Regenerate generated Go/TLA+ artifacts through `sofa-spec-gen` and verify
     with containerized TLC, updating `proofs.lock.json` only through the
     runner (never `--force`).

## Acceptance scenario

With `max_concurrency = 4`: `s025` `g3` is queued, then paused and resumed as
`g4` and granted a slot. The `g3` pending claim must be evicted, `ActiveDrain`
must be nil, and all four slots must be usable by `s023` and `issue_136`.
