package blob

import (
	"context"
	"errors"
	"time"
)

// DefaultPresignTTL is the lifetime used by Presigner implementations when a
// caller asks for a zero or negative TTL.
const DefaultPresignTTL = 15 * time.Minute

// ErrPresignerUnavailable reports that a Store backend cannot mint presigned URLs.
// S3-backed stores implement Presigner; LocalStore deliberately does not.
var ErrPresignerUnavailable = errors.New("blob: presigner unavailable")

// PresignedURL is a short-lived, credential-free HTTP capability for a single
// object key. URLs never embed long-lived credentials.
type PresignedURL struct {
	URL       string            `json:"url"`
	Method    string            `json:"method"`
	ExpiresAt time.Time         `json:"expires_at"`
	Headers   map[string]string `json:"headers,omitempty"`
}

// Presigner mints short-lived scoped object URLs without exposing credentials.
//
// PresignGet and PresignHead sign a read/HEAD capability for key. PresignPut
// signs an upload capability that binds:
//
//   - the configured KeyPrefix (the same prefix applied by the Store);
//   - ContentLength (sizeBytes) so the body length is signed;
//   - the x-amz-meta-sofa-sha256 metadata header (sha256Hex), which is the
//     digest s3.Store.Get/Stat verify on download.
//
// PresignPut therefore requires the uploader to send exactly the declared
// digest metadata and content length, or the upload is rejected by the store.
type Presigner interface {
	PresignGet(ctx context.Context, key string, ttl time.Duration) (PresignedURL, error)
	PresignHead(ctx context.Context, key string, ttl time.Duration) (PresignedURL, error)
	PresignPut(ctx context.Context, key, sha256Hex string, sizeBytes int64, ttl time.Duration) (PresignedURL, error)
}
