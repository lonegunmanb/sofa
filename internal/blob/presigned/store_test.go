package presigned

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/blob"
)

const testDigestHeader = "X-Amz-Meta-Sofa-Sha256"

// countingMinter is a URLMinter test double that records mint calls and hands out
// configured URLs in order.
type countingMinter struct {
	mu        sync.Mutex
	getURLs   []string
	putURL    string
	expires   time.Time
	getCalls  int
	putCalls  int
	headCalls int
	putSHA    string
	putSize   int64
	mintErr   error
}

func (m *countingMinter) MintGetURL(_ context.Context, _ string) (blob.PresignedURL, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mintErr != nil {
		return blob.PresignedURL{}, m.mintErr
	}
	m.getCalls++
	idx := m.getCalls - 1
	if len(m.getURLs) == 0 {
		return blob.PresignedURL{}, errors.New("countingMinter: no get url configured")
	}
	if idx >= len(m.getURLs) {
		idx = len(m.getURLs) - 1
	}
	return blob.PresignedURL{URL: m.getURLs[idx], Method: http.MethodGet, ExpiresAt: m.expires}, nil
}

func (m *countingMinter) MintHeadURL(_ context.Context, _ string) (blob.PresignedURL, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.headCalls++
	idx := m.headCalls - 1
	if len(m.getURLs) == 0 {
		return blob.PresignedURL{}, errors.New("countingMinter: no head url configured")
	}
	if idx >= len(m.getURLs) {
		idx = len(m.getURLs) - 1
	}
	return blob.PresignedURL{URL: m.getURLs[idx], Method: http.MethodHead, ExpiresAt: m.expires}, nil
}

func (m *countingMinter) MintPutURL(_ context.Context, _ string, sha string, size int64) (blob.PresignedURL, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mintErr != nil {
		return blob.PresignedURL{}, m.mintErr
	}
	m.putCalls++
	m.putSHA = sha
	m.putSize = size
	return blob.PresignedURL{URL: m.putURL, Method: http.MethodPut, ExpiresAt: m.expires}, nil
}

func (m *countingMinter) counts() (get, put, head int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getCalls, m.putCalls, m.headCalls
}

// countingTransport counts round trips and can delegate to a real transport.
type countingTransport struct {
	inner http.RoundTripper
	mu    sync.Mutex
	n     int
}

func (c *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	inner := c.inner
	if inner == nil {
		inner = http.DefaultTransport
	}
	return inner.RoundTrip(req)
}

func (c *countingTransport) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// countingReader records how many bytes/reads the store consumes from a body.
type countingReader struct {
	r     io.Reader
	mu    sync.Mutex
	reads int
	bytes int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.mu.Lock()
	c.reads++
	c.bytes += n
	c.mu.Unlock()
	return n, err
}

func (c *countingReader) snapshot() (reads, bytesRead int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads, c.bytes
}

func newTestStore(t *testing.T, opts Options) *Store {
	t.Helper()
	store, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return store
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func tempStagingFiles(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(os.TempDir(), tempFilePattern))
	if err != nil {
		t.Fatalf("glob temp staging files: %v", err)
	}
	return paths
}

