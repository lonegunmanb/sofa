# Feature Specification - Slice 202: `SupportedExecutors`, `ClosedClaims` and `ClaimLifecycleGC`

## Summary

Stage 13 phase D hardens the standalone `nib` scheduler's `ProcessRegistryActor`
against two classes of claim-lifecycle faults:

1. **Capability-blind placement.** A worker that cannot run the executor a claim
   names could still absorb the claim and only fail later. Slice 202 adds a
   first-class `SupportedExecutors` capability set to registration and process
   records, an `Executor` requirement to claim requests, and a dedicated
   `UnsupportedExecutor` rejection dimension that runs before any resource
   accounting.
2. **Orphan leases from reordered or replayed claims.** A `Claim(ClaimKey)` that
   arrives after its matching release, or a retransmission that arrives after a
   normal release, could previously allocate a fresh lease. Slice 202 introduces
   a monotonic `ClosedClaims` tombstone written by all three release paths,
   fixes `IssuedAt`/`ClaimDeadline` at first admission only, guarantees that a
   legally queued claim never expires while waiting for capacity, and collects
   tombstones only after `ClosedClaimTTL > MaxClaimLifetime + 2*MaxClockSkew +
   SafetyMargin`.

A second formal layer, `ClaimLifecycleGC`, proves the bounded-collection safety
property that the clock-free `ProcessRegistry` model cannot express.

## Goals

- Add normalized, sorted, deduplicated `SupportedExecutors []string` to
  `RegisterProcessReq`, `ProcessRecord` and the placement predicate.
- Add `Executor` to `ClaimSlotReq` and `PendingClaim`; reject a worker that does
  not advertise it in the `UnsupportedExecutor` funnel before taints,
  constraints, CPU/memory and devices.
- Implement the three-path closure protocol: `ReleaseFreed`,
  `ReleaseReservation` and `ReleaseClosed` all persist
  `ClosedClaims[ClaimKey] = now`.
- Reject every claim that hits a live `ClosedClaims` tombstone with zero
  resource allocation, including replays of a normally released claim.
- Fix `ClaimIssuedAt`/`ClaimDeadline` when a previously unknown claim key is
  first admitted; never extend them on retry and never re-check the deadline for
  a claim already in `PendingQueue`.
- Collect tombstones only after the safety TTL, at which point every authorised
  retransmission is already past its own deadline and is rejected by the
  first-admission gate.
- Add `contracts/actors/claim_gc_spec.go` and regenerate the actor/TLA artifacts
  through `sofa-spec-gen` only; never hand-edit `nib/actor/gen/registry`.

## Non-Goals

- No real executor handshake population. Wiring the handshake result into
  `RegisterProcessReq.SupportedExecutors` belongs to Slice 209; this slice ships
  the normalized plumbing and placement semantics.
- No phase F pure-resource 256-slot scheduling, minimum billing floor or
  property-test rework (Slice 210).
- No `TaskActor`/`AckTaskTerminal` protocol implementation (Slice 203) and no
  `nib/client`, CLI or UI changes.
- No changes to other Actors, `wontonsched`, or the legacy `internal/actor/**`
  registry packages beyond shared DTO plumbing.
- No hand edits under `nib/actor/gen/registry/**`; all generated files come from
  `go run ./cmd/sofa-spec-gen`.

## User Stories

### US1 - Executor capability is a hard placement dimension

As an operator running heterogeneous workers, a claim that names an executor is
only placed on a worker that advertised it.

Acceptance:
- Registration trims, drops empty, deduplicates and sorts `SupportedExecutors`.
- An empty claim `Executor` matches every worker; a non-empty requirement must
  be present in `ProcessRecord.SupportedExecutors`.
- A worker without the executor increments
  `PlacementRejections.UnsupportedExecutor` and never reaches CPU, memory or
  device accounting.
- Reusing an existing lease fails closed when the worker no longer advertises the
  requested executor, without releasing or transferring the running lease.
- `PlacementRejections.Summary()` reports `unsupported_executor=N` between
  `host_disabled` and `tainted`.

