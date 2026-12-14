# Slice 202 Summary - `SupportedExecutors`, `ClosedClaims` and `ClaimLifecycleGC`

## Delivered

- First-class `SupportedExecutors` on registration and `Executor` on claims, with a
  hard `UnsupportedExecutor` placement dimension before resource accounting. A
  reused lease also fails closed after its worker withdraws the requested executor.
- `ClosedClaims` tombstones written by all three release paths (`ReleaseFreed`,
  `ReleaseReservation`, `ReleaseClosed`) and rejected before reuse, queueing or
  allocation. Tombstones are bounded by `ClosedClaimTTL` and collected on claim,
  sweep, reconcile and projection paths.
- `Policy.Normalized` enforces the strict blueprint bound
  `ClosedClaimTTL > MaxClaimLifetime + 2*MaxClockSkew + ClosedClaimSafetyMargin`.
  A sub-bound value, including the previously accepted `3m1s` under defaults, is
  clamped to a lifetime-derived safe TTL rather than the fixed 10m default.
- An immutable `ClaimIssuances` fence, shared by the pure domain and the
  hand-written actor, preserves first-issuance timing across release and tombstone
  collection. The fence records a durable `ReleasedAt` witness, so an early-closed
  key (`ReleaseClosed`) stays refused after its `ClosedClaims` tombstone is
  collected, and the admission path never stamps a fresh lifetime for it.
- Zero-`IssuedAt` requests (the pre-Slice-202 format, still used by some in-repo
  callers) remain supported through an explicitly marked legacy admission. The
  server stamps the timing once and sets `ClaimIssuanceFence.LegacyIssuedAt`;
  because a retransmission will again omit the timestamp, that witness is never
  time-pruned. An unchanged legacy request therefore stays rejected after both
  `ClosedClaimTTL` and `ClaimIssuanceRetention` have elapsed. The legacy
  first-admission ledger is separately bounded by `MaxLegacyIssuanceFences`
  (4,096): at saturation new zero-`IssuedAt` admissions are refused, but no
  witness is ever evicted. A release-only early-closure witness is permanent and
  intentionally outside that admission cap, because evicting it would reopen a
  post-collection regrant.
- Every live in-repo claim producer now stamps `IssuedAt` (production `NodeActor`,
  generated `MergeActor` effects, and the run after/trap dispatcher), so ordinary
  production traffic uses the prunable explicit-timestamp fence. The legacy
  `internal/actor/merge` actor is retained only for shared DTOs and is no longer
  constructed by `server_cmd`; the Stage-9 cutover wires `internal/actor/gen/merge`.
  That 4,096-entry cache likewise never evicts a still-relevant entry; at
  `MaxClaimIssuanceFences` a new first admission is refused with a retryable
  `saturated` reason, and only genuinely expired evidence is pruned by
  `ClaimIssuanceRetention`.
- A stale `LeaseID` can no longer tombstone a live `LeaseKey`; release-by-ID resolves
  the lease record's canonical key, and the generated control projection deletes its
  `ClaimHeld`/`ClaimWorker` rows on release instead of retaining an unbounded
  closure ledger. A first rejected request after restart writes nothing.
- `ReleaseSlotReq.Requeue` was removed. Every release, including an explicit
  `StartNode` rejection, writes the ordinary `ClosedClaims` tombstone. The legacy
  node persists `ClaimSeq`, keeps the epoch unchanged for an explicit rejection,
  and retries with a fresh `(run, node, epoch, ClaimSeq)` key; a delayed
  retransmission of the old key remains rejected.
- The hand-written `registry.NewProcessRegistryActor` entry point has the same
  closure, deadline, executor-reuse and fresh-`ClaimSeq` retry behavior as the
  generated actor.
- A `QUEUED_SLOT` node resumes the acquisition key it already persisted. A
  pre-Slice-202 key without the `/c<seq>` suffix is still matched, so an upgrade
  consumes its existing pending claim and drain reservation instead of creating
  a second key the old reservation would block forever.