func TestPutStreamsBodyOnceAndSendsDigestMetadata(t *testing.T) {
	payload := []byte("hello presigned blob")
	wantDigest := digestOf(payload)

	var (
		mu         sync.Mutex
		hits       int
		gotCL      int64
		gotDigest  string
		gotMethod  string
		gotBodyLen int
		gotBody    []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		hits++
		gotCL = r.ContentLength
		gotDigest = r.Header.Get(testDigestHeader)
		gotMethod = r.Method
		gotBodyLen = len(body)
		gotBody = body
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	minter := &countingMinter{putURL: srv.URL + "/bucket/obj?X-Amz-Signature=deadbeef", expires: time.Now().Add(time.Hour)}
	store := newTestStore(t, Options{Minter: minter})

	before := len(tempStagingFiles(t))
	body := &countingReader{r: bytes.NewReader(payload)}
	meta, err := store.Put(context.Background(), "runs/r1/artifacts/a.zip", body, wantDigest)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if hits != 1 {
		t.Fatalf("expected exactly 1 request, got %d", hits)
	}
	if gotMethod != http.MethodPut {
		t.Fatalf("method = %s, want PUT", gotMethod)
	}
	if gotCL != int64(len(payload)) {
		t.Fatalf("Content-Length = %d, want %d", gotCL, len(payload))
	}
	if !strings.EqualFold(gotDigest, wantDigest) {
		t.Fatalf("digest header = %q, want %q", gotDigest, wantDigest)
	}
	if gotBodyLen != len(payload) || !bytes.Equal(gotBody, payload) {
		t.Fatalf("server body = %q (len %d), want %q", gotBody, gotBodyLen, payload)
	}
	reads, bytesRead := body.snapshot()
	if bytesRead != len(payload) {
		t.Fatalf("body consumed %d bytes, want %d (reads=%d)", bytesRead, len(payload), reads)
	}
	if meta.Key != "runs/r1/artifacts/a.zip" || meta.SHA256 != wantDigest || meta.SizeBytes != int64(len(payload)) {
		t.Fatalf("meta = %+v, want key/digest/size", meta)
	}
	if got, put, _ := minter.counts(); got != 0 || put != 1 {
		t.Fatalf("mint counts get=%d put=%d, want 0/1", got, put)
	}
	if minter.putSHA != wantDigest || minter.putSize != int64(len(payload)) {
		t.Fatalf("mint bound sha=%q size=%d, want %q/%d", minter.putSHA, minter.putSize, wantDigest, len(payload))
	}
	if after := len(tempStagingFiles(t)); after > before {
		t.Fatalf("temp staging files leaked: before=%d after=%d (%v)", before, after, tempStagingFiles(t))
	}
}

func TestPutPreNetworkDigestMismatchMakesNoHTTPCall(t *testing.T) {
	payload := []byte("body")
	transport := &countingTransport{}
	minter := &countingMinter{putURL: "http://127.0.0.1:1/never", expires: time.Now().Add(time.Hour)}
	store := newTestStore(t, Options{
		Minter:     minter,
		HTTPClient: &http.Client{Transport: transport},
	})

	before := len(tempStagingFiles(t))
	_, err := store.Put(context.Background(), "runs/r1/artifacts/a.zip", bytes.NewReader(payload), digestOf([]byte("other")))
	if !errors.Is(err, blob.ErrDigestMismatch) {
		t.Fatalf("err = %v, want blob.ErrDigestMismatch", err)
	}
	if calls := transport.calls(); calls != 0 {
		t.Fatalf("HTTP calls = %d, want 0", calls)
	}
	if _, put, _ := minter.counts(); put != 0 {
		t.Fatalf("PUT mint calls = %d, want 0", put)
	}
	if after := len(tempStagingFiles(t)); after > before {
		t.Fatalf("temp staging files leaked after mismatch: %v", tempStagingFiles(t))
	}
}

func TestPutRejectsInvalidInput(t *testing.T) {
	minter := &countingMinter{putURL: "http://127.0.0.1:1/never"}
	store := newTestStore(t, Options{Minter: minter})

	if _, err := store.Put(context.Background(), "", strings.NewReader("x"), ""); !errors.Is(err, blob.ErrInvalidKey) {
		t.Fatalf("empty key err = %v, want blob.ErrInvalidKey", err)
	}
	if _, err := store.Put(context.Background(), "../etc/passwd", strings.NewReader("x"), ""); !errors.Is(err, blob.ErrInvalidKey) {
		t.Fatalf("traversal key err = %v, want blob.ErrInvalidKey", err)
	}
	if _, err := store.Put(context.Background(), "runs/r1/a.zip", strings.NewReader("x"), "not-a-digest"); !errors.Is(err, blob.ErrDigestMismatch) {
		t.Fatalf("bad expected digest err = %v, want blob.ErrDigestMismatch", err)
	}
	if _, err := store.Put(context.Background(), "runs/r1/a.zip", nil, ""); err == nil {
		t.Fatal("nil reader: want error, got nil")
	}
	if _, put, _ := minter.counts(); put != 0 {
		t.Fatalf("PUT mint calls = %d, want 0", put)
	}
}

func TestPutServerErrorIncludesStatusAndCleansTempFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom: internal failure"))
	}))
	defer srv.Close()

	minter := &countingMinter{putURL: srv.URL + "/obj?sig=secret", expires: time.Now().Add(time.Hour)}
	store := newTestStore(t, Options{Minter: minter})

	before := len(tempStagingFiles(t))
	_, err := store.Put(context.Background(), "runs/r1/artifacts/a.zip", strings.NewReader("payload"), "")
	if err == nil {
		t.Fatal("want error for 500, got nil")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("err = %v, want status 500 in message", err)
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want truncated response body in message", err)
	}
	if strings.Contains(err.Error(), "sig=secret") {
		t.Fatalf("err leaked presigned URL: %v", err)
	}
	if after := len(tempStagingFiles(t)); after > before {
		t.Fatalf("temp staging files leaked after 500: %v", tempStagingFiles(t))
	}
}

