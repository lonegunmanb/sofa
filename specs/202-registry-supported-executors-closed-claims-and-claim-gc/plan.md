# Implementation Plan - Slice 202

## Approach

1. **Red first.** Add domain tests that fail on the current registry:
   `ReleaseFreed`/`ReleaseReservation`/`ReleaseClosed` tombstone replays, a
   queued claim surviving far past `MaxClaimLifetime`, a stranger past its
   deadline, TTL collection followed by a late claim, executor normalization and
   the `UnsupportedExecutor` funnel. Add generated-actor tests for tombstone
   persistence across restart and a long-queued claim surviving a restart.
2. **DTO plumbing.** Add the Stage 13 constants (`MaxClaimLifetime`,
   `MaxClockSkew`, `ClosedClaimSafetyMargin`, `ClosedClaimTTL`) plus
   `SupportedExecutors`, `Executor`, `ClaimIssuedAt`, `ClaimDeadline`,
   `UnsupportedExecutor`, and the pending-claim timing fields.
3. **Pure domain state.** Add `ClosedClaims map[string]time.Time` and the
   `ReleaseClosed` verdict. Keep `ClosedClaims` in `NewState`, `Clone` and
   `ensureMaps` so persistence and projection round-trip it.
4. **Admission and placement.** Normalize executors on registration, add the
   executor predicate to the candidate funnel before taints/constraints, bypass
   the deadline for queued keys, and reject unknown late/future keys. Keep the
   queued claim's first-admission timing when it is later granted.
5. **Closure.** Write the tombstone from every release path, including a release
   that carries a stale `LeaseID` for a still-queued key. Remove age-based
   pending pruning and prune `ClosedClaims` only by `ClosedClaimTTL`.
6. **Contracts and codegen.** Add `ReleaseClosed` to `registry_spec.go` without
   a second persisted tombstone ledger; the generated control projection uses
   the lease record's canonical key and never writes an empty key. Add the
   immutable `ClaimIssuances` fence to the domain, add `claim_gc_spec.go`, and
   regenerate with `go run ./cmd/sofa-spec-gen` (Go backend + TLA backend).
   Never edit `nib/actor/gen/registry` by hand.
7. **Formal verification.** Run TLC for `ProcessRegistry`,
   `MergeRegistryCluster`, `ClaimLifecycleGC`, `Merge` and `Publication` and
   refresh `proofs.lock.json` with the real distinct-state counts. Record the
   container-runtime limitation and the host-side JRE execution in the summary.
8. **Gates.** Run `gofmt`, focused tests, `go run ./cmd/hookspurity ./nib/...`,
   `go run ./cmd/nibboundary ./nib/...`, `golangci-lint` and
   `go run ./scripts/check-go-quality.go`.

## Design Notes

- **ClaimKey.** The registry treats `LeaseKey` as the opaque monotonic claim key
  built by the caller from `(TaskID, Generation, Attempt, ClaimSeq)`. Slice 202
  does not rename the wire field, so existing merge callers keep working. An
  explicit `StartNode` rejection closes the old key; the legacy node persists
  `ClaimSeq` and retries with the next sequence while keeping the epoch unchanged.
- **Deadline scope.** `ClaimDeadline` fences only the first `Claim` RPC that
  introduces a previously unknown key. `PendingQueue` presence is the explicit
  bypass; no queue record is ever evicted for age.
- **GC safety.** `ClosedClaimTTL > MaxClaimLifetime + 2*MaxClockSkew +
  ClosedClaimSafetyMargin` means a tombstone is collected only after every
  authorised retransmission of that key has passed its own deadline. The
  collected key is then rejected by the first-admission gate, so it can never be
  leased again.
- **Single closure ledger.** `ClosedClaims` is owned by the domain and is the
  only closure fence. The generated control projection has no duplicate
  `ClaimClosed` map; a release-by-ID resolves the lease record's canonical key
  so both release forms update the same lifecycle.
- **Immutable issuance fence.** `ClaimIssuances` retains the first
  `IssuedAt`/`ClaimDeadline` across release and tombstone collection. Explicit
  timestamps use a prunable bounded cache; the legacy zero-`IssuedAt` format is
  marked and retained in a separately bounded compatibility ledger, so it cannot
  mint a fresh deadline after GC even after every ordinary retention window.
- **TLA-only model.** `ClaimLifecycleGC` has no production Go package; it exists
  solely to model clocked tombstone collection with a small bounded logical
  clock and a nonce decoy so TLC does not treat the time gauges as probe slots.
  Collection clears `ClosedAt` the way production deletes the `ClosedClaims`
  entry, while the bounded `Issued`/`Deadline` fence survives so a post-GC replay
  is still rejected.

## Risks and Mitigations

- **State-space growth.** The logical clock and issuance evidence grow the
  lifecycle model; it stays finite (`MaxNow`, `MaxClosedAt`, `MaxDeadline`) and
  TLC reports the exact new distinct-state count.
- **Generated-file drift.** `--check-lock` rejects any hand-edited
  `.tla`/`.cfg`/`.gen.go`; the only path is regenerate + real TLC + update lock.
- **Long Publication run.** The million-state Publication model is unchanged and
  is re-run host-side with a 4 GiB heap; if it exceeds the sandbox budget the
  summary records the committed prior proof and the exact limitation.
- **Complexity gates.** `Release` is split into `releaseQueuedOrClosed` /
  `releaseClosed`, and executor helpers are small, keeping `funlen <= 80` and
  `gocognit <= 30` without `//nolint`.
- **Sibling isolation.** Only the paths in the blueprint's file table are
  touched; `wontonsched`, other Actors, `nib/client`, CLI and UI are untouched.

## Validation Commands

- `go test ./nib/actor/registry/... ./nib/actor/gen/registry/... -count=1`
- `go run ./cmd/hookspurity ./nib/...`
- `go run ./cmd/nibboundary ./nib/...`
- `golangci-lint run -c .golangci.yml ./nib/actor/registry/... ./nib/actor/gen/registry/...`
- `go run ./scripts/check-go-quality.go`
- Host-side TLC (no container runtime in this sandbox):
  `java -Xmx4g -cp tools/tla/tla2tools.jar tlc2.TLC -workers auto -lncheck final -metadir <tmp> -config <model>.cfg -deadlock <model>.tla`
