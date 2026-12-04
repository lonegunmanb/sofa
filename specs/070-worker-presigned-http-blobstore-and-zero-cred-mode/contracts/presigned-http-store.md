# Contract: `presigned.Store` HTTP Method Contract

Package: `github.com/lonegunmanb/sofa/internal/blob/presigned`

```go
type URLMinter interface {
    MintGetURL(ctx context.Context, key string) (blob.PresignedURL, error)
    MintPutURL(ctx context.Context, key, sha256Hex string, sizeBytes int64) (blob.PresignedURL, error)
}

// Optional: Stat uses kind-appropriate HEAD URLs when available.
type HeadURLMinter interface {
    MintHeadURL(ctx context.Context, key string) (blob.PresignedURL, error)
}

type Options struct {
    // Minter refreshes read URLs (seeded keys only, see ReadKeys).
    Minter URLMinter
    // PutMinter signs writes; a separate capability so a read-only task cannot
    // gain upload rights. nil => falls back to Minter.
    PutMinter URLMinter
    // ReadKeys is the grant envelope from presigned_get_urls. Non-nil (including
    // empty) => any other key fails closed before mint/network. nil => no envelope.
    ReadKeys            map[string]struct{}
    HTTPClient          *http.Client
    MinterRefreshWindow time.Duration              // default 30s
    InitialGet          map[string]blob.PresignedURL
}

func New(Options) (*Store, error)
```

`*Store` implements `blob.Store` exactly: `Put`, `Get`, `Stat`, `Delete`, `DeletePrefix`.

| Method | HTTP | Verification | Errors |
|---|---|---|---|
| `Put(ctx, key, r, expectedSHA256)` | one `PUT` | validate key/expected digest; stream once to a `0600` temp file; compute SHA-256+size; reject mismatch **before** any network call; mint PUT URL through `PutMinter` (fallback `Minter`) binding digest+size; send `Content-Length` and every `PresignedURL.Header` verbatim; non-2xx => error with status + truncated body | `ErrInvalidKey`, `ErrDigestMismatch`, `ErrPresignerUnavailable` (no minter), status error |
| `Get(ctx, key, expectedSHA256)` | `GET` | **grant check first** (`ReadKeys`); cache URL; `401`/`403` => re-mint once and retry; `404` => `ErrNotFound`; require valid `x-amz-meta-sofa-sha256`; verify header vs expected; verify streamed digest at EOF | `ErrInvalidKey`, `ErrPresignerUnavailable` (ungranted key, pre-network), `ErrNotFound`, `ErrDigestMismatch`, status error |
| `Stat(ctx, key)` | `HEAD` | same grant check and URL rules; parse `Content-Length`; digest header optional (empty `SHA256`, no error) | `ErrInvalidKey`, `ErrPresignerUnavailable` (ungranted key, pre-network; also when no HEAD-capable minter), `ErrNotFound`, status error |
| `Delete(ctx, key)` | none | always denied | wraps `ErrUnsupportedOperation` |
| `DeletePrefix(ctx, prefix)` | none | always denied | wraps `ErrUnsupportedOperation` |

Notes:

- `Get` returns `(io.ReadCloser, blob.ObjectMeta, error)`. Verification happens at `EOF`;
  bytes already written to the caller's consumer are not rolled back. Callers must treat an
  `ErrDigestMismatch` from the reader as "content untrusted" (mirrors `s3.Store`).
- Zero-byte objects are allowed; `PresignPut` signs the size through
  `X-Amz-Meta-Sofa-Size` because SigV4 only signs strictly positive `Content-Length`.
- No URL, query string, or signature ever appears in an error or log line.

## Re-mint rules

1. Cached minted URL with `ExpiresAt` within `MinterRefreshWindow` of `now` => re-mint before
   the request.
2. Cached/seeded URL rejected with `401` or `403` => re-mint once (if a minter exists) and
   retry exactly once; a second failure is terminal.
3. All other statuses are terminal for that call.

## Read grant envelope (zero-credential fail-closed)

`ReadKeys` is the set of keys carried in `presigned_get_urls`. When it is non-nil, `Get` and
`Stat` reject every other key **before** minting or dialing:

```text
presigned get "<key>": key was not granted in presigned_get_urls
(zero-credential mode requires presigned_get_urls): blob: presigner unavailable
```

The error wraps `blob.ErrPresignerUnavailable`, so a task that received a plan key without a
grant fails closed instead of refreshing capability through the injected minter. `Minter` can
only *refresh* keys that were already granted; it can never widen the grant.

`SupportsPut()` reports `PutMinter != nil` (or `Minter` for single-capability stores), which is
how the daemon decides whether log/artifact uploads are possible before it tries.