- Node rollback is now obligation-preserving:
  - a transient state-read failure after the grant keeps the lease live and arms a
    slot retry, so the persisted sequence can reuse the same key idempotently;
  - a failed `RUNNING` save discards the staged `RUNNING` notification and persists
    the previous event list, so no start notice is published for a worker that
    never started;
  - the rollback durably advances `ClaimSeq` before releasing the granted key, and
    a release that still fails is retained in `PendingReleaseKeys` and retried by the
    `node-claim-release-retry` sweep instead of being dropped with its error.
- The generated `MergeActor` retargets a rejected ticket at a fresh deterministic
  acquisition key (`RetryClaimKey`) while the released key stays fenced, and its
  effects resolve the authoritative grant key for release. A ticket therefore
  still retries on a second worker after a launch rejection.
- Terminal merge rows retain the exact granted `LeaseKey` through settlement and
  cancellation. The compensation sweep resolves a stale control-projection key
  through the ticket's `/retry` history chain, so a ticket that succeeds or is
  cancelled after a launch rejection releases the lease it actually holds
  (QC-026).
- The generated `MergeActor` binds the first `IssuedAt` of each acquisition key
  in durable domain state (`BeginClaim`) before the `ClaimSlot` RPC leaves the
  actor. A dropped first RPC, reminder retry, or actor restart reuses that
  timestamp; only a rejection that mints a fresh `/retry` key starts a new
  issuance. The production `NodeActor` persists the same
  `ClaimIssuedForKey`/`ClaimIssuedAt` binding before its claim and reuses it
  across queued reminder retries and restarts (QC-029).
- Removed the unreferenced `tmp_sgtest/keymint/spec.go` scratch generator fixture;
  the delivered diff contains only declared Slice 202 registry/claim-lifecycle
  files.
- `ClaimLifecycleGC` models reachable tombstone collection with `ClosedOnce`,
  a durable `Released` witness, bounded evidence pressure (`EvictEvidence`), a
  permanent `Legacy` compatibility witness, and the invariants
  `Inv_GCNoRegrantAfterCollect`, `Inv_GCLongQueueSurvives`,
  `Inv_GCReleasedNeverLive`, `Inv_GCReleasedEvidenceSurvivesPressure` and
  `Inv_GCLegacyEvidenceNeverPruned`. Collection clears `ClosedAt` exactly as
  production retires the `ClosedClaims` entry, while the issuance fence survives;
  `MaxNow` extends past the whole retention window, so the model checks replay
  rejection after all prunable evidence is gone.

## QC Resolution