### US2 - All three release paths close the claim key

As a task actor, once `ReleaseSlot` returns successfully I can clear my pending
release obligation because the registry has durably tombstoned the key.

Acceptance:
- Normal lease release (`ReleaseFreed`) writes `ClosedClaims[ClaimKey]`.
- Queued cancellation (`ReleaseReservation`) removes the queue entry, clears the
  drain reservation and writes `ClosedClaims[ClaimKey]`.
- Early closure with neither a live lease nor a queue entry (`ReleaseClosed`)
  writes `ClosedClaims[ClaimKey]`.
- A release that carries a stale `LeaseID` but names a still-queued `LeaseKey`
  cancels the queue entry and tombstones the key instead of leaving an
  unreachable queue record behind.
- Any later `Claim(ClaimKey)` that hits the tombstone is rejected with no lease,
  no queue entry and no resource deduction.
- An explicit `StartNode` rejection closes the rejected acquisition and the
  node's legitimate retry uses a fresh `ClaimKey` with `ClaimSeq+1`; a delayed
  retransmission of the old key remains rejected.

### US3 - RPC deadline never kills a legitimately queued claim

As a task waiting for GPU capacity, I keep my FIFO position no matter how long
the cluster stays full.

Acceptance:
- `IssuedAt`/`ClaimDeadline` are fixed only when a previously unknown
  `ClaimKey` is first admitted; retries never extend them.
- Once a claim is present in `PendingQueue`, the deadline is not re-checked and
  age-based pruning does not remove it.
- A grant from the queue preserves the original `ClaimIssuedAt` and
  `ClaimDeadline`.
- An unknown claim whose deadline plus clock skew has already passed is rejected
  without state changes, and an `IssuedAt` beyond the clock-skew window is
  rejected.
- No-queue probes (`NoQueue`) still never queue or reserve anything.

### US4 - Bounded tombstone collection is formally safe

As a formal-verification author, I can machine-check that collecting an expired
`ClosedClaims` entry cannot make a late or replayed claim grantable.

Acceptance:
- `contracts/actors/claim_gc_spec.go` defines the TLA-only `ClaimLifecycleGC`
  model with explicit logical clock, admission, grant, release and collection
  actions.
- The model proves `Inv_GCNoOverlap`, `Inv_GCAdmittedWithinDeadline`,
  `Inv_GCRejectedNeverLeased`, `Inv_GCTombstoneAlwaysIssued`,
  `Inv_GCNoRegrantAfterCollect` and `Inv_GCLongQueueSurvives`, with both
  collection branches reachable. Collection clears the tombstone timestamp while
  retaining the bounded first-issuance fence.
- `contracts/actors/registry_spec.go` models `ReleaseClosed` without a second
  persisted tombstone ledger; the domain's bounded `ClosedClaims` map remains the
  single closure fence.
- `ProcessRegistry`, `MergeRegistryCluster` and `ClaimLifecycleGC` pass a real
  TLC run and are stamped into `verification/tla/generated/proofs.lock.json`.

## Functional Requirements

- FR-001: `RegisterProcessReq` and `ProcessRecord` carry
  `SupportedExecutors []string` (`json:"supported_executors,omitempty"`).
- FR-002: `Register` normalizes executors by trimming, dropping blanks,
  sorting and compacting; the same normalization is applied by the legacy
  registry path for parity.
- FR-003: `ClaimSlotReq` carries `Executor string` and `IssuedAt time.Time`;
  `PendingClaim` persists `Executor`, `IssuedAt` and `Deadline`; `SlotLease`
  persists `ClaimIssuedAt` and `ClaimDeadline`.
- FR-004: Placement rejects an unsupported executor in a dedicated
  `UnsupportedExecutor` counter before taints, constraints and resources.
- FR-005: `Claim` prunes expired tombstones, then rejects any key present in
  `ClosedClaims` before lease reuse, queueing or allocation.
