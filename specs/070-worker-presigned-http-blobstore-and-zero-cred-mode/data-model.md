# Data Model: 070 Presigned HTTP BlobStore and Zero-Credential Worker

## 1. Object key lifecycle

| Key shape | Producer | Read on compute plane | Write on compute plane |
|---|---|---|---|
| `runs/<run>/plan/plan.sofaplan` | RunActor | Seeded `PresignedGetURLs` (no minting allowed) | **Never** |
| `runs/<run>/artifacts/<id>.zip` | Worker / action | Seeded URL or `MintScopedBlobURL(GET)` on demand | `MintScopedBlobURL(PUT)` |
| `runs/<run>/logs/<node_key>/e<epoch>.jsonl` | Worker log pipeline | Not read | `MintScopedBlobURL(PUT)` |
| `runs/<run>/checkpoints/<node_key>/…zip` | Worker checkpoint | Own historical checkpoints only | `MintScopedBlobURL(PUT)` |

Rules:

- Every key passes `blob.ValidateKey` before minting or transport.
- The compute plane never deletes: `Delete` / `DeletePrefix` return `blob.ErrUnsupportedOperation`.
- The allow-list and epoch fence live in `NodeActor.MintScopedBlobURL` (069), not here.

## 2. URL lifecycle

```
StartNodeRequest.PresignedGetURLs[key] ──► presigned.Store.urlCache[key] (no ExpiresAt)
                                              │
                     fresh (ExpiresAt zero or > now+refreshWindow)
                                              │
                                          HTTP GET ──► 2xx ──► stream verified
                                              │
                                     401/403/404/other
                                              │
                    403/401 ──► re-mint once via URLMinter ──► retry exactly once
                    404     ──► blob.ErrNotFound
                    other   ──► wrapped status error
```

- Minted URLs carry `ExpiresAt`; a URL inside `MinterRefreshWindow` (default `30s`) of
  expiry is re-minted before use.
- Seeded URLs from the wire carry only the URL string, so their `ExpiresAt` is unknown. They
  are used until the object store rejects them with `401`/`403`; that rejection triggers the
  single re-mint attempt (or a terminal error when no minter exists).
- The per-key cache is guarded by a mutex; a stale URL is never shared.

## 3. Temp-file lifecycle (`Put`)

| Step | Resource | Guarantee |
|---|---|---|
| 1 | `os.CreateTemp("", "sofa-presigned-put-*")` | Permissions tightened to `0600` before any byte is written |
| 2 | `io.MultiWriter(file, sha256)` | Body read exactly once; digest and size computed locally |
| 3 | length/digest validation | Mismatch returns before minting: **zero HTTP requests** |
| 4 | mint PUT URL | Binds `SHA256`, `SizeBytes`, `Content-Length`, `X-Amz-Meta-Sofa-Sha256` |
| 5 | seek 0 + `HTTP PUT` | Single streaming request with declared `Content-Length` |
| 6 | `defer os.Remove` + `defer f.Close` | Removed on success and on every error path |

## 4. Error taxonomy

| Condition | Error |
|---|---|
| Invalid/empty key | `blob.ErrInvalidKey` |
| Malformed expected SHA-256 (64 lowercase hex) | `blob.ErrDigestMismatch` |
| Body digest ≠ caller digest (pre-network) | `blob.ErrDigestMismatch`, no HTTP |
| Object missing (`404`) | `blob.ErrNotFound` |
| Digest header missing/invalid on `Get` | `blob.ErrDigestMismatch` |
| Streamed bytes ≠ stored digest / expected digest | `blob.ErrDigestMismatch` (at EOF from the verifying reader) |
| `Get`/`Stat` on a key outside the `ReadKeys` grant envelope (`presigned_get_urls`), incl. an empty envelope | wraps `blob.ErrPresignerUnavailable` + "zero-credential mode requires presigned_get_urls", no mint, no HTTP |
| No `PutMinter`/`Minter` configured for `PUT` | wraps `blob.ErrPresignerUnavailable` |
| `Delete` / `DeletePrefix` on the compute plane | wraps `blob.ErrUnsupportedOperation`, no HTTP |
| Non-2xx response | error with method, key, status and truncated (4 KiB) body; URL stripped |
| Transport failure | wrapped transport error; `*url.Error` (which embeds the signed URL) is unwrapped |

## 5. Daemon task state

| Field | Meaning |
|---|---|
| `Options.BlobStore` | Optional global store (explicit `--blob-dir` / `--s3-bucket`). Non-nil always wins (backward compatible). |
| `Options.TaskBlobURLMinter` | Per-task minter factory `(runID, nodeAddr, epoch)`. `nil` disables uploads in zero-credential mode. |
| `Options.NewPresignedStore` | Optional factory override (tests inject an `httptest` client). Defaults to `presigned.New`. |
| `executeActionRequest.PresignedGetURLs` | Additive `presigned_get_urls` map for artifact bodies read by `github_pr`. |
| `taskBlobStore(...)` | Resolution helper: global store, else per-task presigned store seeded with the request URLs. |

`TaskBlobStoreFromContext(ctx)` exposes the resolved per-task store to the runner deps
provider so `artifact.Service` and `WorkerRunnerDeps.BlobStore` never reach for the global
store in zero-credential mode.
