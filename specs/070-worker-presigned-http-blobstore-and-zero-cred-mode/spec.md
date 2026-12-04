# Feature Specification: Compute-Plane `PresignedHTTPBlobStore` and Zero-Credential `sofa worker`

**Feature Directory**: `specs/070-worker-presigned-http-blobstore-and-zero-cred-mode/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/070-worker-presigned-http-blobstore-and-zero-cred-mode.md` (verbatim authority)

**Depends on**: `069-s3-presigner-and-scoped-url-minting` (already implemented)

## Goal

Let a compute-plane `sofa worker` run with **zero S3 credentials**:

1. Add `internal/blob/presigned`, a `blob.Store` implementation that only speaks plain
   HTTPS `GET` / `HEAD` / `PUT` against short-lived presigned URLs minted by the control
   plane (slice `069`), verifying every read end-to-end with SHA-256 and refusing `Delete` /
   `DeletePrefix` at the API level.
2. Teach `WorkerDaemon` a **per-task** store mode: when `Options.BlobStore == nil`, each
   `StartNodeRequest` / `RunMergeCandidateRequest` / `ExecuteActionRequest` builds a
   throw-away `PresignedHTTPBlobStore` seeded from the request's `PresignedGetURLs`, with
   uploads minted on demand through an injected `TaskBlobURLMinter` factory.
3. Relax `sofa worker` startup so that `--state-dir` alone (or no blob flags at all) no longer
   implies `<state-dir>/blobs` and no longer requires S3/global credentials.

## Non-Goals

- No server REST/WebSocket, `web/`, HCL, `golden`, run/node actor, or S3 store changes
  (069 owns the presigner and the S3 store).
- No migration of log/replay formats (JSONL archive layout is unchanged).
- No multipart/resumable uploads: one `PUT` per object, streamed from a `0600` temp file.
- No credential-file fallback (`~/.aws`, env AWS credentials) on the compute plane, ever.

## Frozen Invariants

1. **Zero credentials means zero credentials.** In zero-credential mode the daemon never
   reads `AWS_ACCESS_KEY_ID` / `~/.aws`, never touches `Options.BlobStore`, and never opens an
   S3 client. Missing presigned GET URLs or a missing `TaskBlobURLMinter` fail closed with an
   actionable error.
   The request-carried `presigned_get_urls` key set is the **only** read grant: a task key
   outside it fails closed with `blob.ErrPresignerUnavailable` before any mint or network call,
   even when the CLI-configured `TaskBlobURLMinter` could mint a fresh URL. The minter may
   refresh a grant that already exists; it may never create one.
2. **Every read is digest-verified.** `Get` requires a valid `x-amz-meta-sofa-sha256` header,
   compares it with `expectedSHA256` when provided, and re-hashes the streamed bytes; any
   mismatch returns `blob.ErrDigestMismatch`. `Stat` tolerates a missing digest header but
   MUST NOT fabricate one.
3. **Every write is pre-network digested.** `Put` streams the body once into a `0600` temp
   file, computes SHA-256 and length locally, and only then mints/executes the `PUT`. A
   mismatch with the caller's expected digest performs **zero** HTTP requests.
4. **Deletes are impossible on the compute plane.** `Delete` and `DeletePrefix` return
   `blob.ErrUnsupportedOperation` without any HTTP call.
5. **Capability tokens stay secret.** Presigned URLs are never logged, never embedded in
   errors, and never persisted to state files; transport errors are unwrapped to drop the URL.
6. **Single-node behaviour is unchanged.** `sofa server --dev` keeps `<state-dir>/blobs`;
   explicit `--blob-dir` / `--s3-bucket` still produce exactly one global store.

## Acceptance Scenarios

1. **Zero-credential node task.** With `Options.BlobStore == nil` and a `StartNodeRequest`
   carrying `PresignedGetURLs` for the plan bundle and one import, the plan is downloaded,
   digest-verified, extracted, and handed to the runner; the runner receives the per-task
   store (never `nil`).
2. **Zero-credential merge task.** `RunMergeCandidateRequest` with `PresignedGetURLs` and a
   nil global store extracts the bundle.
3. **Fail closed.** A plan key without `PresignedGetURLs` fails with an error that mentions
   zero-credential mode; a log upload without a minter surfaces an observable error instead of
   being dropped.
4. **Backward compatibility.** `Options.BlobStore != nil` keeps today's behaviour; requests
   without presigned URLs still work through the global store.
5. **CLI.** `sofa worker --state-dir <dir>` starts in zero-credential mode, prints one info
   line, creates no `<dir>/blobs`, and fails only on the Dapr connection if the sidecar is
   unreachable.

## Deferred / Out of Scope

- Control-plane presigning of action dispatch requests (069 wires node/merge only; the action
  request field is additive and optional).
- Multi-object deletion or bucket enumeration from the compute plane (permanently denied).
