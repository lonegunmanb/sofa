# Tasks: 069 S3 Presigner and Scoped Blob URL Minting

**Input**: `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`

**Rule**: Each story lists failing tests (RED) before implementation (GREEN).

## Story 1 — Optional `blob.Presigner` + S3 implementation

- [x] T1.1 (RED) `internal/blob/s3/presign_test.go`: assert `PresignGet` / `PresignHead` URLs
  contain `KeyPrefix`, `X-Amz-Signature`, `X-Amz-Expires`, and `*Store` satisfies `blob.Presigner`.
- [x] T1.2 (RED) `internal/blob/s3/presign_test.go`: assert `PresignPut` decodes
  `X-Amz-SignedHeaders` containing `x-amz-meta-sofa-sha256` and `content-length`, returns
  `Headers["X-Amz-Meta-Sofa-Sha256"]`, and rejects invalid SHA-256 / negative size with
  `blob.ErrDigestMismatch` and invalid/path-traversing keys with `blob.ErrInvalidKey`.
- [x] T1.3 (GREEN) `internal/blob/presign.go`: `PresignedURL`, `Presigner`,
  `DefaultPresignTTL`, `ErrPresignerUnavailable`.
- [x] T1.4 (GREEN) `internal/blob/s3/presign.go`: implement `PresignGet` / `PresignHead` /
  `PresignPut` with validation-first signing and TTL clamping.
- [x] T1.5 (GREEN) `internal/blob/s3/store.go`: add `presign *s3.PresignClient`; construct it in
  `NewStore` and type-assert in `newStoreWithClient`; add `newStoreWithPresignClient`.
- [x] T1.6 (REFACTOR) Share TTL normalization and header assembly; keep `Put`/`Get`/`Stat`/
  `Delete`/`DeletePrefix` untouched.

## Story 2 — `NodeActor.MintScopedBlobURL`

- [x] T2.1 (RED) `internal/actor/node/node_test.go`: `MintScopedBlobURL` allows own
  current-epoch log/artifact/checkpoint staging `PUT` and own plan/import/own-historical-checkpoint
  `GET`/`HEAD`; denies zero/stale epoch (`checkpoint.ErrStaleEpoch`), another run's key, another
  node's log/checkpoint key, and `PUT` on `plan.sofaplan` (`blob.ErrInvalidKey`).
- [x] T2.2 (GREEN) `internal/actor/node/types.go`: add `MintScopedBlobURLReq` / `MintScopedBlobURLResp`.
- [x] T2.3 (GREEN) `internal/actor/node/actor.go`: add `BlobStore` to `Options` and `blobStore`
  to `NodeActor`; implement `MintScopedBlobURL` with epoch fence, `PRESIGN_UNAVAILABLE`, and
  the exact allow-list; add local sanitize helpers.
- [x] T2.4 (GREEN) `internal/actor/node/actor.go`: add `MintScopedBlobURL` to `ClientStub`.
- [x] T2.5 (GREEN) `internal/actor/node/control_plane_client.go`: add
  `RemoteNodeControlPlane.MintScopedBlobURL` reusing `mapErrorCode`, plus
  `PRESIGN_UNAVAILABLE` → `blob.ErrPresignerUnavailable` mapping.

## Story 3 — Dispatch `PresignedGetURLs` for node and merge

- [x] T3.1 (RED) `internal/actor/node/node_test.go`: `StartOrResume` dispatch populates
  `PlanBlobKey` + every `Imports[].Sources[].Artifact.BlobKey` in `PresignedGetURLs`; a plain
  `LocalStore` leaves the map empty and dispatch still succeeds.
- [x] T3.2 (RED) `internal/actor/merge/merge_test.go`: merge dispatch fills
  `PresignedGetURLs[PlanBlobKey]`; `LocalStore` keeps it empty without error.
- [x] T3.3 (GREEN) `internal/worker/daemon/daemon.go`: add `PresignedGetURLs` to
  `StartNodeRequest` and `RunMergeCandidateRequest` only.
- [x] T3.4 (GREEN) `internal/actor/node/actor.go`: precompute the URL map in
  `dispatchCurrentEpoch` and pass it into `buildDaemonStartNodeRequest`.
- [x] T3.5 (GREEN) `internal/actor/merge/{types.go,actor.go}`: add `Options.BlobStore` and
  precompute/fill `PresignedGetURLs` in `buildRunMergeCandidateRequest`.
- [x] T3.6 (GREEN) `internal/cli/server_cmd.go`: pass `BlobStore: blobStore` into
  `node.Options` and `merge.Options`.

## Story 4 — Verification

- [x] T4.1 `gofmt -l .` prints nothing.
- [x] T4.2 `go vet ./...`.
- [x] T4.3 `go test ./internal/blob/... ./internal/actor/node/... ./internal/actor/merge/... -count=1`.
- [x] T4.4 `go test ./... -count=1`.

## RED evidence (verbatim, captured before any production code)

