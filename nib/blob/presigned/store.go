package presigned

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/blob"
)

const (
	defaultMinterRefreshWindow = 30 * time.Second
	defaultHTTPTimeout         = 5 * time.Minute
	digestMetadataHeader       = "X-Amz-Meta-Sofa-Sha256"
	maxErrorSnippetBytes       = 4 << 10
	tempFilePattern            = "sofa-presigned-put-*"
)

// URLMinter mints short-lived presigned URLs for a single object key. It is
// implemented on the compute plane by the run's NodeActor control plane and
// never exposes long-lived credentials.
type URLMinter interface {
	MintGetURL(ctx context.Context, key string) (blob.PresignedURL, error)
	MintPutURL(ctx context.Context, key, sha256Hex string, sizeBytes int64) (blob.PresignedURL, error)
}

// HeadURLMinter is an optional extension implemented by minters that can sign
// HEAD requests. Stat reports blob.ErrPresignerUnavailable without it.
type HeadURLMinter interface {
	MintHeadURL(ctx context.Context, key string) (blob.PresignedURL, error)
}

// Options configures a compute-plane Store.
type Options struct {
	// Minter mints read URLs: it refreshes cached GET/HEAD capability when a seeded
	// URL is missing, near expiry, or rejected by the object store. When nil the
	// store can only read keys seeded through InitialGet.
	Minter URLMinter
	// PutMinter mints write URLs. It is a separate capability from Minter so a
	// read-only task cannot acquire upload rights by accident. When nil it falls
	// back to Minter (single-capability stores).
	PutMinter URLMinter
	// ReadKeys restricts which keys may be read at all. A non-nil set (including an
	// empty one) makes a key that was never granted in presigned_get_urls fail closed
	// with blob.ErrPresignerUnavailable before any network call or mint. nil means the
	// store imposes no grant envelope.
	ReadKeys map[string]struct{}
	// HTTPClient performs the plain HTTP transfers. Defaults to a client with a
	// 5 minute timeout.
	HTTPClient *http.Client
	// MinterRefreshWindow re-mints a cached URL that expires within this window.
	// Defaults to 30s.
	MinterRefreshWindow time.Duration
	// InitialGet seeds GET URLs handed out with the task request so the task can
	// read inputs before it is able to mint anything.
	InitialGet map[string]blob.PresignedURL
}

// Store implements blob.Store on the compute plane using plain HTTP presigned
// URLs. It never holds S3 credentials and never deletes objects.
type Store struct {
	minter        URLMinter
	putMinter     URLMinter
	headMinter    HeadURLMinter
	readKeys      map[string]struct{}
	client        *http.Client
	refreshWindow time.Duration

	mu    sync.Mutex
	cache map[string]blob.PresignedURL
}

var _ blob.Store = (*Store)(nil)