func TestPutWithoutMinterFailsClosed(t *testing.T) {
	store := newTestStore(t, Options{
		HTTPClient: &http.Client{Transport: &countingTransport{}},
	})
	_, err := store.Put(context.Background(), "runs/r1/artifacts/a.zip", strings.NewReader("payload"), "")
	if !errors.Is(err, blob.ErrPresignerUnavailable) {
		t.Fatalf("err = %v, want blob.ErrPresignerUnavailable", err)
	}
}

func TestGetVerifiesStreamingDigest(t *testing.T) {
	payload := []byte("verified artifact content")
	digest := digestOf(payload)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		w.Header().Set(testDigestHeader, digest)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	store := newTestStore(t, Options{InitialGet: map[string]blob.PresignedURL{
		"runs/r1/artifacts/a.zip": {URL: srv.URL + "/obj?X-Amz-Signature=seed"},
	}})

	rc, meta, err := store.Get(context.Background(), "runs/r1/artifacts/a.zip", digest)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("body = %q, want %q", got, payload)
	}
	if meta.SHA256 != digest {
		t.Fatalf("meta.SHA256 = %q, want %q", meta.SHA256, digest)
	}
	if meta.SizeBytes != int64(len(payload)) {
		t.Fatalf("meta.SizeBytes = %d, want %d", meta.SizeBytes, len(payload))
	}
}

func TestGetCorruptedStreamReturnsDigestMismatch(t *testing.T) {
	stored := []byte("stored content")
	served := []byte("tampered content")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(testDigestHeader, digestOf(stored))
		w.Header().Set("Content-Length", "16")
		_, _ = w.Write(served)
	}))
	defer srv.Close()

	store := newTestStore(t, Options{InitialGet: map[string]blob.PresignedURL{
		"runs/r1/artifacts/a.zip": {URL: srv.URL + "/obj"},
	}})
	rc, _, err := store.Get(context.Background(), "runs/r1/artifacts/a.zip", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	defer func() { _ = rc.Close() }()
	_, err = io.ReadAll(rc)
	if !errors.Is(err, blob.ErrDigestMismatch) {
		t.Fatalf("ReadAll err = %v, want blob.ErrDigestMismatch", err)
	}
}

func TestGetMissingDigestMetadataReturnsDigestMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("content"))
	}))
	defer srv.Close()

	store := newTestStore(t, Options{InitialGet: map[string]blob.PresignedURL{
		"runs/r1/artifacts/a.zip": {URL: srv.URL + "/obj"},
	}})
	if _, _, err := store.Get(context.Background(), "runs/r1/artifacts/a.zip", ""); !errors.Is(err, blob.ErrDigestMismatch) {
		t.Fatalf("err = %v, want blob.ErrDigestMismatch", err)
	}
}

func TestGetNotFoundMapsToErrNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	store := newTestStore(t, Options{InitialGet: map[string]blob.PresignedURL{
		"runs/r1/artifacts/missing.zip": {URL: srv.URL + "/obj"},
	}})
	if _, _, err := store.Get(context.Background(), "runs/r1/artifacts/missing.zip", ""); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("err = %v, want blob.ErrNotFound", err)
	}
}

