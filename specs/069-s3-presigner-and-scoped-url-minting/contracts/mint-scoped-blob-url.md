# Contract: `NodeActor.MintScopedBlobURL`

**Actor**: `NodeActor` (`internal/actor/node`)

**Clients**:
- `node.ClientStub.MintScopedBlobURL func(context.Context, *MintScopedBlobURLReq) (*MintScopedBlobURLResp, error)`
- `node.RemoteNodeControlPlane.MintScopedBlobURL(...)`

## Request

```go
type MintScopedBlobURLReq struct {
    Epoch      uint64 `json:"epoch"`
    Method     string `json:"method"`
    Key        string `json:"key"`
    SHA256     string `json:"sha256,omitempty"`
    SizeBytes  int64  `json:"size_bytes,omitempty"`
    TTLSeconds int64  `json:"ttl_seconds,omitempty"`
}
```

## Response

```go
type MintScopedBlobURLResp struct {
    OK           bool              `json:"ok"`
    StaleEpoch   bool              `json:"stale_epoch,omitempty"`
    ErrorCode    string            `json:"error_code,omitempty"`
    ErrorMessage string            `json:"error_message,omitempty"`
    URL          string            `json:"url,omitempty"`
    Method       string            `json:"method,omitempty"`
    ExpiresAt    time.Time         `json:"expires_at,omitempty"`
    Headers      map[string]string `json:"headers,omitempty"`
}
```

## Precedence (fail closed)

1. Load persisted state (errors surface as Go errors).
2. **Active-execution fence**: if `req.Epoch == 0 || req.Epoch != state.CurrentEpoch ||
   state.ManualPaused || !isActiveExecutionStatus(state.Status)` →
   `{StaleEpoch: true, ErrorCode: "STALE_EPOCH"}`. Only `RUNNING` is active execution:
   `ReportNodeOutcome` clears the lease while keeping `CurrentEpoch` for `FAILED` and
   `WAITING_HUMAN`, so a terminal-only predicate would keep minting scoped URLs for a node
   that already left active execution.
3. **Key validation**: `blob.ValidateKey(req.Key)` failure → `{ErrorCode: "BLOB_INVALID_KEY"}`.
4. **Presigner availability**: if `a.blobStore` is nil or does not implement `blob.Presigner` →
   `{ErrorCode: "PRESIGN_UNAVAILABLE"}`.
5. **Method validation**: normalize case-insensitively, then require `GET`, `HEAD`, or `PUT`;
   an empty or unsupported verb (e.g. `DELETE`, `PATCH`) → `BLOB_INVALID_KEY`. There is no
   implicit default to `GET`.
6. `PUT`: require `blob.IsValidSHA256Hex(req.SHA256)` and `req.SizeBytes >= 0`; otherwise
   `{ErrorCode: "BLOB_DIGEST_MISMATCH"}`.
7. **Allow-list** (see `data-model.md`); outside it → `{ErrorCode: "BLOB_INVALID_KEY"}`.
8. Clamp `req.TTLSeconds` to the SigV4 maximum (`7 * 24 * 3600`) **in seconds, before** the
   `time.Duration` conversion, then sign with `ttl = time.Duration(clamped) * time.Second`
   (0 → `DefaultPresignTTL`). Converting first would overflow for huge positives
   (`math.MaxInt64` seconds wraps to `-1s`), which the presigner would read as "use the
   default" instead of the 7-day cap.
9. Return `{OK: true, URL, Method, ExpiresAt, Headers}`.

## Error mapping (`RemoteNodeControlPlane`)

| Actor `ErrorCode` | Go error |
| --- | --- |
| `STALE_EPOCH` | `checkpoint.ErrStaleEpoch` |
| `BLOB_INVALID_KEY` | `blob.ErrInvalidKey` |
| `BLOB_DIGEST_MISMATCH` | `blob.ErrDigestMismatch` |
| `PRESIGN_UNAVAILABLE` | `blob.ErrPresignerUnavailable` |

The mapping reuses `mapErrorCode` wherever it already covers the code; `PRESIGN_UNAVAILABLE`
is added to the same switch.