`s3` (`go test ./internal/blob/s3/... -run Presign -count=1`):

```text
# github.com/lonegunmanb/sofa/internal/blob/s3 [github.com/lonegunmanb/sofa/internal/blob/s3.test]
internal/blob/s3/presign_test.go:20:12: undefined: blob.Presigner
internal/blob/s3/presign_test.go:49:16: undefined: newStoreWithPresignClient
internal/blob/s3/presign_test.go:67:20: store.PresignGet undefined (type *Store has no field or method PresignGet)
internal/blob/s3/presign_test.go:74:43: undefined: blob.DefaultPresignTTL
internal/blob/s3/presign_test.go:77:21: store.PresignHead undefined (type *Store has no field or method PresignHead)
internal/blob/s3/presign_test.go:92:20: store.PresignPut undefined (type *Store has no field or method PresignPut)
FAIL	github.com/lonegunmanb/sofa/internal/blob/s3 [build failed]
```

`node` (`go test ./internal/actor/node/... -run 'Presign|MintScoped' -count=1`):

```text
# github.com/lonegunmanb/sofa/internal/actor/node_test [github.com/lonegunmanb/sofa/internal/actor/node.test]
internal/actor/node/node_test.go:370:90: undefined: blob.PresignedURL
internal/actor/node/node_test.go:381:34: undefined: blob.DefaultPresignTTL
internal/actor/node/node_test.go:431:12: undefined: blob.Presigner
FAIL	github.com/lonegunmanb/sofa/internal/actor/node [build failed]
```

`merge` (`go test ./internal/actor/merge/... -run Presign -count=1`):

```text
# github.com/lonegunmanb/sofa/internal/actor/merge_test [github.com/lonegunmanb/sofa/internal/actor/merge.test]
internal/actor/merge/merge_test.go:1339:3: unknown field BlobStore in struct literal of type merge.Options
internal/actor/merge/merge_test.go:1378:37: started[0].Req.PresignedGetURLs undefined (type daemon.RunMergeCandidateRequest has no field or method PresignedGetURLs)
FAIL	github.com/lonegunmanb/sofa/internal/actor/merge [build failed]
```

Post-GREEN behaviour change required one test correction: `RemoteNodeControlPlane.MintScopedBlobURL`
initially pre-filled a zero `Epoch` from the client's epoch, which silently bypassed the
"zero epoch is stale" invariant; the auto-fill was removed so callers must pass the epoch explicitly
(the RED test `case "zero epoch" must be denied` caught it).

## QC repair round 1

- [x] T5.1 (RED→GREEN, QC-001) `internal/actor/node/node_test.go`
  `TestNodeActor_MintScopedBlobURLMethodValidation`: accepted verbs are case-insensitive
  (`get`/`Get`/`HEAD`/`head`/`PUT`/`Put`); `""`, `"  "`, `DELETE`, `PATCH`, `POST`, `OPTIONS`
  and `getty` are denied via `blob.ErrInvalidKey`, and the raw actor response carries
  `BLOB_INVALID_KEY` (never `INVALID_INPUT` or an implicit GET default).
- [x] T5.2 (GREEN) `internal/actor/node/actor.go`: method normalization now rejects empty and
  non-`GET`/`HEAD`/`PUT` verbs with `errCodeBlobInvalidKey`; key validation moved ahead of the
  presigner-availability check and `PUT` digest/size validation ahead of the allow-list, matching
  contract precedence items 3–7 exactly.
- [x] T5.3 (RED→GREEN, QC-002) `internal/actor/node/node_test.go`
  `TestNodeActor_MintScopedBlobURLCheckpointKeyRequiresCanonicalSequence`: canonical
  `seq-000001-e<E>` is allowed; `1`, `01`, `00001`, `0000001`, `00000001`, `abc123`, `-00001`
  and `"000000 "` are denied for both `PUT` and `GET` with `blob.ErrInvalidKey`.
- [x] T5.4 (GREEN) `internal/actor/node/actor.go`: `checkpointObjectRe` constrained to
  `^seq-[0-9]{6}-e([0-9]+)-artifacts\.zip$`.
- [x] T5.5 (DOCS) `contracts/mint-scoped-blob-url.md` precedence item 5 and
  `data-model.md` allow-list now state the case-insensitive verb set, the no-implicit-default
  rule and the exactly-six-digit sequence requirement.
- [x] T5.6 Re-ran all gates: `gofmt -l .` empty, `go vet ./...` clean, targeted suites and
  `go test ./... -count=1` exit 0.

## QC repair round 2

- [x] T6.1 (RED→GREEN, QC-003) `internal/blob/s3/presign_test.go`
  `TestStore_PresignPutBindsZeroLengthSize`: for `sizeBytes == 0` the decoded
  `X-Amz-SignedHeaders` contains `x-amz-meta-sofa-size` (and, per precondition, **not**
  `content-length`, which SigV4 skips for non-positive lengths); a same-second presign pair for
  sizes `0` and `1` produces different `X-Amz-Signature` values, proving the declared size is
  cryptographically bound. The `1024` case now also asserts the signed size metadata.
  RED evidence (with the size metadata removed): `--- FAIL: TestStore_PresignPutBindsZeroLengthSize`.