| Issue | Resolution |
| :--- | :--- |
| QC-001 GC model unreachable | Collection quantifies over `ClaimKeys` and is exercised: the re-run TLC explores 183,080 distinct states (19,303,036 generated) with the two `CollectClosed` branches at `488:62441` and `7571:121577`. Both are reachable and `Inv_GCNoRegrantAfterCollect` holds. |
| QC-002 Unbounded control ledger | `ClaimClosed` exists nowhere in `contracts/` or `nib/`. Closure lives only in the bounded domain ledger, release deletes the generated control rows, release-by-ID resolves the lease record's canonical key, and no empty key is persisted. Tests cover restart, release-by-lease and release-by-key. |
| QC-003 Zero-`IssuedAt` replay | Admission fixes the timing once and persists it in both the domain and hand-written actor. A zero-`IssuedAt` admission is marked `LegacyIssuedAt` and its witness is never time-pruned, so the unchanged request remains refused after tombstone collection and retention expiry; in-repo producers now send `IssuedAt`. Regressions: `TestZeroIssuedAtLegacyFenceSurvivesRetentionAndRejectsReplay`, `TestLegacyZeroIssuedAtReplayAfterRetentionIsRejected`, and `TestHandwrittenLegacyZeroIssuedAtReplayAfterRetentionIsRejected`. |
| QC-004 StartNode retry regression | Explicit rejection closes the old key, then the node retries with a fresh `ClaimSeq` and acquires the second worker. Unknown RPC failure stays a fenced closure. |
| QC-005 Stale release closes live lease | `ErrLeaseIDMismatch` fences the stale identifier before any tombstone; the live lease and charges remain. |
| QC-006 Expired stranger mutates state | `ClaimRejected` writes no control state, the deadline is validated before housekeeping, and the generated-actor test asserts an unchanged `SaveCount`, including on the first request after a restart. |
| QC-007 Executor snapshot aliasing | `State.Clone` and `Project` deep-copy `SupportedExecutors`. |
| QC-008 TTL margin | `Normalized` compares against `lifetime + 2*skew + margin` and clamps equality or below; below/equal/above and the reported `3m1s` case are covered. |
| QC-009 Hand-written partial protocol | Added closure, deadline, executor-reuse and fresh-sequence parity with entry-point regression tests. |
| QC-010 Formal skip reporting | Formal rows below distinguish executed Go assertions from container-skipped TLC tests. |
| QC-011 Stale comments | `DefaultPendingClaimTTL` documents reservation-only expiry with the queue entry retained, and the funnel comments and generated test comment say eight dimensions. |
| QC-012 Requeue bypass | `Requeue` is removed. Tests assert the old key is refused after release, an identical retransmission stays denied, `ClosedClaims` contains the old key, and a fresh `ClaimSeq` key acquires the second worker. |
| QC-013 Legacy queued key renamed | `dispatchPlan` carries the key derived once in `prepareDispatchPlan`; a persisted `QUEUED_SLOT` key is resumed (including the pre-Slice-202 `/e<N>` form), and `enterQueuedSlot` preserves it. The registry-domain regression proves `/c1` is drain-blocked while the original key consumes its reservation. |
| QC-014 Summary gate reporting | This table now attributes `gofmt`/`vet`/`nibboundary`/`golangci-lint`/`go test` to the aggregate script, runs `hookspurity` separately, and states that `--check-lock` skipped because the fingerprints matched. |
| QC-015 Rollback closes retry key | A failed `RUNNING` save persists `QUEUED_SLOT` with `ClaimSeq+1` before releasing the granted lease, then schedules the slot retry. The regression injects one save failure and verifies `/e1/c1` is released while `/e1/c2` acquires success. |
| QC-016 Rollback drops release obligation | A failed release after the rollback is retained in `PendingReleaseKeys` (three attempts) and retried by the `node-claim-release-retry` sweep; the test injects a `ReleaseSlot` error and observes the retained obligation. |
| QC-017 Rollback persists false RUNNING event | The rollback restores the pre-`RUNNING` `PendingEventAcks` snapshot before saving, so the committed state carries no notification for a worker `StartNode` never reached. |
| QC-018 Post-grant read failure closes retry key | `commitRunningClaim` keeps the live grant and arms a slot retry when `loadStateLocked` fails, so the recovered store reuses the same key instead of re-deriving a tombstoned one. |
| QC-019 Merge retries closed claim | `RequeuedAfterLaunchReject` retargets `Ticket.ClaimKey` at `RetryClaimKey` while keeping the granted key for release; effects claim the authoritative key. The generated `MergeActor` plus real generated `ProcessRegistryActor` test with two workers passes, and fails when the retry key is not changed. |
| QC-021 Stale funnel comment | The generated `scheduler_test.go` comment now says eight dimensions. |
| QC-022 Replay fence expires | `claimIssuanceRelevant` treats `LegacyIssuedAt` as permanently relevant, independent of `ClaimIssuanceRetention`; `MaxLegacyIssuanceFences` refuses new legacy admissions at saturation instead of evicting. `ClaimLifecycleGC` models the permanent `Legacy` witness, extends `MaxNow` past retention, and `Inv_GCLegacyEvidenceNeverPruned` holds over the full 183,080-state graph. Explicit-`IssuedAt` callers keep the prunable fence and are unaffected by legacy saturation (`TestLegacyFenceSaturationDoesNotBlockExplicitIssuedAt`). |
| QC-024 Stale issuance comments | `State.ClaimIssuances`, `ClaimIssuanceOrder`, and `ClaimSlotReq.IssuedAt` now describe retention pruning, saturation refusal, the permanent legacy witness, and why the order slice is diagnostic rather than an eviction policy. |
| QC-025 Untracked scratch fixture | `tmp_sgtest/keymint/spec.go` is deleted; it was unreferenced and outside the Slice 202 scope. The delivered diff contains only declared Slice 202 files. |
| QC-026 Merge retry settlement leaks lease | `Settled` and `Cancelled` keep the exact granted `LeaseKey` on the terminal history row, and `releaseKey` resolves a pinned base key through its `/retry...` history chain. `TestGeneratedMergeActor_RealRegistryRetrySettlementReleasesLease` and `TestGeneratedMergeActor_RealRegistryRetryCancellationReleasesLease` drive the real generated `MergeActor` plus `ProcessRegistryActor` through rejection, retry, termination and release sweep, then assert every `ActiveSlots == 0` and no leases remain. |
| QC-027 Legacy closure ledger limit scope | `MaxLegacyIssuanceFences` is documented as bounding zero-`IssuedAt` first admissions only. A release-only early closure records a permanent legacy witness because it has no explicit timestamp; evicting it would reopen a post-collection regrant. Both `closeClaim` implementations and the constant now state that the release-only witness is intentionally outside the admission cap. |
| QC-028 Model retention description | `ClaimLifecycleGC` conservatively retains every released fence (`OnEvictEvidence` prunes only unreleased explicit evidence). Production instead prunes a released non-legacy fence after `ClaimIssuanceRetention`; a stale explicit-`IssuedAt` replay is still refused by its old deadline, so the abstraction is safe rather than identical. Permanent legacy witnesses correspond to the zero-`IssuedAt` path. |
| QC-029 Explicit retry restamps issuance | `BeginClaim` runs before `ClaimSlot` and persists the first `IssuedAt` per acquisition key; `RequeuedAfterLaunchReject` clears it only when it mints the fresh `/retry` key. `TestGeneratedMergeActor_RetryReusesFirstIssuanceAfterDroppedClaim` drops the first RPC, advances past `MaxClaimLifetime + MaxClockSkew`, and asserts the retry keeps the same key and timestamp while a fresh key is still admissible. `TestNodeActor_QueuedClaimRetryReusesFirstIssuance` proves the production node persists the same binding across an actor restart and clock jump. |
| QC-030 ProcessRegistry proof label | The proof table now identifies `ProcessRegistry` as changed by Slice 202 with a refreshed locked fingerprint, separate from the preserved 85,140-state result. A direct pinned-jar run reproduced 85,140 distinct states with no error. |

