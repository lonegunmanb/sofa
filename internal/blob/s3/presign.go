package s3

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/lonegunmanb/sofa/internal/blob"
)

// maxPresignTTL is the SigV4 limit for X-Amz-Expires (7 days).
const maxPresignTTL = 7 * 24 * time.Hour

var _ blob.Presigner = (*Store)(nil)

// PresignGet mints a credential-free GET URL for key.
func (s *Store) PresignGet(ctx context.Context, key string, ttl time.Duration) (blob.PresignedURL, error) {
	return s.presignURL(ctx, key, http.MethodGet, ttl, nil, nil)
}

// PresignHead mints a credential-free HEAD URL for key.
func (s *Store) PresignHead(ctx context.Context, key string, ttl time.Duration) (blob.PresignedURL, error) {
	return s.presignURL(ctx, key, http.MethodHead, ttl, nil, nil)
}

// PresignPut mints an upload URL binding the digest metadata header, the declared
// object size and the store's configured KeyPrefix. The size is bound twice: as
// Content-Length (signed by SigV4 only for strictly positive lengths) and as the
// always-signed x-amz-meta-sofa-size metadata header, so a zero-byte declaration is
// cryptographically bound too. The returned Headers map must be sent verbatim or the
// signature will not match.
func (s *Store) PresignPut(ctx context.Context, key, sha256Hex string, sizeBytes int64, ttl time.Duration) (blob.PresignedURL, error) {
	if err := blob.ValidateKey(key); err != nil {
		return blob.PresignedURL{}, err
	}
	if !blob.IsValidSHA256Hex(sha256Hex) {
		return blob.PresignedURL{}, fmt.Errorf("%w: sha256 must be 64 lowercase hex characters", blob.ErrDigestMismatch)
	}
	if sizeBytes < 0 {
		return blob.PresignedURL{}, fmt.Errorf("%w: sizeBytes must be non-negative", blob.ErrDigestMismatch)
	}
	sizeText := strconv.FormatInt(sizeBytes, 10)
	headers := map[string]string{
		"X-Amz-Meta-Sofa-Sha256": sha256Hex,
		"X-Amz-Meta-Sofa-Size":   sizeText,
		"Content-Length":         sizeText,
	}
	return s.presignURL(ctx, key, http.MethodPut, ttl, func(in *s3.PutObjectInput) {
		in.ContentLength = aws.Int64(sizeBytes)
		in.Metadata = map[string]string{
			metadataSHA256Key: sha256Hex,
			metadataSizeKey:   sizeText,
		}
	}, headers)
}

func (s *Store) presignURL(
	ctx context.Context,
	key, method string,
	ttl time.Duration,
	mutatePut func(*s3.PutObjectInput),
	headers map[string]string,
) (blob.PresignedURL, error) {
	if err := blob.ValidateKey(key); err != nil {
		return blob.PresignedURL{}, err
	}
	if s.presign == nil {
		return blob.PresignedURL{}, blob.ErrPresignerUnavailable
	}
	if ttl <= 0 {
		ttl = blob.DefaultPresignTTL
	}
	if ttl > maxPresignTTL {
		ttl = maxPresignTTL
	}
	expires := time.Now().Add(ttl)
	opts := func(o *s3.PresignOptions) {
		o.Expires = ttl
	}

	var (
		out *v4.PresignedHTTPRequest
		err error
	)
	switch method {
	case http.MethodGet:
		out, err = s.presign.PresignGetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(s.bucket),
			Key:    aws.String(s.s3Key(key)),
		}, opts)
	case http.MethodHead:
		out, err = s.presign.PresignHeadObject(ctx, &s3.HeadObjectInput{
			Bucket: aws.String(s.bucket),
			Key:    aws.String(s.s3Key(key)),
		}, opts)
	case http.MethodPut:
		in := &s3.PutObjectInput{
			Bucket: aws.String(s.bucket),
			Key:    aws.String(s.s3Key(key)),
		}
		if mutatePut != nil {
			mutatePut(in)
		}
		out, err = s.presign.PresignPutObject(ctx, in, opts)
	default:
		return blob.PresignedURL{}, fmt.Errorf("s3 presign: unsupported method %q", method)
	}
	if err != nil {
		return blob.PresignedURL{}, fmt.Errorf("s3 presign %s %q: %w", method, key, err)
	}

	return blob.PresignedURL{
		URL:       out.URL,
		Method:    method,
		ExpiresAt: expires,
		Headers:   headers,
	}, nil
}