- [x] T6.2 (GREEN) `internal/blob/s3/{presign.go,store.go}`: `PresignPut` always emits
  `Metadata["sofa-size"]` (const `metadataSizeKey`) and returns
  `X-Amz-Meta-Sofa-Size` alongside `Content-Length`, so zero-byte uploads are bound.
- [x] T6.3 (RED→GREEN, QC-004) `internal/actor/node/node_test.go`
  `TestNodeActor_MintScopedBlobURLRequiresActiveExecution` and
  `TestNodeActor_MintScopedBlobURLDeniedWhileManuallyPaused`: driving real
  `ReportNodeOutcome` transitions to `FAILED`, `WAITING_HUMAN`, `SUCCEEDED` and
  `FALLBACK_TRIGGERED` keeps `CurrentEpoch` unchanged, yet a same-epoch mint returns
  `StaleEpoch: true` / `STALE_EPOCH` with zero presigner calls; manual pause behaves the same.
  RED evidence: the `failed` and `waiting_human` subtests fail with the terminal-only predicate.
- [x] T6.4 (GREEN) `internal/actor/node/actor.go`: the mint fence now uses
  `!isActiveExecutionStatus(state.Status)`, where only `StatusRunning` counts as active.
- [x] T6.5 (RED→GREEN, QC-005) `internal/actor/node/node_test.go`
  `TestNodeActor_MintScopedBlobURLClampsTTL`: `TTLSeconds` `0` → `DefaultPresignTTL` (15m),
  `300` → 5m, `math.MaxInt64` and `8*24*3600` → 7 days. RED evidence: the `max int64` and
  `beyond sigv4 cap` cases fail without the clamp (overflow selects the 15-minute default).
- [x] T6.6 (GREEN) `internal/actor/node/actor.go`: `maxPresignTTLSeconds = 7*24*3600` clamp
  applied to `TTLSeconds` **before** `time.Duration` conversion.
- [x] T6.7 (RED→GREEN, QC-006) `internal/actor/node/node_test.go`
  `TestNodeActor_DispatchPresignsHistoricalCheckpointSnapshots`: records a canonical
  `seq-000001-e1-artifacts.zip` snapshot through `BeginCheckpoint`/`CompleteCheckpoint`, forces a
  re-dispatch via `OnWorkerDead`, and asserts the checkpoint key, plan key and import key all
  appear in `PresignedGetURLs`. RED evidence: fails with
  `redispatch must pre-sign historical checkpoint snapshots` when the enumeration is removed.
- [x] T6.8 (GREEN) `internal/actor/node/actor.go`: `presignedGetURLs(ctx, state, spec)` now also
  enumerates `state.Checkpoints[i].ArtifactsSnapshot.Key` via `historicalCheckpointBlobKeys`,
  filtered to the canonical own-node `seq-NNNNNN-e<E>` shape and deduplicated with plan/import keys.
- [x] T6.9 (RED→GREEN, QC-007) `internal/actor/node/node_test.go`:
  `TestNodeActor_MintScopedBlobURLRejectsInvalidPutThroughRPC` (invalid SHA-256 and negative
  size map to `blob.ErrDigestMismatch` at the remote boundary with zero signing),
  `TestNodeActor_MintScopedBlobURLRejectsUnownedObjectsAtCurrentEpoch` (another node's log key,
  a wrong-epoch checkpoint PUT and another node's checkpoint GET all map to `blob.ErrInvalidKey`
  at the current epoch with zero signing),
  `TestNodeActor_DispatchPresignedGetURLsToleratePartialSigningFailure` (failing plan key omitted,
  import key still present, dispatch still `RUNNING`) and
  `TestNodeActor_DispatchPresignedGetURLsDeduplicatesRepeatedKeys` (a key repeated by an import
  source is presigned exactly once and yields one map entry).
- [x] T6.10 (TEST FIXTURE) `internal/actor/node/node_test.go`: `fakePresigner` gained
  per-key failure injection (`getFailKeys`), PUT call recording, `reset()` and `callCount()` so
  denials can be proven to never reach the presigner.
- [x] T6.11 (DOCS) `contracts/presigner.md` (dual size binding + zero-byte regression),
  `contracts/mint-scoped-blob-url.md` (active-execution fence, seconds-first TTL clamp),
  `contracts/dispatch-presigned-urls.md` (historical checkpoint snapshots, corrected helper name)
  and `data-model.md` (TTL clamp note) updated.
- [x] T6.12 Re-ran all gates: `gofmt -l .` empty, `go vet ./...` clean, targeted suites and
  `go test ./... -count=1` exit 0.