## Verification Evidence

| Gate | Result |
| :--- | :--- |
| `go test ./nib/actor/registry/... ./nib/actor/gen/registry/... ./internal/legacy/node/... ./internal/actor/gen/merge/... ./internal/actor/merge/... ./internal/actor/run/... -count=1` | PASS |
| `go test ./internal/actor/gen/merge -run 'TestGeneratedMergeActor_(RealRegistryRetrySettlementReleasesLease|RealRegistryRetryCancellationReleasesLease|RetryReusesFirstIssuanceAfterDroppedClaim)' -count=1 -v` | PASS (3/3); real generated `MergeActor` + `ProcessRegistryActor`, no skips |
| `go test ./internal/legacy/node -run 'TestNodeActor_(QueuedClaimRetryReusesFirstIssuance|QueuedSlotReminderRetryAndExplicitPersistence)' -count=1 -v` | PASS (2/2); actor-restart and clock-jump issuance reuse |
| `go run ./scripts/check-go-quality.go` | PASS (exit 0). The script runs `gofmt`, `go vet ./...`, `go run ./cmd/nibboundary ./nib/...`, `golangci-lint run -c .golangci.yml` (hard gates) and `go test ./... -count=1`; it does **not** run `hookspurity`. |
| `go run ./cmd/hookspurity ./nib/...` | 0 issues (run separately; not part of the aggregate script) |
| `go run ./cmd/sofa-spec-gen --verify --check-lock` | `check-lock: 5 model(s) match`; each model reports `SKIP (proofs.lock.json fingerprint matched)`; `0 model(s) verified, 5 skipped`. The skip reason is the matched fingerprint, not a missing container runtime. |
| `go test -tags=formal -c ./internal/specgen` | COMPILES |
| `go test -tags=formal -c ./internal/actor/gen/{registry,merge}` | COMPILES |
| `go test -tags=formal ./internal/specgen/... -run TestFormal` | 13 formal rows SKIP: no container runtime in this sandbox |
| `go test -tags=formal ./internal/actor/gen/{registry,merge} -run TestFormal` | 4 Go generation/ledger rows PASS; 3 TLC rows SKIP: no container runtime |
| `bash scripts/verify-tla.sh` | exit 1: `ERROR: neither podman nor docker is available on PATH`; host-side pinned-jar runs below are separate |