// New creates a compute-plane Store.
func New(opts Options) (*Store, error) {
	store := &Store{
		minter:        opts.Minter,
		putMinter:     opts.PutMinter,
		client:        opts.HTTPClient,
		refreshWindow: opts.MinterRefreshWindow,
		cache:         make(map[string]blob.PresignedURL),
	}
	if store.client == nil {
		store.client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	if store.refreshWindow <= 0 {
		store.refreshWindow = defaultMinterRefreshWindow
	}
	if store.putMinter == nil {
		store.putMinter = opts.Minter
	}
	if headMinter, ok := opts.Minter.(HeadURLMinter); ok {
		store.headMinter = headMinter
	}
	if opts.ReadKeys != nil {
		store.readKeys = make(map[string]struct{}, len(opts.ReadKeys))
		for _, key := range slices.Sorted(maps.Keys(opts.ReadKeys)) {
			if err := blob.ValidateKey(key); err != nil {
				return nil, err
			}
			store.readKeys[key] = struct{}{}
		}
	}

	for _, key := range slices.Sorted(maps.Keys(opts.InitialGet)) {
		cached := opts.InitialGet[key]
		if err := blob.ValidateKey(key); err != nil {
			return nil, err
		}
		if strings.TrimSpace(cached.URL) == "" {
			continue
		}
		if _, err := url.Parse(cached.URL); err != nil {
			return nil, fmt.Errorf("presigned store: invalid initial get url for %q: %w", key, err)
		}
		method := strings.ToUpper(strings.TrimSpace(cached.Method))
		if method == "" {
			method = http.MethodGet
		}
		cached.Method = method
		store.cache[cacheKey(method, key)] = cached
	}
	return store, nil
}

func cacheKey(method, key string) string { return method + " " + key }

// SupportsPut reports whether the store can upload. A store built without a write
// minter is read-only; callers that must archive data use this to fail closed instead of
// silently dropping the write.
func (s *Store) SupportsPut() bool { return s.putMinter != nil }

// checkReadGrant rejects reads of keys that the task request never granted. Reads are
// capability scoped: a missing presigned_get_urls entry is a hard failure, never an
// invitation to mint fresh read capability.
func (s *Store) checkReadGrant(key string) error {
	if s.readKeys == nil {
		return nil
	}
	if _, ok := s.readKeys[key]; ok {
		return nil
	}
	return fmt.Errorf("presigned get %q: key was not granted in presigned_get_urls (zero-credential mode requires presigned_get_urls): %w", key, blob.ErrPresignerUnavailable)
}

// Put streams r into key through a single presigned PUT. The body is buffered in
// a 0600 temp file so the digest and length are known before any network call.
func (s *Store) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	if err := checkContext(ctx); err != nil {
		return blob.ObjectMeta{}, err
	}
	if err := blob.ValidateKey(key); err != nil {
		return blob.ObjectMeta{}, err
	}
	if r == nil {
		return blob.ObjectMeta{}, fmt.Errorf("blob reader is nil")
	}
	if expectedSHA256 != "" && !blob.IsValidSHA256Hex(expectedSHA256) {
		return blob.ObjectMeta{}, fmt.Errorf("%w: invalid expected sha256 %q", blob.ErrDigestMismatch, expectedSHA256)
	}

	tmpFile, err := os.CreateTemp("", tempFilePattern)
	if err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("create staging temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}()
	// os.CreateTemp already creates 0600 files; enforce it explicitly so the mode
	// survives platforms or umasks that widen it.
	if err := tmpFile.Chmod(0o600); err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("restrict staging temp file permissions: %w", err)
	}

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmpFile, hasher), &contextReader{ctx: ctx, r: r})
	if err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("buffer stream for %q: %w", key, err)
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	if expectedSHA256 != "" && digest != expectedSHA256 {
		return blob.ObjectMeta{}, fmt.Errorf("%w: expected %s, got %s", blob.ErrDigestMismatch, expectedSHA256, digest)
	}

	minted, err := s.mintURL(ctx, key, http.MethodPut, digest, written)
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("rewind staging temp file for %q: %w", key, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, minted.URL, tmpFile)
	if err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("build presigned put request for %q: %w", key, stripURLError(err))
	}
	req.ContentLength = written
	for name, value := range minted.Headers {
		req.Header.Set(name, value)
	}
	if strings.TrimSpace(req.Header.Get(digestMetadataHeader)) == "" {
		req.Header.Set(digestMetadataHeader, digest)
	}
	if req.Header.Get("Content-Length") == "" {
		req.Header.Set("Content-Length", strconv.FormatInt(written, 10))
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("presigned put %q: %w", key, stripURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return blob.ObjectMeta{}, fmt.Errorf("presigned put %q: unexpected status %d: %s", key, resp.StatusCode, errorSnippet(resp.Body))
	}

	return blob.ObjectMeta{Key: key, SHA256: digest, SizeBytes: written}, nil
}

// Get opens a digest-verified stream for key through a presigned GET.
func (s *Store) Get(ctx context.Context, key string, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	if err := checkContext(ctx); err != nil {
		return nil, blob.ObjectMeta{}, err
	}
	if err := blob.ValidateKey(key); err != nil {
		return nil, blob.ObjectMeta{}, err
	}
	if expectedSHA256 != "" && !blob.IsValidSHA256Hex(expectedSHA256) {
		return nil, blob.ObjectMeta{}, fmt.Errorf("%w: invalid expected sha256 %q", blob.ErrDigestMismatch, expectedSHA256)
	}
	if err := s.checkReadGrant(key); err != nil {
		return nil, blob.ObjectMeta{}, err
	}

	resp, err := s.doWithRetry(ctx, key, http.MethodGet, nil)
	if err != nil {
		return nil, blob.ObjectMeta{}, err
	}
	if resp.StatusCode == http.StatusNotFound {
		discardAndClose(resp)
		return nil, blob.ObjectMeta{}, fmt.Errorf("%w: %s", blob.ErrNotFound, key)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		defer discardAndClose(resp)
		return nil, blob.ObjectMeta{}, statusError(http.MethodGet, key, resp)
	}

	storedSHA := strings.ToLower(strings.TrimSpace(resp.Header.Get(digestMetadataHeader)))
	if !blob.IsValidSHA256Hex(storedSHA) {
		discardAndClose(resp)
		return nil, blob.ObjectMeta{}, fmt.Errorf("%w: missing or invalid stored metadata sha256 %q for %q", blob.ErrDigestMismatch, storedSHA, key)
	}
	if expectedSHA256 != "" && storedSHA != expectedSHA256 {
		discardAndClose(resp)
		return nil, blob.ObjectMeta{}, fmt.Errorf("%w: metadata digest %s does not match expected %s for %q", blob.ErrDigestMismatch, storedSHA, expectedSHA256, key)
	}

	meta := blob.ObjectMeta{Key: key, SHA256: storedSHA, SizeBytes: resp.ContentLength}
	return &verifyingReadCloser{
		body:           resp.Body,
		hasher:         sha256.New(),
		key:            key,
		storedSHA256:   storedSHA,
		expectedSHA256: expectedSHA256,
	}, meta, nil
}