func TestGetRetriesOnceOnForbiddenWithRemintedURL(t *testing.T) {
	payload := []byte("after remint")
	digest := digestOf(payload)

	var expiredHits int
	expired := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		expiredHits++
		w.WriteHeader(http.StatusForbidden)
	}))
	defer expired.Close()
	fresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(testDigestHeader, digest)
		_, _ = w.Write(payload)
	}))
	defer fresh.Close()

	minter := &countingMinter{
		getURLs: []string{expired.URL + "/obj?sig=stale", fresh.URL + "/obj?sig=fresh"},
		expires: time.Now().Add(time.Hour),
	}
	store := newTestStore(t, Options{Minter: minter})

	rc, meta, err := store.Get(context.Background(), "runs/r1/artifacts/a.zip", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("body = %q, want %q", got, payload)
	}
	if meta.SHA256 != digest {
		t.Fatalf("meta.SHA256 = %q, want %q", meta.SHA256, digest)
	}
	get, _, _ := minter.counts()
	if get != 2 {
		t.Fatalf("mint GET calls = %d, want exactly 2 (initial + one retry)", get)
	}
	if expiredHits != 1 {
		t.Fatalf("stale URL hits = %d, want 1", expiredHits)
	}
}

func TestGetWithoutMinterOnForbiddenReportsStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	store := newTestStore(t, Options{InitialGet: map[string]blob.PresignedURL{
		"runs/r1/plan/plan.sofaplan": {URL: srv.URL + "/obj?sig=x"},
	}})
	_, _, err := store.Get(context.Background(), "runs/r1/plan/plan.sofaplan", "")
	if err == nil {
		t.Fatal("want error for 403 without minter, got nil")
	}
	if !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v, want status in message", err)
	}
	if strings.Contains(err.Error(), "sig=x") {
		t.Fatalf("err leaked presigned URL: %v", err)
	}
}

func TestGetRemintsWhenCachedURLIsInsideRefreshWindow(t *testing.T) {
	payload := []byte("refreshed")
	digest := digestOf(payload)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(testDigestHeader, digest)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	minter := &countingMinter{
		getURLs: []string{srv.URL + "/obj?minted=1"},
		expires: time.Now().Add(5 * time.Second),
	}
	store := newTestStore(t, Options{
		Minter:              minter,
		MinterRefreshWindow: 30 * time.Second,
		InitialGet: map[string]blob.PresignedURL{
			"runs/r1/artifacts/a.zip": {URL: srv.URL + "/obj?seed", ExpiresAt: time.Now().Add(5 * time.Second)},
		},
	})

	rc, _, err := store.Get(context.Background(), "runs/r1/artifacts/a.zip", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	_ = rc.Close()
	if get, _, _ := minter.counts(); get != 1 {
		t.Fatalf("mint GET calls = %d, want 1 (expiring cached URL must be reminted)", get)
	}
}

func TestStatParsesMetadata(t *testing.T) {
	digest := digestOf([]byte("upstream"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("method = %s, want HEAD", r.Method)
		}
		w.Header().Set(testDigestHeader, digest)
		w.Header().Set("Content-Length", "4096")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	minter := &countingMinter{getURLs: []string{srv.URL + "/obj"}, expires: time.Now().Add(time.Hour)}
	store := newTestStore(t, Options{Minter: minter})

	meta, err := store.Stat(context.Background(), "runs/r1/artifacts/a.zip")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if meta.SHA256 != digest {
		t.Fatalf("meta.SHA256 = %q, want %q", meta.SHA256, digest)
	}
	if meta.SizeBytes != 4096 {
		t.Fatalf("meta.SizeBytes = %d, want 4096", meta.SizeBytes)
	}
	if _, _, head := minter.counts(); head != 1 {
		t.Fatalf("HEAD mint calls = %d, want 1", head)
	}
}

func TestStatWithoutDigestHeaderReturnsEmptyDigest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "17")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	minter := &countingMinter{getURLs: []string{srv.URL + "/obj"}}
	store := newTestStore(t, Options{Minter: minter})

	meta, err := store.Stat(context.Background(), "runs/r1/artifacts/a.zip")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if meta.SHA256 != "" {
		t.Fatalf("meta.SHA256 = %q, want empty (never fabricate a digest)", meta.SHA256)
	}
	if meta.SizeBytes != 17 {
		t.Fatalf("meta.SizeBytes = %d, want 17", meta.SizeBytes)
	}
}

func TestStatNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	minter := &countingMinter{getURLs: []string{srv.URL + "/obj"}}
	store := newTestStore(t, Options{Minter: minter})
	if _, err := store.Stat(context.Background(), "runs/r1/artifacts/missing.zip"); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("err = %v, want blob.ErrNotFound", err)
	}
}

func TestStatRequiresHeadCapableMinter(t *testing.T) {
	store := newTestStore(t, Options{Minter: getOnlyMinter{}})
	if _, err := store.Stat(context.Background(), "runs/r1/artifacts/a.zip"); !errors.Is(err, blob.ErrPresignerUnavailable) {
		t.Fatalf("err = %v, want blob.ErrPresignerUnavailable", err)
	}
}

type getOnlyMinter struct{}

func (getOnlyMinter) MintGetURL(_ context.Context, _ string) (blob.PresignedURL, error) {
	return blob.PresignedURL{URL: "http://127.0.0.1:1/never"}, nil
}

func (getOnlyMinter) MintPutURL(_ context.Context, _ string, _ string, _ int64) (blob.PresignedURL, error) {
	return blob.PresignedURL{URL: "http://127.0.0.1:1/never"}, nil
}

func TestDeleteOperationsAreUnsupportedOnComputePlane(t *testing.T) {
	transport := &countingTransport{}
	minter := &countingMinter{putURL: "http://127.0.0.1:1/never", getURLs: []string{"http://127.0.0.1:1/never"}}
	store := newTestStore(t, Options{Minter: minter, HTTPClient: &http.Client{Transport: transport}})

	if err := store.Delete(context.Background(), "runs/r1/artifacts/a.zip"); !errors.Is(err, blob.ErrUnsupportedOperation) {
		t.Fatalf("Delete err = %v, want blob.ErrUnsupportedOperation", err)
	}
	if err := store.DeletePrefix(context.Background(), "runs/r1/"); !errors.Is(err, blob.ErrUnsupportedOperation) {
		t.Fatalf("DeletePrefix err = %v, want blob.ErrUnsupportedOperation", err)
	}
	if calls := transport.calls(); calls != 0 {
		t.Fatalf("HTTP calls = %d, want 0", calls)
	}
	if get, put, head := minter.counts(); get != 0 || put != 0 || head != 0 {
		t.Fatalf("mint calls get=%d put=%d head=%d, want all 0", get, put, head)
	}
	if err := store.Delete(context.Background(), "../escape"); !errors.Is(err, blob.ErrInvalidKey) {
		t.Fatalf("invalid Delete key err = %v, want blob.ErrInvalidKey", err)
	}
}

func TestGetRejectsInvalidKeyBeforeAnyHTTP(t *testing.T) {
	transport := &countingTransport{}
	store := newTestStore(t, Options{HTTPClient: &http.Client{Transport: transport}})
	if _, _, err := store.Get(context.Background(), "", ""); !errors.Is(err, blob.ErrInvalidKey) {
		t.Fatalf("err = %v, want blob.ErrInvalidKey", err)
	}
	if calls := transport.calls(); calls != 0 {
		t.Fatalf("HTTP calls = %d, want 0", calls)
	}
}

func TestReadGrantEnvelopeFailsClosedWithoutSeed(t *testing.T) {
	transport := &countingTransport{}
	minter := &countingMinter{
		getURLs: []string{"http://127.0.0.1:1/never"},
		putURL:  "http://127.0.0.1:1/never",
	}
	store := newTestStore(t, Options{
		Minter:     minter,
		PutMinter:  minter,
		HTTPClient: &http.Client{Transport: transport},
		ReadKeys:   map[string]struct{}{},
	})

	_, _, err := store.Get(context.Background(), "runs/r1/plan/plan.sofaplan", "")
	if !errors.Is(err, blob.ErrPresignerUnavailable) {
		t.Fatalf("Get err = %v, want blob.ErrPresignerUnavailable", err)
	}
	if !strings.Contains(err.Error(), "zero-credential mode requires presigned_get_urls") {
		t.Fatalf("Get err = %v, want the zero-credential explanation", err)
	}
	if _, err := store.Stat(context.Background(), "runs/r1/plan/plan.sofaplan"); !errors.Is(err, blob.ErrPresignerUnavailable) {
		t.Fatalf("Stat err = %v, want blob.ErrPresignerUnavailable", err)
	}
	if calls := transport.calls(); calls != 0 {
		t.Fatalf("HTTP calls = %d, want 0 (grant rejection is pre-network)", calls)
	}
	if get, put, head := minter.counts(); get != 0 || put != 0 || head != 0 {
		t.Fatalf("mint calls get=%d put=%d head=%d, want all 0 (an ungranted key must never mint)", get, put, head)
	}
}

