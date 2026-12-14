# Tasks - Slice 202

All tasks are complete and ticked. Each implementation task is preceded by the
test that drove it.

## Phase 1 - Red tests

- [x] T001 Add failing domain tests for `ReleaseFreed`, `ReleaseReservation`
      and `ReleaseClosed` tombstone writes plus replay rejection.
- [x] T002 Add a failing domain test proving a queued claim survives far past
      `MaxClaimLifetime`, keeps its `IssuedAt`, and is granted when capacity
      frees up with the original `ClaimIssuedAt`/`ClaimDeadline`.
- [x] T003 Add failing tests for a stranger past `ClaimDeadline`, an `IssuedAt`
      beyond the clock-skew window, and TTL collection followed by a late
      claim.
- [x] T004 Add failing tests for `SupportedExecutors` normalization and the
      `UnsupportedExecutor` funnel ordering/summary.
- [x] T005 Add failing generated-actor tests for tombstone persistence across
      restart and a long-queued claim surviving a restart.

## Phase 2 - DTO and domain state

- [x] T006 Add `MaxClaimLifetime`, `MaxClockSkew`, `ClosedClaimSafetyMargin`,
      `ClosedClaimTTL` and default aliases.
- [x] T007 Add `SupportedExecutors` to `RegisterProcessReq`/`ProcessRecord`,
      `Executor`/`IssuedAt` to `ClaimSlotReq`, `ClaimIssuedAt`/`ClaimDeadline`
      to `SlotLease`, and `Executor`/`IssuedAt`/`Deadline` to `PendingClaim`.
- [x] T008 Add `PlacementRejections.UnsupportedExecutor` and include it in
      `Summary()` between `host_disabled` and `tainted`.
- [x] T009 Add `State.ClosedClaims` plus `ReleaseClosed` and wire both through
      `NewState`, `Clone` and `ensureMaps`.

## Phase 3 - Admission and placement

- [x] T010 Normalize `SupportedExecutors` on `Register` (trim, drop blanks,
      sort, dedupe) and mirror the normalization in the legacy registry path.
- [x] T011 Add `supportsExecutor` to the candidate funnel before taints and
      resource accounting, and fail closed when reusing a lease whose worker no
      longer advertises the executor.
- [x] T012 Implement `firstAdmissionTiming`: fix `IssuedAt`/`ClaimDeadline` once,
      reject late strangers and future `IssuedAt`, and bypass the deadline for a
      key already in `PendingQueue`.
- [x] T013 Persist executor and first-admission timing through
      `grantDomainClaim`, `queueDomainClaim` and `upsertPendingClaim`; never
      overwrite an existing `IssuedAt`/`Deadline`.

## Phase 4 - Three-path closure and bounded GC

- [x] T014 Write `ClosedClaims[key] = now` from `ReleaseFreed`,
      `ReleaseReservation` and `ReleaseClosed`.
- [x] T015 Reject any `Claim` that hits a live tombstone before reuse or
      allocation, and prune tombstones from `Claim`, `Sweep`, `Reconcile` and
      `Project`.
- [x] T016 Remove age-based `PendingQueue` pruning; keep only drain-reservation
      revalidation so long GPU waits are never killed.
- [x] T017 Cancel a still-queued key even when `ReleaseSlot` carries a stale
      `LeaseID`, so a tombstoned key can never stay in the queue forever.

## Phase 5 - Contracts and code generation

- [x] T018 Add `ReleaseClosed` to `contracts/actors/registry_spec.go` without a
      second persisted tombstone ledger. The runtime closure fence remains the
      bounded `domain.ClosedClaims` ledger, shared with the generated control
      projection on the lease's canonical key.
- [x] T019 Create the TLA-only `contracts/actors/claim_gc_spec.go`
      (`ClaimLifecycleGC`) with clock, admission, grant, release, collection and
      the four GC invariants.
- [x] T020 Regenerate `nib/actor/gen/registry/**` with
      `go run ./cmd/sofa-spec-gen --spec contracts/actors/registry_spec.go --go-out nib/actor/gen/registry`.