// Stat reads object metadata through a presigned HEAD without transferring bytes.
func (s *Store) Stat(ctx context.Context, key string) (blob.ObjectMeta, error) {
	if err := checkContext(ctx); err != nil {
		return blob.ObjectMeta{}, err
	}
	if err := blob.ValidateKey(key); err != nil {
		return blob.ObjectMeta{}, err
	}

	if err := s.checkReadGrant(key); err != nil {
		return blob.ObjectMeta{}, err
	}

	resp, err := s.doWithRetry(ctx, key, http.MethodHead, nil)
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	defer discardAndClose(resp)

	if resp.StatusCode == http.StatusNotFound {
		return blob.ObjectMeta{}, fmt.Errorf("%w: %s", blob.ErrNotFound, key)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return blob.ObjectMeta{}, statusError(http.MethodHead, key, resp)
	}

	size := resp.ContentLength
	if size < 0 {
		if raw := strings.TrimSpace(resp.Header.Get("Content-Length")); raw != "" {
			if parsed, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil {
				size = parsed
			}
		}
	}
	if size < 0 {
		size = 0
	}

	// A missing metadata digest is tolerated for Stat but never fabricated.
	digest := strings.ToLower(strings.TrimSpace(resp.Header.Get(digestMetadataHeader)))
	if !blob.IsValidSHA256Hex(digest) {
		digest = ""
	}

	return blob.ObjectMeta{Key: key, SHA256: digest, SizeBytes: size}, nil
}

// Delete is denied on the compute plane: a worker may never remove workspace objects.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := blob.ValidateKey(key); err != nil {
		return err
	}
	return fmt.Errorf("presigned store: delete %q: %w", key, blob.ErrUnsupportedOperation)
}

// DeletePrefix is denied on the compute plane: a worker may never remove workspace objects.
func (s *Store) DeletePrefix(ctx context.Context, prefix string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := blob.ValidatePrefix(prefix); err != nil {
		return err
	}
	return fmt.Errorf("presigned store: delete prefix %q: %w", prefix, blob.ErrUnsupportedOperation)
}

// doWithRetry sends one request with a fresh-or-cached URL and re-mints exactly
// once when the object store rejects the capability (401/403).
func (s *Store) doWithRetry(ctx context.Context, key, method string, mutate func(*http.Request)) (*http.Response, error) {
	minted, err := s.urlFor(ctx, key, method)
	if err != nil {
		return nil, err
	}

	resp, err := s.send(ctx, key, method, minted, mutate)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		return resp, nil
	}
	discardAndClose(resp)

	if s.minter == nil && s.headMinter == nil {
		return nil, fmt.Errorf("presigned %s %q: capability rejected with status %d and no URL minter is configured (zero-credential mode requires presigned_get_urls): %w", strings.ToLower(method), key, resp.StatusCode, blob.ErrPresignerUnavailable)
	}
	reminted, mintErr := s.mintURL(ctx, key, method, "", 0)
	if mintErr != nil {
		return nil, mintErr
	}
	return s.send(ctx, key, method, reminted, mutate)
}

func (s *Store) send(ctx context.Context, key, method string, target blob.PresignedURL, mutate func(*http.Request)) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("build presigned %s request for %q: %w", strings.ToLower(method), key, stripURLError(err))
	}
	for name, value := range target.Headers {
		req.Header.Set(name, value)
	}
	if mutate != nil {
		mutate(req)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("presigned %s %q: %w", strings.ToLower(method), key, stripURLError(err))
	}
	return resp, nil
}

func (s *Store) urlFor(ctx context.Context, key, method string) (blob.PresignedURL, error) {
	cached, ok := s.cachedURL(method, key)
	if ok && s.isFresh(cached) {
		return cached, nil
	}
	return s.mintURL(ctx, key, method, "", 0)
}

func (s *Store) cachedURL(method, key string) (blob.PresignedURL, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cached, ok := s.cache[cacheKey(method, key)]
	return cached, ok
}

