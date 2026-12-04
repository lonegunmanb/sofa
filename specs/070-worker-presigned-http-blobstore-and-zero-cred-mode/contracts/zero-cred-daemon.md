# Contract: Zero-Credential `WorkerDaemon`

## `Options` additions (`internal/worker/daemon/daemon.go`)

```go
// TaskBlobURLMinter mints per-task presigned URLs through the run's NodeActor.
// It returns nil when the task cannot mint (no run/node/epoch bound).
TaskBlobURLMinter func(ctx context.Context, runID, nodeAddr string, epoch uint64) (presigned.URLMinter, error)

// NewPresignedStore builds the per-task store. Defaults to presigned.New.
// Returning an error fails the task closed; there is no global-credential fallback.
NewPresignedStore func(presigned.Options) (blob.Store, error)
```

Both seams are nil-safe. `internal/worker/daemon` must not import `internal/actor/node`
(`node` imports `daemon`), so the factory is injected by `internal/cli`.

## Per-task store construction

```go
func (d *Daemon) taskBlobStore(
    ctx context.Context, runID, nodeAddr string, epoch uint64,
    presignedGet map[string]string,
) (blob.Store, error)
```

1. `d.opts.BlobStore != nil` → return it unchanged (explicit `--blob-dir`/`--s3-bucket`,
   single-node and existing tests keep working).
2. Otherwise build a `presigned.Store`:
   - `InitialGet` seeded from `presignedGet` (method `GET`, unknown expiry → used once, then
     401/403-triggered re-mint).
   - `ReadKeys` = the key set of `presignedGet`. This is the **read grant envelope**: a key the
     request did not carry fails closed with `blob.ErrPresignerUnavailable` before any mint or
     network call, even when the minter factory is configured (the production CLI always
     configures it, so the guarantee must not depend on the seam being absent).
   - `Minter` = `TaskBlobURLMinter(ctx, runID, nodeAddr, epoch)` when configured and
     `runID`/`nodeAddr` are non-empty; otherwise `nil` (GET-only store). The minter may only
     refresh grants that already exist; it never widens them.
   - `PutMinter` = the same minter (write capability is split from read so a read-only task
     cannot upload).
3. A `nil` minter is final for reads it would have to mint: the seeded key still reads, an
   ungranted key fails with `ErrPresignerUnavailable`. `Put` fails with
   `blob.ErrPresignerUnavailable` (`daemon: zero-credential mode has no URL minter for <key>`),
   never with global creds.

| Task | Store source | PUT side |
|---|---|---|
| node (`runNodeTask`) | `StartNodeRequest.PresignedGetURLs` + minter | `TaskBlobURLMinter` |
| merge (`runMergeTask`) | `RunMergeCandidateRequest.PresignedGetURLs` + minter | `TaskBlobURLMinter` |
| action (`ExecuteAction`) | `executeActionRequest.PresignedGetURLs` (new, additive) + minter | `TaskBlobURLMinter` |

`github_pr` only reads artifact bodies, so a GET-only store is sufficient and the action no
longer needs ambient S3 credentials.

## `ensureRunBundleExtracted`

```go
func (d *Daemon) ensureRunBundleExtracted(
    ctx context.Context, taskBlobStore blob.Store,
    runID, planBlobKey, expectedSHA string,
) error
```

- Single-flight and per-run marker reuse (`.sofa-bundle-sha256`) are unchanged.
- The blob read uses `taskBlobStore`; the digest is verified before extraction.
- `taskBlobStore == nil` → `daemon: no blob store available for plan bundle <key>
  (zero-credential mode requires presigned_get_urls)`. Extraction is never skipped silently.
- A store that exists but was not granted `planBlobKey` fails in `Get` with
  `ErrPresignerUnavailable` and the same actionable text; the node reports `failed` before the
  runner executes and the minter is never asked for a URL.

## Log pipeline

`logPipelineConfig.BlobStore` / `newNodeLogPipeline` / `uploadLocked` take the per-task store.
When uploads are configured but the store cannot `Put`, the pipeline records the first upload
error and the node task surfaces it as an observable failure (never a silent drop and never a
global-credential fallback).

## Runner deps

`RunnerNodeExecutor` resolves the store from the task context (`TaskBlobStoreFromContext`)
before building `WorkerRunnerDeps`, so `deps.BlobStore` is never nil for a zero-credential
node task and `artifact.Service` never reaches for a global store.