- [x] T021 Regenerate all TLA models with `sofa-spec-gen`; do not hand-edit any
      `nib/actor/gen/registry` file.

## Phase 6 - Formal verification

- [x] T022 Run TLC for `ClaimLifecycleGC` (183,080 distinct states, pass). The
      extended model covers early close and bounded evidence pressure: the
      collected branch executes `52:1528`, the now state-recording skipped branch
      `1133:9876`, evidence pruning `8:312`, and evidence retention
      `160:20533` (QC round 5).
- [x] T023 Run TLC for `ProcessRegistry` (85,140 distinct states, pass).
- [x] T024 Run TLC for `MergeRegistryCluster` (546 distinct states, pass).
- [x] T025 Run TLC for `Merge` (86,952 distinct states, pass).
- [x] T026 Re-run TLC for `Publication` and refresh `proofs.lock.json` with the
      real artifact SHA-256 values and distinct-state counts.
- [x] T027 Record that `scripts/verify-tla.sh` cannot launch a container in this
      sandbox; the same TLC command was executed against the pinned jar with a
      host-side Temurin 21 JRE instead.

## Phase 7 - Quality gates and delivery

- [x] T028 Run `go test ./nib/actor/registry/... ./nib/actor/gen/registry/... -count=1`.
- [x] T029 Run `go run ./cmd/hookspurity ./nib/...` and confirm zero issues.
- [x] T030 Run `golangci-lint run -c .golangci.yml ./nib/actor/registry/... ./nib/actor/gen/registry/...`.
- [x] T031 Run `go run ./scripts/check-go-quality.go` to completion.
- [x] T032 Write `/.sofa/artifacts/summary.md` and this slice's `summary.md`
      with the verification evidence and the TLC runtime caveat.

## Phase 8 - QC rework

- [x] T033 Add the bounded immutable `ClaimIssuances` fence to the domain and
      hand-written registry state so a zero-`IssuedAt` replay after tombstone
      collection is still rejected.
- [x] T034 Make tombstone collection reachable in `ClaimLifecycleGC`; model
      `ClosedOnce`, first-issuance timing, no re-grant after collection and
      long-queue survival, clear `ClosedAt` on collection, then refresh the
      proof ledger and fingerprint.
- [x] T035 Route release-by-ID through the lease record's canonical key and
      never persist an empty control key.
- [x] T036 Preserve explicit `StartNode` rejection as a retryable fresh
      `ClaimSeq` acquisition in the legacy node flow while keeping unknown RPC
      outcomes fenced as closures.
- [x] T037 Add handwritten-registry parity tests for closure replay, expired
      strangers, executor withdrawal, stale lease IDs and fresh-sequence retry.
- [x] T038 Remove the `ReleaseSlotReq.Requeue` bypass: every release writes the
      `ClosedClaims` tombstone, and old-key retransmissions stay rejected after
      the explicit-`StartNode` retry moves to a new `ClaimSeq`.
- [x] T039 Resume a persisted pre-Slice-202 `QUEUED_SLOT` key instead of
      renaming it to `/c1`, so the upgraded node consumes its own pending claim
      and drain reservation. Covered by a node restart test and a registry
      domain test proving the renamed key is drain-blocked while the original
      key places.
- [x] T040 Durably advance `ClaimSeq` when a granted slot cannot be persisted as
      `RUNNING`, then close the retired key; only keep the lease live when the
      retirement write itself fails. Covered by a single injected save failure
      followed by a successful fresh-sequence retry.

## Phase 9 - QC round 5 lifecycle, retry and documentation

- [x] T041 Add a durable `ReleasedAt` release witness to `ClaimIssuanceFence`;
      an early-closed key stays refused after its `ClosedClaims` tombstone is
      collected, and the `ClaimLifecycleGC` model carries the matching
      `Released` flag plus `Inv_GCReleasedNeverLive`.
- [x] T042 Make the bounded issuance cache never evict a still-relevant fence:
      at `MaxClaimIssuanceFences` a new first admission is refused with a
      retryable `saturated` reason, so a previously granted key cannot be
      evicted by 4,096 newer claims and re-granted. Modelled by
      `EvictEvidence` and `Inv_GCReleasedEvidenceSurvivesPressure`.