TLC was executed directly with the pinned jar
(`tools/tla/tla2tools.jar`, sha256 `d532ba31...f352da5`), Temurin 21, with
`-Xmx4g -XX:+UseParallelGC -workers 4 -lncheck final -metadir <tmp> -deadlock`,
mirroring the runner arguments. The QC-029 `BeginClaim` call did not change the
emitted TLA text: `--check-lock` reports every fingerprint matching. The models
changed earlier in Slice 202 and the two models touched by the merge contract
were re-run host-side:

| Model | Distinct states | Result |
| :--- | ---: | :--- |
| `ClaimLifecycleGC` | 183,080 | Slice-202-changed; host run from QC round 6 (19,303,036 generated, depth 11); `CollectClosed` `488:62441` / `7571:121577`; `EvictEvidence` `18:2622` / `3781:417229`; current fingerprint still matches |
| `ProcessRegistry` | 85,140 | changed by Slice 202 (locked fingerprint refreshed); current direct run no error, 3,940,609 generated, depth 14 |
| `MergeRegistryCluster` | 546 | re-run this round after the merge changes; no error, 1,606 generated, depth 22 |
| `Merge` | 86,952 | re-run this round after the merge changes; no error, 2,229,385 generated, depth 21 |
| `Publication` | 1,161,057 | untouched by Slice 202; fingerprint matched |

`verification/tla/generated/proofs.lock.json` records the refreshed
`ProcessRegistry` fingerprint, the fresh `ClaimLifecycleGC` hash
(`7155c521faee8837412dc3762c98f6e6061d52069cbb4592150f0d9e76ddb6a9`)
and 183,080 distinct states. All five current model fingerprints match; this
round required no lock rewrite.

## Environment Caveat

This Podman sandbox has no `podman` or `docker`, so the containerised
`eclipse-temurin:21-jre-alpine` runner cannot start. `scripts/verify-tla.sh`
exits with `ERROR: neither podman nor docker is available on PATH`. Every
`//go:build formal` package was compiled, but the container-backed TLC rows are
**SKIPPED**: the 13 `internal/specgen` formal rows and the 3 generated-actor TLC
rows did not execute inside a container. The four executed Go
generation/ledger rows in `internal/actor/gen/{registry,merge}` passed. The
affected models were instead executed host-side with the same pinned jar
(above), which is separate from the aggregate quality gate. Host-side container
re-verification remains the only environment-dependent follow-up.

## Deferred by Design

- Real executor sub-process handshake population belongs to Slice 209.
- Phase F pure-resource scheduling and billing floors belong to Slice 210.
- Executor capability remains a pure Go placement predicate; the TLA models prove
  the closure/GC protocol rather than resourcing.
