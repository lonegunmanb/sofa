# Data Model: Control-Plane S3 Presigner and Scoped Blob URL Minting

## `blob.PresignedURL`

```go
type PresignedURL struct {
    URL       string
    Method    string            // "GET" | "HEAD" | "PUT"
    ExpiresAt time.Time
    Headers   map[string]string // required client headers; nil/empty for GET/HEAD
}
```

Invariants: `Headers` never contain credentials; `ExpiresAt` equals `now + ttl`.

## `blob.Presigner`

```go
type Presigner interface {
    PresignGet(ctx context.Context, key string, ttl time.Duration) (PresignedURL, error)
    PresignHead(ctx context.Context, key string, ttl time.Duration) (PresignedURL, error)
    PresignPut(ctx context.Context, key, sha256Hex string, sizeBytes int64, ttl time.Duration) (PresignedURL, error)
}
```

`ttl <= 0` means `blob.DefaultPresignTTL` (15 minutes). `ErrPresignerUnavailable` is returned
by an S3 store created without a concrete client.

## `node.MintScopedBlobURLReq`

| Field | Type | JSON | Notes |
| --- | --- | --- | --- |
| `Epoch` | `uint64` | `epoch` | Caller's execution epoch; must equal the actor's `CurrentEpoch` and be non-zero |
| `Method` | `string` | `method` | `GET`, `HEAD`, or `PUT` (case-insensitive); empty or any other verb is denied with `BLOB_INVALID_KEY` |
| `Key` | `string` | `key` | Object key, validated with `blob.ValidateKey` |
| `SHA256` | `string` | `sha256,omitempty` | Required for `PUT`; 64-char lowercase hex |
| `SizeBytes` | `int64` | `size_bytes,omitempty` | Required for `PUT`; must be `>= 0` |
| `TTLSeconds` | `int64` | `ttl_seconds,omitempty` | `<= 0` means 15 minutes; clamped to the SigV4 7-day maximum **in seconds** before duration conversion (no overflow) |

## `node.MintScopedBlobURLResp`

| Field | Type | JSON | Notes |
| --- | --- | --- | --- |
| `OK` | `bool` | `ok` | Minted successfully |
| `StaleEpoch` | `bool` | `stale_epoch,omitempty` | Epoch fence tripped |
| `ErrorCode` | `string` | `error_code,omitempty` | `STALE_EPOCH`, `BLOB_INVALID_KEY`, `BLOB_DIGEST_MISMATCH`, `PRESIGN_UNAVAILABLE` |
| `ErrorMessage` | `string` | `error_message,omitempty` | Human-readable detail |
| `URL` | `string` | `url,omitempty` | Presigned URL |
| `Method` | `string` | `method,omitempty` | Signed method |
| `ExpiresAt` | `time.Time` | `expires_at,omitempty` | Expiry timestamp |
| `Headers` | `map[string]string` | `headers,omitempty` | Required headers (PUT only) |

## Request-struct additions

| Struct | Field | Type | JSON |
| --- | --- | --- | --- |
| `daemon.StartNodeRequest` | `PresignedGetURLs` | `map[string]string` | `presigned_get_urls,omitempty` |
| `daemon.RunMergeCandidateRequest` | `PresignedGetURLs` | `map[string]string` | `presigned_get_urls,omitempty` |

Map keys are exact blob object keys, values are short-lived SigV4 GET URLs.

## Actor options additions

| Struct | Field | Type |
| --- | --- | --- |
| `node.Options` | `BlobStore` | `blob.Store` |
| `node.NodeActor` | `blobStore` | `blob.Store` |
| `merge.Options` | `BlobStore` | `blob.Store` |
| `merge.MergeActor` | `blobStore` | `blob.Store` |

## Allow-list (host-enforced)

`PUT` allowed:

1. `daemon.NodeLogBlobKey(state.RunID, state.NodeAddr, req.Epoch)`.
2. `runs/<sanitized_run>/artifacts/<art_id>.zip` (single safe segment).
3. `runs/<sanitized_run>/checkpoints/<node_key>/seq-NNNNNN-e<E>-artifacts.zip` where `E == req.Epoch`
   and `NNNNNN` is **exactly six decimal digits** (`internal/checkpoint` emits `seq-%06d`); any other
   sequence width is denied with `BLOB_INVALID_KEY`.

`GET` / `HEAD` allowed:

1. `state.Dispatch.PlanBlobKey`.
2. Any `state.Dispatch.Imports[i].Sources[j].Artifact.BlobKey`.
3. `runs/<sanitized_run>/checkpoints/<node_key>/seq-NNNNNN-e<digits>-artifacts.zip` (`NNNNNN` is
   exactly six decimal digits) for own
   `(run, node)` at any historical epoch.

Everything else → `BLOB_INVALID_KEY`.
