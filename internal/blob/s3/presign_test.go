package s3

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ blob.Presigner = (*Store)(nil)

// failingHTTPClient proves presigning never issues a network request.
type failingHTTPClient struct{}

func (failingHTTPClient) Do(*http.Request) (*http.Response, error) {
	return nil, errors.New("presign test must not perform network I/O")
}

func newPresignTestStore(t *testing.T) *Store {
	t.Helper()
	cfg := Config{
		Bucket:          "sofa-bucket",
		Region:          "us-east-1",
		Endpoint:        "http://127.0.0.1:9000",
		KeyPrefix:       "sofa",
		AccessKeyID:     "AKIDTESTPRESIGN",
		SecretAccessKey: "secret",
		UsePathStyle:    true,
	}
	awsCfg := aws.Config{
		Region:      "us-east-1",
		Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("AKIDTESTPRESIGN", "secret", "")),
		HTTPClient:  failingHTTPClient{},
	}
	client := awss3.NewFromConfig(awsCfg, func(o *awss3.Options) {
		o.UsePathStyle = true
		o.BaseEndpoint = aws.String(cfg.Endpoint)
	})
	store, err := newStoreWithPresignClient(cfg, client, awss3.NewPresignClient(client))
	require.NoError(t, err)
	return store
}

func parsePresignURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}

func TestStore_PresignGetAndHeadContainPrefixAndSignature(t *testing.T) {
	store := newPresignTestStore(t)
	ctx := context.Background()
	key := "runs/run-1/plan/plan.sofaplan"

	before := time.Now()
	get, err := store.PresignGet(ctx, key, 0)
	require.NoError(t, err)
	assert.Equal(t, "GET", get.Method)
	assert.Contains(t, get.URL, "sofa/runs/run-1/plan/plan.sofaplan")
	getURL := parsePresignURL(t, get.URL)
	assert.NotEmpty(t, getURL.Query().Get("X-Amz-Signature"))
	assert.Equal(t, "900", getURL.Query().Get("X-Amz-Expires"))
	assert.WithinDuration(t, before.Add(blob.DefaultPresignTTL), get.ExpiresAt, 5*time.Second)
	assert.Empty(t, get.Headers, "GET must not require client headers")

	head, err := store.PresignHead(ctx, key, 5*time.Minute)
	require.NoError(t, err)
	assert.Equal(t, "HEAD", head.Method)
	assert.Contains(t, head.URL, "sofa/runs/run-1/plan/plan.sofaplan")
	headURL := parsePresignURL(t, head.URL)
	assert.Equal(t, "300", headURL.Query().Get("X-Amz-Expires"))
	assert.NotEmpty(t, headURL.Query().Get("X-Amz-Signature"))
}

func TestStore_PresignPutBindsSHA256MetadataAndContentLength(t *testing.T) {
	store := newPresignTestStore(t)
	ctx := context.Background()
	key := "runs/run-1/artifacts/art_1.zip"
	sum := strings.Repeat("a", 64)

	put, err := store.PresignPut(ctx, key, sum, 1024, 0)
	require.NoError(t, err)
	assert.Equal(t, "PUT", put.Method)
	assert.Contains(t, put.URL, "sofa/runs/run-1/artifacts/art_1.zip")
	assert.Equal(t, sum, put.Headers["X-Amz-Meta-Sofa-Sha256"])
	assert.Equal(t, "1024", put.Headers["Content-Length"])

	u := parsePresignURL(t, put.URL)
	signed := strings.Split(u.Query().Get("X-Amz-SignedHeaders"), ";")
	assert.Equal(t, "1024", put.Headers["X-Amz-Meta-Sofa-Size"])
	assert.Contains(t, signed, "x-amz-meta-sofa-sha256",
		"presigned PUT must bind the digest metadata header read by s3.Store.Get/Stat")
	assert.Contains(t, signed, "x-amz-meta-sofa-size",
		"presigned PUT must bind the declared size for every non-negative size")
	assert.Contains(t, signed, "content-length")
	assert.NotEmpty(t, u.Query().Get("X-Amz-Signature"))
	assert.Equal(t, "900", u.Query().Get("X-Amz-Expires"))
}

// presignSizeSignature returns the parsed presigned PUT for sizeBytes, ensuring the
// caller-visible X-Amz-Date is stable so two presigns are directly comparable.
func presignSizeSignature(t *testing.T, store *Store, key, sum string, sizeBytes int64) (*url.URL, blob.PresignedURL) {
	t.Helper()
	for i := 0; i < 20; i++ {
		put, err := store.PresignPut(context.Background(), key, sum, sizeBytes, 0)
		require.NoError(t, err)
		u := parsePresignURL(t, put.URL)
		if u.Query().Get("X-Amz-Date") == currentAmzDate() {
			return u, put
		}
	}
	t.Fatalf("could not obtain a stable X-Amz-Date within the retry budget")
	return nil, blob.PresignedURL{}
}

