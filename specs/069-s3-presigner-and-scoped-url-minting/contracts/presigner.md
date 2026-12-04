# Contract: `blob.Presigner`

**Package**: `internal/blob`

```go
const DefaultPresignTTL = 15 * time.Minute

var ErrPresignerUnavailable = errors.New("blob: presigner unavailable")

type PresignedURL struct {
    URL       string
    Method    string
    ExpiresAt time.Time
    Headers   map[string]string
}

type Presigner interface {
    PresignGet(ctx context.Context, key string, ttl time.Duration) (PresignedURL, error)
    PresignHead(ctx context.Context, key string, ttl time.Duration) (PresignedURL, error)
    PresignPut(ctx context.Context, key, sha256Hex string, sizeBytes int64, ttl time.Duration) (PresignedURL, error)
}
```

## Behavioural requirements

1. `key` MUST satisfy `blob.ValidateKey`; violations return an error wrapping
   `blob.ErrInvalidKey`.
2. `PresignPut` MUST additionally require `blob.IsValidSHA256Hex(sha256Hex)` and
   `sizeBytes >= 0`; violations return an error wrapping `blob.ErrDigestMismatch`.
3. `ttl <= 0` selects `DefaultPresignTTL`. TTL is clamped to the SigV4 7-day maximum.
4. `PresignPut` signs:
   - `Bucket = <configured bucket>`
   - `Key = <KeyPrefix>/<key>`
   - `ContentLength = sizeBytes`
   - `Metadata = {"sofa-sha256": sha256Hex, "sofa-size": "<sizeBytes>"}`
5. `PresignPut` returns
   `Headers = {"X-Amz-Meta-Sofa-Sha256": sha256Hex, "X-Amz-Meta-Sofa-Size": "<sizeBytes>", "Content-Length": "<sizeBytes>"}`.

   The declared size is bound **twice** on purpose: SigV4 signs `content-length` only when it
   is strictly positive, so `sizeBytes == 0` would otherwise leave the declaration unbound.
   The always-signed `x-amz-meta-sofa-size` metadata header closes that gap for every
   non-negative size, including zero.
6. `PresignedURL.Method` is the signed HTTP verb. `ExpiresAt = now + ttl`.
7. No credential material is ever returned.
8. A store built without a concrete `*s3.Client` returns `ErrPresignerUnavailable`.
9. `LocalStore` does **not** implement `Presigner`.

## Compatibility test

`s3.Store.Get` / `Stat` require `x-amz-meta-sofa-sha256`. The presign test asserts that the
decoded `X-Amz-SignedHeaders` of a `PresignPut` URL contains `x-amz-meta-sofa-sha256`,
`x-amz-meta-sofa-size`, and (for positive sizes) `content-length`.

`TestStore_PresignPutBindsZeroLengthSize` is the zero-byte regression: for `sizeBytes == 0`
the signed headers still contain `x-amz-meta-sofa-size`, `content-length` is absent (the
documented SDK behaviour that motivates the extra metadata), and a same-second presign pair
for sizes `0` and `1` yields different signatures, proving the declared size participates in
the signature.