- [x] T043 Cover both QC round-5 lifecycle cases in the formal model and refresh
      `ClaimLifecycleGC.tla`/`.cfg`/`proofs.lock.json` (183,080 distinct states,
      no error, both `CollectClosed` and `EvictEvidence` branches exercised).
- [x] T044 Keep the generated control projection free of surviving closure rows
      (release deletes `ClaimHeld`/`ClaimWorker` via `actorspec.MapDelete`) and
      make the first rejected request after restart a no-save rejection.
- [x] T045 Keep a retired claim's release obligation durable through a transient
      `ReleaseSlot` failure (`node-claim-release-retry`), and make rollback
      restore the pre-RUNNING event list so no RUNNING notice is persisted for a
      worker that never started (QC-016/QC-017).
- [x] T046 Keep a post-grant state-read failure idempotent: the granted lease
      stays live and the slot retry reuses it instead of tombstoning the key the
      persisted sequence still derives (QC-018).
- [x] T047 Retarget a generated `MergeActor` ticket at a fresh acquisition key
      on a launch rejection, with effects resolving the authoritative grant key
      for release; verified against the real generated `ProcessRegistryActor`
      with two workers (QC-019).
- [x] T048 Fix QC-021: the generated registry funnel test comment now describes
      the eight-dimension funnel.

## Phase 10 - QC round 6 zero-IssuedAt retention and scope cleanup

- [x] T049 Mark zero-`IssuedAt` compatibility admissions in
      `ClaimIssuanceFence.LegacyIssuedAt`, retain their release witness past
      `ClaimIssuanceRetention`, and cap them separately from the prunable
      explicit-timestamp cache. Saturation of the legacy ledger refuses only new
      zero-`IssuedAt` admissions; upgraded callers continue to place normally.
- [x] T050 Update the legacy node, legacy `MergeActor`, generated `MergeActor`
      effects, and run after/trap dispatchers to stamp `IssuedAt` on every claim
      request, so production traffic uses the normal prunable fence.
- [x] T051 Add post-retention zero-`IssuedAt` replay regressions for the pure
      domain, generated registry, and hand-written registry; the unchanged
      request remains rejected after both `ClosedClaimTTL` and
      `ClaimIssuanceRetention` have elapsed.
- [x] T052 Extend `ClaimLifecycleGC` beyond the retention window with a permanent
      `Legacy` witness and `Inv_GCLegacyEvidenceNeverPruned`; regenerate the TLA
      artifacts and lock 183,080 TLC-distinct states.
- [x] T053 Remove the unreferenced `tmp_sgtest/keymint/spec.go` scratch fixture;
      Slice 202 now contains only declared registry/claim-lifecycle files.

## Phase 11 - QC round 7 merge settlement and first-issuance parity

- [x] T054 QC-026: keep the exact granted `LeaseKey` on terminal merge
      history rows, resolve a stale control-projection release key through the
      ticket's `/retry` history chain, and assert against the real generated
      `MergeActor` + `ProcessRegistryActor` that both successful settlement and
      cancellation leave zero active slots and zero leases.
- [x] T055 QC-029: add `BeginClaim` so the generated `MergeActor` persists the
      first `IssuedAt` of each acquisition key before the `ClaimSlot` RPC leaves
      the actor, reuse it for retries/restarts, clear it only when a rejection
      mints a fresh `/retry` key, and cover a dropped first RPC plus a clock jump
      past the registry deadline. Persist `ClaimIssuedForKey`/`ClaimIssuedAt` in
      the production `NodeActor` before `ClaimSlot`, with a restart + clock-jump
      regression.
- [x] T056 Clarify the legacy release-only witness bound (QC-027), distinguish
      the proof's conservative released-evidence retention from the prunable
      explicit-timestamp Go cache (QC-028), and label `ProcessRegistry` as a
      Slice-202-changed model whose locked fingerprint was refreshed (QC-030).

