# Feature Specification: Control-Plane S3 Presigner and Scoped Blob URL Minting

**Feature Directory**: `specs/069-s3-presigner-and-scoped-url-minting/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/069-s3-presigner-and-scoped-url-minting.md` (verbatim authority)

## Goal

Let workers fetch and upload their blob inputs/outputs **without any S3 credential** and
without a per-object control-plane round trip, while the control plane keeps deterministic,
zero-trust authority over *which* object keys a worker may touch:

1. Define an optional `blob.Presigner` capability on top of the existing `blob.Store` boundary
   and implement it in `internal/blob/s3` with `aws-sdk-go-v2/service/s3` `s3.NewPresignClient`.
2. Add `NodeActor.MintScopedBlobURL` (exposed through `ClientStub` and
   `RemoteNodeControlPlane`) that mints short-lived `GET` / `HEAD` / `PUT` URLs fenced by the
   node's current execution epoch and restricted to an explicit object-key allow-list.
3. When the configured `blob.Store` implements `blob.Presigner` (S3 mode), `NodeActor` and
   `MergeActor` attach read-only `PresignedGetURLs` (`PlanBlobKey` + declared `Imports`
   artifacts, and the merge plan) to the daemon dispatch requests they already send.

Consumers (workers) are implemented by a later slice (`070`); this slice only defines and
populates the contracts.

## Non-Goals

- **No action-dispatcher presigning.** `internal/action/**` is explicitly deferred to a later
  slice; it is not touched here.
- **No worker-side consumption** of `PresignedGetURLs` or `MintScopedBlobURL`; slice `070`
  owns that. This slice only adds the request fields and the control-plane producer side.
- **No new HCL surface.** No block, attribute, or meta-argument changes; `golden` decoding is
  untouched (Constitution VI / AGENTS.md §5).
- **No `go.mod` / `go.sum` change.** `aws-sdk-go-v2` v1.47.4 and `service/s3` v1.114.5 are
  already direct requirements.
- **No `internal/server/**` REST model and no `web/**` change.** The dashboard does not mint
  blob URLs in this slice.
- **No change to `Put` / `Get` / `Stat` / `Delete` / `DeletePrefix` semantics.**
- **`LocalStore` must NOT implement `blob.Presigner`.** Single-node/local mode keeps minting
  empty URLs with no error, preserving single-node/distributed parity (Constitution V).

## Frozen Invariants

1. **SigV4 metadata binding.** A presigned `PUT` MUST bind `x-amz-meta-sofa-sha256`,
   `content-length`, the configured `KeyPrefix`, and the bucket, because
   `s3.Store.Get` / `s3.Store.Stat` reject objects whose stored `sofa-sha256` metadata is
   missing or invalid (`blob.ErrDigestMismatch`). A presigned upload issued by this slice must
   therefore be 100% readable by the native store.
2. **No credential exposure.** Presigned URLs carry only the SigV4 query signature; the
   returned `PresignedURL.Headers` never include `Authorization`, access keys, session
   tokens, or signing keys.
3. **`StaleEpoch` / `BLOB_INVALID_KEY` determinism.** `MintScopedBlobURL` returns
   `StaleEpoch: true, ErrorCode: "STALE_EPOCH"` for a zero/mismatched epoch, terminal status,
   or manual pause; it returns `ErrorCode: "BLOB_INVALID_KEY"` for any key outside the
   allow-list, including malformed/path-traversing keys. `RemoteNodeControlPlane` maps these to
   `checkpoint.ErrStaleEpoch` and `blob.ErrInvalidKey` respectively.
4. **LocalStore empty-and-error-free.** When the blob store does not implement
   `blob.Presigner`, dispatch still succeeds and `PresignedGetURLs` stays empty; scoped minting
   returns `ErrorCode: "PRESIGN_UNAVAILABLE"` rather than an error.
5. **Never trust the worker.** Allow-listing is enforced host-side inside the actor, not by an
   LLM prompt or by worker self-report (Constitution IV).

## Acceptance Scenarios

1. **Presign GET/HEAD.** Given an S3 store with `KeyPrefix = "sofa"`, `PresignGet("runs/r/plan/plan.sofaplan", 15m)`
   returns a SigV4 URL containing `/sofa/runs/r/plan/plan.sofaplan`, `X-Amz-Signature`, and
   `X-Amz-Expires=900`.
2. **Presign PUT binding.** `PresignPut(key, sha256Hex, size, 15m)` returns a URL whose
   `X-Amz-SignedHeaders` includes `x-amz-meta-sofa-sha256` and `content-length`, and whose
   `Headers` carry `X-Amz-Meta-Sofa-Sha256` and `Content-Length`.
3. **Presign validation.** Invalid SHA-256, negative size, and invalid/path-traversing keys are
   rejected respectively with `blob.ErrDigestMismatch` and `blob.ErrInvalidKey`, before signing.
4. **Dispatch carries URLs.** With a `Presigner` store, `StartOrResume` dispatch populates
   `PresignedGetURLs` for `PlanBlobKey` and every `Imports[].Sources[].Artifact.BlobKey`;
   `RunMergeCandidate` populates it for `PlanBlobKey`. With `LocalStore` both maps are empty and
   dispatch still succeeds.
5. **Scoped minting allow-list.** `MintScopedBlobURL` allows own current-epoch log PUT, own
   artifact PUT, own current-epoch checkpoint staging PUT, own plan GET/HEAD, own import GET,
   and own historical checkpoint GET; it denies another run's key, another node's log/key, and
   any `PUT` on `plan.sofaplan`.

## Deferred / Out of Scope

- Worker restore/upload use of the minted URLs (`070`).
- Action-dispatcher presigning (later Stage 5 follow-up).
- REST/WebSocket surfaces for presigned URLs.
