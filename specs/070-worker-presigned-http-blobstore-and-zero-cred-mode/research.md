# Research: 070 Worker Presigned HTTP BlobStore & Zero-Credential Mode

**Slice**: `070-worker-presigned-http-blobstore-and-zero-cred-mode`
**Blueprint**: `docs/stage6/070-worker-presigned-http-blobstore-and-zero-cred-mode.md`

## 1. Verified anchors (read before writing code)

| Anchor | Location | Verified fact |
| --- | --- | --- |
| `blob.Store` | `internal/blob/store.go` | Real signatures take an `expectedSHA256 string`: `Put(ctx, key, r, expectedSHA256) (ObjectMeta, error)`, `Get(ctx, key, expectedSHA256) (io.ReadCloser, ObjectMeta, error)`, `Stat(ctx, key) (ObjectMeta, error)`, `Delete(ctx, key) error`, `DeletePrefix(ctx, prefix) error`. The slice prompt's `size int64` / `expectedDigest` shapes do **not** exist; the blueprint matches the real interface, so the real interface wins. |
| Sentinels | `internal/blob/store.go` | `ErrNotFound`, `ErrDigestMismatch`, `ErrInvalidKey` existed; `ErrUnsupportedOperation` was missing and added additively. |
| Presigner (069) | `internal/blob/presign.go`, `internal/blob/s3/presign.go` | `PresignedURL{URL, Method, ExpiresAt, Headers}`, `Presigner{PresignGet, PresignHead, PresignPut}`, `ErrPresignerUnavailable`, `DefaultPresignTTL = 15m`. PUT signing binds `content-length` + `x-amz-meta-sofa-sha256`. |
| Node minting (069) | `internal/actor/node/control_plane_client.go` | `RemoteNodeControlPlane.MintScopedBlobURL(ctx, MintScopedBlobURLReq) (blob.PresignedURL, error)` with `Epoch`, `Method`, `Key`, `SHA256`, `SizeBytes`, `TTLSeconds`; the actor enforces the epoch fence and per-node key allow-list. |
| Daemon seams | `internal/worker/daemon/daemon.go` | `Options.BlobStore` was optional but dereferenced unconditionally by `ensureRunBundleExtracted`, `newNodeLogPipeline` and `RunnerNodeExecutor`; `deps.BlobStore` fell back to the CLI-global store. |
| Daemon package graph | `internal/worker/daemon` imports `internal/...`; `internal/cli` imports both `daemon` and `node` | A `daemon -> node` import would be legal for `go build` but wrong directionally (node is orchestration, daemon is the compute plane) and would drag the actor client into the compute plane. The daemon therefore accepts a **function** seam instead of importing `node`. |
| CLI blob flags | `internal/cli/worker_cmd.go`, `internal/cli/server_cmd.go` | `openBlobStore(ctx, bf, defaultBlobDir)` validates `--blob-dir`/`--s3-bucket`; `worker` previously passed `filepath.Join(absState, "blobs")`, so `--state-dir X` implicitly created `X/blobs`. `server --dev` must keep that default. |
| Runner deps | `internal/worker/runner/worker_runner.go` | `NewWorkerRunner` rejects a nil `BlobStore` (`worker runner: blob_store is required`) and `artifactService()` falls back to `artifact.NewService(r.deps.BlobStore)`. Zero-credential mode must therefore inject the per-task store into the deps, not only into the pipeline. |

## 2. Design decisions

- **`URLMinter` shape.** The blueprint binds the PUT capability to the object identity:
  `MintPutURL(ctx, key, sha256Hex string, sizeBytes int64)`. That is exactly what
  `NodeActor.MintScopedBlobURL` needs to sign `content-length` +
  `x-amz-meta-sofa-sha256`, and it lets the compute plane declare the body digest
  **before** the network call.
- **`Options.NewPresignedStore` factory shape (deviation from the prompt).** The prompt
  suggested `NewPresignedStore func(minter URLMinter) (blob.Store, error)`. A
  minter-only factory cannot express `InitialGet` (the request-carried GET URLs) nor a
  test `*http.Client`, which are both required by this slice's contract. The daemon seam
  is therefore `NewPresignedStore func(presigned.Options) (blob.Store, error)`; it stays
  nil-safe (nil ⇒ `presigned.New`) and still cannot reach global credentials.
- **Nil store ≠ read-only store.** `taskBlobStore` returns `nil` when the daemon has no
  global store, no minter seam and no `presigned_get_urls`; that is the legacy
  "no archive configured" case and keeps pre-070 behaviour intact. As soon as any
  presigned capability exists the task gets a `*presigned.Store`, and a store without a
  minter is read-only, so a PUT fails closed with `blob.ErrPresignerUnavailable`.
- **Log archive failures are surfaced, not pre-flighted.** A pre-flight capability gate
  changed existing daemon behaviour (any `BlobStore == nil` test suddenly failed), so the
  pipeline records the first upload error and `runNodeTask` marks the outcome failed and
  joins the error into `execErr` after `FlushAndClose`. The upload is never dropped
  silently and never falls back to `opts.BlobStore`.
- **Seeded URLs never expire locally.** `presigned_get_urls` carry no `ExpiresAt`; they
  are treated as fresh until the object store answers 401/403, which triggers exactly one
  re-mint (or a fail-closed error when no minter exists).
- **`Stat` needs a HEAD signer.** HEAD signing is optional (`HeadURLMinter`); without it
  `Stat` returns `blob.ErrPresignerUnavailable` rather than issuing an unsigned request.

## 3. RED evidence (recorded before implementation)

### 3.1 `internal/blob/presigned` (new package)