func (s *Store) isFresh(cached blob.PresignedURL) bool {
	if strings.TrimSpace(cached.URL) == "" {
		return false
	}
	if cached.ExpiresAt.IsZero() {
		// Seeded URLs carry no expiry; they are used until the object store
		// rejects them, which triggers a single re-mint.
		return true
	}
	return time.Now().Add(s.refreshWindow).Before(cached.ExpiresAt)
}

func (s *Store) mintURL(ctx context.Context, key, method, sha256Hex string, sizeBytes int64) (blob.PresignedURL, error) {
	if err := checkContext(ctx); err != nil {
		return blob.PresignedURL{}, err
	}

	var (
		minted blob.PresignedURL
		err    error
	)
	switch method {
	case http.MethodGet:
		if s.minter == nil {
			return blob.PresignedURL{}, fmt.Errorf("presigned get %q: no URL minter and no seeded presigned_get_urls entry (zero-credential mode requires presigned_get_urls): %w", key, blob.ErrPresignerUnavailable)
		}
		minted, err = s.minter.MintGetURL(ctx, key)
	case http.MethodPut:
		if s.putMinter == nil {
			return blob.PresignedURL{}, fmt.Errorf("presigned put %q: no URL minter configured (zero-credential mode cannot mint upload URLs): %w", key, blob.ErrPresignerUnavailable)
		}
		minted, err = s.putMinter.MintPutURL(ctx, key, sha256Hex, sizeBytes)
	case http.MethodHead:
		if s.headMinter == nil {
			return blob.PresignedURL{}, fmt.Errorf("presigned head %q: %w", key, blob.ErrPresignerUnavailable)
		}
		minted, err = s.headMinter.MintHeadURL(ctx, key)
	default:
		return blob.PresignedURL{}, fmt.Errorf("presigned %q: unsupported method %q", key, method)
	}
	if err != nil {
		return blob.PresignedURL{}, fmt.Errorf("mint %s url for %q: %w", strings.ToLower(method), key, err)
	}
	if strings.TrimSpace(minted.URL) == "" {
		return blob.PresignedURL{}, fmt.Errorf("mint %s url for %q: minter returned an empty url", strings.ToLower(method), key)
	}
	if strings.TrimSpace(minted.Method) == "" {
		minted.Method = method
	}

	s.mu.Lock()
	s.cache[cacheKey(method, key)] = minted
	s.mu.Unlock()

	return minted, nil
}

// errorSnippet returns a bounded, single-line copy of a response body for error messages.
func errorSnippet(body io.Reader) string {
	raw, err := io.ReadAll(io.LimitReader(body, maxErrorSnippetBytes))
	if err != nil {
		return ""
	}
	snippet := strings.TrimSpace(string(raw))
	if len(snippet) > maxErrorSnippetBytes {
		snippet = snippet[:maxErrorSnippetBytes]
	}
	return snippet
}

func statusError(method, key string, resp *http.Response) error {
	return fmt.Errorf("presigned %s %q: unexpected status %d: %s", strings.ToLower(method), key, resp.StatusCode, errorSnippet(resp.Body))
}

func discardAndClose(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorSnippetBytes))
	_ = resp.Body.Close()
}

// stripURLError removes the signed URL that net/http embeds in *url.Error so
// capability tokens never leak into logs or task errors.
func stripURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err
	}
	return err
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *contextReader) Read(p []byte) (int, error) {
	if err := checkContext(c.ctx); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// verifyingReadCloser verifies the full stream against the stored metadata
// digest (and the caller's expected digest) at io.EOF. Bytes already handed to
// the caller are not rolled back; callers must discard content when the
// returned error is blob.ErrDigestMismatch.
type verifyingReadCloser struct {
	body           io.ReadCloser
	hasher         hash.Hash
	key            string
	storedSHA256   string
	expectedSHA256 string
	verified       bool
}

func (v *verifyingReadCloser) Read(p []byte) (int, error) {
	n, err := v.body.Read(p)
	if n > 0 {
		_, _ = v.hasher.Write(p[:n])
	}
	if errors.Is(err, io.EOF) && !v.verified {
		v.verified = true
		actual := hex.EncodeToString(v.hasher.Sum(nil))
		if actual != v.storedSHA256 {
			return n, fmt.Errorf("%w: stream digest %s does not match stored %s for %q", blob.ErrDigestMismatch, actual, v.storedSHA256, v.key)
		}
		if v.expectedSHA256 != "" && actual != v.expectedSHA256 {
			return n, fmt.Errorf("%w: stream digest %s does not match expected %s for %q", blob.ErrDigestMismatch, actual, v.expectedSHA256, v.key)
		}
	}
	return n, err
}

func (v *verifyingReadCloser) Close() error { return v.body.Close() }