func TestReadGrantEnvelopeAllowsSeededKeysOnly(t *testing.T) {
	payload := []byte("granted payload")
	digest := digestOf(payload)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(testDigestHeader, digest)
		w.Header().Set("Content-Length", "15")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	seedKey := "runs/r1/imports/granted.zip"
	minter := &countingMinter{
		getURLs: []string{srv.URL},
		putURL:  srv.URL,
		expires: time.Now().Add(10 * time.Minute),
	}
	store := newTestStore(t, Options{
		Minter:    minter,
		PutMinter: minter,
		InitialGet: map[string]blob.PresignedURL{
			seedKey: {URL: srv.URL, Method: http.MethodGet},
		},
		ReadKeys: map[string]struct{}{seedKey: {}},
	})

	rc, meta, err := store.Get(context.Background(), seedKey, "")
	if err != nil {
		t.Fatalf("Get seeded key: %v", err)
	}
	body, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read seeded body: %v", err)
	}
	requireCloseErrFree(t, rc)
	if string(body) != string(payload) {
		t.Fatalf("body = %q, want %q", body, payload)
	}
	if meta.SHA256 != digest {
		t.Fatalf("meta.SHA256 = %q, want %q", meta.SHA256, digest)
	}
	if get, _, _ := minter.counts(); get != 0 {
		t.Fatalf("mint get calls = %d, want 0 for a fresh seeded URL", get)
	}

	if _, _, err := store.Get(context.Background(), "runs/r1/imports/other.zip", ""); !errors.Is(err, blob.ErrPresignerUnavailable) {
		t.Fatalf("Get ungranted key err = %v, want blob.ErrPresignerUnavailable", err)
	}
}

func TestPutMinterIsSeparateFromReadMinter(t *testing.T) {
	payload := []byte("write side payload")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	readMinter := &countingMinter{
		getURLs: []string{srv.URL},
		putURL:  "http://127.0.0.1:1/never",
		expires: time.Now().Add(10 * time.Minute),
	}
	putMinter := &countingMinter{putURL: srv.URL, getURLs: []string{"http://127.0.0.1:1/never"}}

	store := newTestStore(t, Options{Minter: readMinter, PutMinter: putMinter})
	if _, err := store.Put(context.Background(), "runs/r1/artifacts/a.zip", bytes.NewReader(payload), ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, put, _ := readMinter.counts(); put != 0 {
		t.Fatalf("read minter put calls = %d, want 0 (write capability must come from PutMinter)", put)
	}
	if _, put, _ := putMinter.counts(); put != 1 {
		t.Fatalf("put minter put calls = %d, want 1", put)
	}

	// A store with only a write capability is upload-only and read-only keys stay closed.
	writeOnly := newTestStore(t, Options{PutMinter: putMinter})
	if !writeOnly.SupportsPut() {
		t.Fatal("SupportsPut() = false, want true for a PutMinter-only store")
	}
	if _, _, err := writeOnly.Get(context.Background(), "runs/r1/artifacts/a.zip", ""); !errors.Is(err, blob.ErrPresignerUnavailable) {
		t.Fatalf("Get err = %v, want blob.ErrPresignerUnavailable without a read capability", err)
	}

	// Without any minter the store is read-only.
	readOnly := newTestStore(t, Options{})
	if readOnly.SupportsPut() {
		t.Fatal("SupportsPut() = true, want false without any minter")
	}
}

func requireCloseErrFree(t *testing.T, rc io.Closer) {
	t.Helper()
	if err := rc.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}