```
$ go test ./internal/blob/presigned/
# github.com/lonegunmanb/sofa/internal/blob/presigned
internal/blob/presigned/store_test.go:23:2: undefined: Options
internal/blob/presigned/store_test.go:23:15: undefined: New
internal/blob/presigned/store_test.go:41:8: undefined: Store
internal/blob/presigned/store_test.go:118:16: undefined: tempFilePattern
internal/blob/presigned/store_test.go:161:12: undefined: blob.ErrUnsupportedOperation
FAIL	github.com/lonegunmanb/sofa/internal/blob/presigned [build failed]
```

### 3.2 CLI flag resolution

With the legacy `--state-dir` ⇒ `<state-dir>/blobs` rule temporarily restored:

```
$ go test ./internal/cli/ -run 'TestResolveWorkerBlobFlags|TestWorkerCommandStateDirOnlySkipsBlobStore'
    worker_cmd_test.go:57: Not equal: expected: false actual: true
    worker_cmd_test.go:58: Not equal: expected: "" actual: "/var/lib/sofa/worker/blobs"
--- FAIL: TestResolveWorkerBlobFlags/state-dir_alone_never_implies_state/blobs
--- FAIL: TestResolveWorkerBlobFlags/blank_values_are_not_explicit
FAIL	github.com/lonegunmanb/sofa/internal/cli
```

### 3.3 Per-task store reaching the runner

With the `TaskBlobStoreFromContext` override temporarily disabled:

```
$ go test ./internal/worker/daemon/ -run TestRunnerNodeExecutorUsesPerTaskBlobStoreFromContext
--- FAIL: TestRunnerNodeExecutorUsesPerTaskBlobStoreFromContext
    daemon_test.go:3828: "worker runner: blob_store is required" should not contain "blob_store is required"
        Messages: the per-task store must be injected into the runner deps
FAIL	github.com/lonegunmanb/sofa/internal/worker/daemon
```

## 4. Behavioural notes / gotchas

- `os.CreateTemp` already creates `0600` files; `Put` calls `Chmod(0o600)` explicitly so a
  wide umask or a future stdlib change cannot leak the buffered body.
- `Get` is **not** transactional: the caller's writer may already hold unverified bytes
  when `blob.ErrDigestMismatch` is returned at EOF. Callers must discard on error, which
  `ensureRunBundleExtracted` already does (it never activates the staging directory).
- `net/http` embeds the signed URL in `*url.Error`; every store error path runs
  `stripURLError` so capability tokens never reach logs or `NodeOutcomeReport`.
- Degraded daemon tests (`BlobStore: nil`, no minter, no URLs) still succeed and skip the
  log archive; this is intentional legacy compatibility, not a silent zero-cred fallback,
  because zero-credential deployments always wire `TaskBlobURLMinter`.

## 2.4 QC-001 repair — the seed is the only read grant

**Finding.** With `TaskBlobURLMinter` always injected by the CLI, `taskBlobStore` previously
built a presigned store even when `presigned_get_urls` was empty, so a node carrying a
`PlanBlobKey` without a granted URL could mint a fresh GET and proceed — the fail-closed
acceptance scenario only held when the minter seam itself was absent.

**Repair.** The read side is now split from the write signer and gated by a grant envelope:

- `Options.ReadKeys` is the key set of `presigned_get_urls`. Non-nil (including empty) makes
  `Get`/`Stat` return `ErrPresignerUnavailable` ("zero-credential mode requires
  presigned_get_urls") **before** any mint or dial.
- `Options.PutMinter` carries the write capability separately, so a read-only store cannot
  upload; `SupportsPut()` reports it.
- `taskBlobStore` passes `Minter` and `PutMinter` = the node-scoped minter, `InitialGet` = the
  seeded URLs, `ReadKeys` = the seeded key set. The minter can therefore refresh grants that
  already exist (blueprint §3.1) but can never create one.

**RED evidence (captured before the repair, patch reverted immediately after):**

```
$ go test ./internal/worker/daemon/ -run TestWorkerDaemon_ZeroCredentialPlanWithoutPresignedURLsFailsClosedWithMinter
    daemon_test.go:3892: Error: Not equal: expected: 0 actual: 1
        Messages: a missing seed must never fall back to MintGetURL
    daemon_test.go:3897: Error: Not equal: expected: 0 actual: 1
        Messages: no HTTP GET may happen for an ungranted plan bundle
--- FAIL: TestWorkerDaemon_ZeroCredentialPlanWithoutPresignedURLsFailsClosedWithMinter

$ go test ./internal/worker/daemon/ -run TestWorkerDaemon_ZeroCredentialNodeTaskUsesPresignedStore
    "blob: not found: runs/run-zerocred-1/artifacts/ungranted.zip" does not contain
        "zero-credential mode requires presigned_get_urls"
    Messages: an ungranted key must never mint read capability
--- FAIL: TestWorkerDaemon_ZeroCredentialNodeTaskUsesPresignedStore

$ go test ./internal/blob/presigned/ -run 'ReadGrantEnvelope|PutMinterIsSeparate'
    store_test.go:631: Get err = presigned get "...": dial tcp 127.0.0.1:1: connect: connection refused, want blob.ErrPresignerUnavailable
    store_test.go:692: Get ungranted key err = <nil>, want blob.ErrPresignerUnavailable
    store_test.go:712: Put: presigned put "...": dial tcp 127.0.0.1:1: connect: connection refused
--- FAIL
```

All three failures disappear once the grant envelope and the split PUT capability are in
place, confirming the tests bind the behaviour rather than the wiring.