- FR-006: First admission uses `IssuedAt` when supplied, otherwise `now`; it
  rejects `IssuedAt > now + MaxClockSkew` and `now > IssuedAt + MaxClaimLifetime
  + MaxClockSkew`. A queued claim bypasses both checks. The immutable
  `ClaimIssuances` fence preserves the original timing after release and
  tombstone collection. A zero-`IssuedAt` request from the pre-Slice-202 format
  is accepted as an explicitly marked compatibility admission whose witness is
  retained permanently in a separately bounded legacy ledger; it can therefore
  never be reissued after its tombstone or ordinary fence is collected.
- FR-007: `Release` writes the tombstone on `ReleaseFreed`,
  `ReleaseReservation` and `ReleaseClosed`; a stale `LeaseID` cannot orphan a
  queued key.
- FR-008: `Policy` exposes `MaxClaimLifetime` (default 2m), `MaxClockSkew`
  (default 30s) and `ClosedClaimTTL` (default 10m); `Normalized` enforces the
  strict bound `ClosedClaimTTL > MaxClaimLifetime + 2*MaxClockSkew +
  ClosedClaimSafetyMargin`, clamping a smaller configured value to a safe
  lifetime-derived TTL.
- FR-009: `ClosedClaims` is pruned by TTL from `Claim`, `Sweep`, `Reconcile`
  and `Project`; queued claims are never pruned by age.
- FR-010: `contracts/actors/registry_spec.go` models `ReleaseClosed` without a
  duplicate persisted tombstone map; release-by-ID resolves the lease record's
  canonical key and no empty control key is written.
  `contracts/actors/claim_gc_spec.go` models the time-bounded collector. All
  generated artifacts are produced by `sofa-spec-gen`.
- FR-011: The hand-written `registry.NewProcessRegistryActor` entry point shares
  the closure, deadline, executor-reuse and fresh-`ClaimSeq` retry behavior of
  the generated actor.
- FR-012: An explicit `StartNode` rejection closes the rejected acquisition
  through the ordinary release path. The legacy node persists `ClaimSeq`,
  increments it for the retry, and builds the next key from
  `(run, node, epoch, ClaimSeq)`; an unknown RPC outcome remains a fenced
  closure.

## Success Criteria

- `go test ./nib/actor/registry/... ./nib/actor/gen/registry/... -count=1`
  passes, including the three-path closure, replay, long-queue, TTL-GC,
  fresh-sequence retry and executor-funnel tests.
- `go run ./cmd/hookspurity ./nib/...` reports zero issues.
- `go run ./cmd/nibboundary ./nib/...` is clean.
- TLC passes `ProcessRegistry`, `MergeRegistryCluster` and `ClaimLifecycleGC`
  (and the unchanged `Merge`/`Publication` models); the fresh artifact hashes
  and distinct-state counts are committed in `proofs.lock.json`.
- `go run ./scripts/check-go-quality.go` passes end to end, including gofmt,
  `go vet`, `golangci-lint` (`funlen <= 80`, `gocognit <= 30`, `errorlint`,
  `nilerr`, `noctx`, `bodyclose`, `durationcheck`, `nolintlint`), `nibboundary`
  and `go test ./... -count=1`.
- No task backdoor, no `//nolint` complexity bypass and no hand-edited generated
  actor file.

## Files

| Operation | Path |
| :---: | :--- |
| Modify | `nib/actor/registry/types.go` |
| Modify | `nib/actor/registry/domain/state.go` |
| Modify | `nib/actor/registry/domain/logic.go` |
| Modify | `nib/actor/registry/domain/scheduler.go` |
| Modify | `nib/actor/registry/actor.go`, `nib/actor/registry/scheduler.go` |
| Modify | `contracts/actors/registry_spec.go` |
| Create | `contracts/actors/claim_gc_spec.go` |
| Regenerate | `nib/actor/gen/registry/*`, `verification/tla/generated/*` |
| Create | `nib/actor/registry/domain/claim_closure_test.go` |
| Create | `nib/actor/gen/registry/claim_closure_test.go` |
| Create | `specs/202-registry-supported-executors-closed-claims-and-claim-gc/*` |