func currentAmzDate() string { return time.Now().UTC().Format("20060102T150405Z") }

// TestStore_PresignPutBindsZeroLengthSize is the QC-003 regression: SigV4 only signs
// Content-Length when it is strictly positive, so a zero-byte declaration must be
// bound through the always-signed x-amz-meta-sofa-size metadata header instead.
func TestStore_PresignPutBindsZeroLengthSize(t *testing.T) {
	store := newPresignTestStore(t)
	key := "runs/run-1/artifacts/empty.zip"
	sum := strings.Repeat("b", 64)

	var zeroURL *url.URL
	var zeroPut blob.PresignedURL
	for attempt := 0; attempt < 20; attempt++ {
		put, err := store.PresignPut(context.Background(), key, sum, 0, 0)
		require.NoError(t, err)
		u := parsePresignURL(t, put.URL)
		one, err := store.PresignPut(context.Background(), key, sum, 1, 0)
		require.NoError(t, err)
		oneURL := parsePresignURL(t, one.URL)
		if u.Query().Get("X-Amz-Date") != oneURL.Query().Get("X-Amz-Date") {
			continue // crossed a second boundary; retry for a directly comparable pair
		}
		zeroURL, zeroPut = u, put
		assert.NotEqual(t, u.Query().Get("X-Amz-Signature"), oneURL.Query().Get("X-Amz-Signature"),
			"declared size must participate in the signature")
		break
	}
	require.NotNil(t, zeroURL, "could not obtain a same-second presign pair within the retry budget")

	assert.Equal(t, "0", zeroPut.Headers["X-Amz-Meta-Sofa-Size"])
	assert.Equal(t, "0", zeroPut.Headers["Content-Length"])
	signed := strings.Split(zeroURL.Query().Get("X-Amz-SignedHeaders"), ";")
	assert.Contains(t, signed, "x-amz-meta-sofa-size",
		"zero-length declared size must be bound via the always-signed size metadata header")
	assert.NotContains(t, signed, "content-length",
		"precondition: SigV4 does not sign a zero Content-Length, which is why sofa-size exists")
}

func TestStore_PresignPutRejectsInvalidDigestAndSize(t *testing.T) {
	store := newPresignTestStore(t)
	ctx := context.Background()
	key := "runs/run-1/artifacts/art_1.zip"

	_, err := store.PresignPut(ctx, key, "not-a-sha256", 1, 0)
	require.ErrorIs(t, err, blob.ErrDigestMismatch)

	_, err = store.PresignPut(ctx, key, strings.ToUpper(strings.Repeat("a", 64)), 1, 0)
	require.ErrorIs(t, err, blob.ErrDigestMismatch)

	_, err = store.PresignPut(ctx, key, strings.Repeat("a", 64), -1, 0)
	require.ErrorIs(t, err, blob.ErrDigestMismatch)
}

func TestStore_PresignRejectsInvalidKeys(t *testing.T) {
	store := newPresignTestStore(t)
	ctx := context.Background()
	sum := strings.Repeat("a", 64)

	for _, key := range []string{"", "/absolute", "runs/../secret", "runs//empty", "runs/x/"} {
		_, err := store.PresignGet(ctx, key, 0)
		require.ErrorIsf(t, err, blob.ErrInvalidKey, "PresignGet(%q)", key)
		_, err = store.PresignHead(ctx, key, 0)
		require.ErrorIsf(t, err, blob.ErrInvalidKey, "PresignHead(%q)", key)
		_, err = store.PresignPut(ctx, key, sum, 1, 0)
		require.ErrorIsf(t, err, blob.ErrInvalidKey, "PresignPut(%q)", key)
	}
}

func TestStore_PresignUnavailableWithoutConcreteClient(t *testing.T) {
	cfg := Config{Bucket: "sofa-bucket"}
	store, err := newStoreWithClient(cfg, newFakeS3Client())
	require.NoError(t, err)

	_, err = store.PresignGet(context.Background(), "runs/run-1/plan/plan.sofaplan", 0)
	require.ErrorIs(t, err, blob.ErrPresignerUnavailable)
	_, err = store.PresignPut(context.Background(), "runs/run-1/artifacts/a.zip", strings.Repeat("a", 64), 1, 0)
	require.ErrorIs(t, err, blob.ErrPresignerUnavailable)
}
