package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	digestHeaderNib        = "X-Nib-Sha256"
	digestHeaderLegacy     = "X-Sofa-Sha256"
	digestHeaderS3         = "X-Amz-Meta-Sofa-Sha256"
	maxErrorDrainBytes     = 4 << 10
	maxGrantTokenBytes     = 32 << 10
	defaultBlobHTTPTimeout = 5 * time.Minute
)

type inputGrant struct {
	token     string
	digest    string
	ambiguous bool
}

type scopedArtifactStore struct {
	store              blob.Store
	presigner          BlobPresigner
	grantSigner        *blob.GrantSigner
	httpClient         *http.Client
	ownerNS            string
	enforceNS          bool
	legacyReadPrefixes map[string][]string
	inputGrants        map[string]inputGrant
}

var _ executor.ArtifactStore = (*scopedArtifactStore)(nil)

func newScopedArtifactStore(r *taskRuntime) *scopedArtifactStore {
	s := &scopedArtifactStore{
		store:       r.blobStore,
		ownerNS:     strings.TrimSpace(r.assign.Spec.Owner.Namespace),
		inputGrants: buildInputGrants(r.assign.Spec.Inputs),
	}
	if r.worker != nil {
		if !executor.IsNilCapability(r.worker.opts.BlobPresigner) {
			s.presigner = r.worker.opts.BlobPresigner
		}
		s.grantSigner = r.worker.opts.BlobGrantSigner
		s.httpClient = r.worker.opts.BlobHTTPClient
		s.enforceNS = r.worker.opts.EnforceNamespaceBlobKeys
		s.legacyReadPrefixes = r.worker.opts.BlobLegacyReadPrefixes
	}
	return s
}

func buildInputGrants(inputs []model.ArtifactRef) map[string]inputGrant {
	grants := make(map[string]inputGrant, len(inputs))
	for _, in := range inputs {
		if in.GrantToken == "" {
			continue
		}
		digest := strings.TrimSpace(in.Digest)
		existing, ok := grants[in.BlobKey]
		if !ok {
			grants[in.BlobKey] = inputGrant{token: in.GrantToken, digest: digest}
			continue
		}
		if existing.ambiguous {
			continue
		}
		if existing.token != in.GrantToken || existing.digest != digest {
			existing.ambiguous = true
			grants[in.BlobKey] = existing
		}
	}
	return grants
}

func (s *scopedArtifactStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, blob.ObjectMeta{}, err
	}
	if err := blob.ValidateKey(key); err != nil {
		return nil, blob.ObjectMeta{}, err
	}
	if expectedSHA256 != "" && !blob.IsValidSHA256Hex(expectedSHA256) {
		return nil, blob.ObjectMeta{}, blob.ErrDigestMismatch
	}
	keyNS, _, isNSKey := blob.ParseNamespaceKey(key)
	ownerNS := strings.TrimSpace(s.ownerNS)
	if (isNSKey && ownerNS == "") || (s.enforceNS && ownerNS == "") {
		return nil, blob.ObjectMeta{}, blob.ErrAccessDenied
	}
	if isNSKey && keyNS != ownerNS {
		return s.getCrossNamespace(ctx, key, expectedSHA256, ownerNS)
	}
	if isNSKey {
		return s.getOwnNamespace(ctx, key, expectedSHA256)
	}
	if s.enforceNS && !blob.MatchesLegacyCompatPrefix(key, s.legacyReadPrefixes[ownerNS]) {
		return nil, blob.ObjectMeta{}, blob.ErrAccessDenied
	}
	return s.getOwnNamespace(ctx, key, expectedSHA256)
}

func (s *scopedArtifactStore) getCrossNamespace(ctx context.Context, key, expectedSHA256, ownerNS string) (io.ReadCloser, blob.ObjectMeta, error) {
	grant, ok := s.inputGrants[key]
	if !ok || grant.ambiguous || grant.token == "" {
		return nil, blob.ObjectMeta{}, blob.ErrAccessDenied
	}
	if grant.digest != "" && !blob.IsValidSHA256Hex(grant.digest) {
		return nil, blob.ObjectMeta{}, blob.ErrDigestMismatch
	}
	if expectedSHA256 != "" && expectedSHA256 != grant.digest {
		return nil, blob.ObjectMeta{}, blob.ErrDigestMismatch
	}
	if expectedSHA256 == "" {
		expectedSHA256 = grant.digest
	}
	if s.presigner != nil {
		if err := verifyDistributedGrantTarget(grant.token, ownerNS); err != nil {
			return nil, blob.ObjectMeta{}, err
		}
		signed, err := s.presigner.PresignBlob(ctx, BlobPresignRequest{
			Key:        key,
			Method:     http.MethodGet,
			SHA256:     expectedSHA256,
			GrantToken: grant.token,
		})
		if err != nil {
			return nil, blob.ObjectMeta{}, err
		}
		return s.fetchPresignedGet(ctx, key, signed, expectedSHA256)
	}
	if s.store != nil {
		return s.getEmbeddedGrant(ctx, key, expectedSHA256, ownerNS, grant.token)
	}
	return nil, blob.ObjectMeta{}, ErrNoBlobStore
}

func verifyDistributedGrantTarget(token, ownerNS string) error {
	targetNS, ok := unverifiedGrantTargetNamespace(token)
	if !ok || targetNS == "" || targetNS != ownerNS {
		return fmt.Errorf("%w: blob grant target namespace does not match task owner", blob.ErrAccessDenied)
	}
	return nil
}

func unverifiedGrantTargetNamespace(token string) (string, bool) {
	payload, _, ok := strings.Cut(token, ".")
	if !ok || payload == "" || len(payload) > maxGrantTokenBytes {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil || len(raw) > maxGrantTokenBytes {
		return "", false
	}
	var claims struct {
		TargetNS string `json:"target_ns"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&claims); err != nil {
		return "", false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return "", false
	}
	if blob.ValidateKey(claims.TargetNS) != nil || strings.Contains(claims.TargetNS, "/") {
		return "", false
	}
	return claims.TargetNS, true
}

func (s *scopedArtifactStore) getEmbeddedGrant(ctx context.Context, key, expectedSHA256, ownerNS, token string) (io.ReadCloser, blob.ObjectMeta, error) {
	if s.grantSigner == nil {
		return nil, blob.ObjectMeta{}, blob.ErrAccessDenied
	}
	claims, err := s.grantSigner.Verify(token, key, ownerNS, expectedSHA256)
	if err != nil {
		if errors.Is(err, blob.ErrInvalidBlobGrant) || errors.Is(err, blob.ErrExpiredBlobGrant) {
			return nil, blob.ObjectMeta{}, fmt.Errorf("%w: %w", blob.ErrAccessDenied, err)
		}
		return nil, blob.ObjectMeta{}, err
	}
	if claims.SHA256 != "" && expectedSHA256 == "" {
		expectedSHA256 = claims.SHA256
	}
	return s.store.Get(ctx, key, expectedSHA256)
}

func (s *scopedArtifactStore) getOwnNamespace(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	if s.store != nil {
		return s.store.Get(ctx, key, expectedSHA256)
	}
	if s.presigner != nil {
		signed, err := s.presigner.PresignBlob(ctx, BlobPresignRequest{
			Key:    key,
			Method: http.MethodGet,
			SHA256: expectedSHA256,
		})
		if err != nil {
			return nil, blob.ObjectMeta{}, err
		}
		return s.fetchPresignedGet(ctx, key, signed, expectedSHA256)
	}
	return nil, blob.ObjectMeta{}, ErrNoBlobStore
}

func (s *scopedArtifactStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	if err := ctx.Err(); err != nil {
		return blob.ObjectMeta{}, err
	}
	if err := blob.ValidateKey(key); err != nil {
		return blob.ObjectMeta{}, err
	}
	keyNS, _, isNSKey := blob.ParseNamespaceKey(key)
	ownerNS := strings.TrimSpace(s.ownerNS)
	if (isNSKey && (ownerNS == "" || keyNS != ownerNS)) || (!isNSKey && s.enforceNS) {
		return blob.ObjectMeta{}, blob.ErrAccessDenied
	}
	if s.store == nil {
		return blob.ObjectMeta{}, ErrNoBlobStore
	}
	return s.store.Put(ctx, key, r, expectedSHA256)
}

func (s *scopedArtifactStore) fetchPresignedGet(ctx context.Context, key string, signed blob.PresignedURL, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	target, err := validatePresignedURL(signed.URL)
	if err != nil {
		return nil, blob.ObjectMeta{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, blob.ObjectMeta{}, errors.New("nib worker: invalid presigned blob request")
	}
	for name, value := range signed.Headers {
		req.Header.Set(name, value)
	}
	resp, err := blobDownloadHTTPClient(s.blobHTTPClient(), signed.Headers).Do(req)
	if err != nil {
		return nil, blob.ObjectMeta{}, scrubPresignedError(err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, blob.ObjectMeta{}, presignedStatusError(resp)
	}
	headerDigest, err := responseDigest(resp.Header)
	if err != nil {
		_ = resp.Body.Close()
		return nil, blob.ObjectMeta{}, err
	}
	if headerDigest != "" && expectedSHA256 != "" &&
		normalizeDigest(headerDigest) != normalizeDigest(expectedSHA256) {
		_ = resp.Body.Close()
		return nil, blob.ObjectMeta{}, blob.ErrDigestMismatch
	}
	meta := blob.ObjectMeta{Key: key, SHA256: expectedSHA256, SizeBytes: resp.ContentLength}
	if meta.SHA256 == "" {
		meta.SHA256 = headerDigest
	}
	body := &verifyingReadCloser{
		body:           resp.Body,
		hasher:         sha256.New(),
		expectedSHA256: normalizeDigest(expectedSHA256),
		headerSHA256:   normalizeDigest(headerDigest),
	}
	return body, meta, nil
}

func (s *scopedArtifactStore) blobHTTPClient() *http.Client {
	if s.httpClient != nil {
		return s.httpClient
	}
	return defaultBlobHTTPClient()
}

func validatePresignedURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, errors.New("nib worker: invalid presigned blob URL")
	}
	return parsed, nil
}

func presignedStatusError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorDrainBytes))
	_ = resp.Body.Close()
	body := string(raw)
	switch resp.StatusCode {
	case http.StatusNotFound:
		return fmt.Errorf("%w: status %d", blob.ErrNotFound, resp.StatusCode)
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w: status %d", blob.ErrAccessDenied, resp.StatusCode)
	case http.StatusBadRequest:
		if isPresignedDigestMismatch(body) {
			return fmt.Errorf("%w: status %d", blob.ErrDigestMismatch, resp.StatusCode)
		}
	}
	return fmt.Errorf("nib worker: presigned blob download failed with status %d", resp.StatusCode)
}

func isPresignedDigestMismatch(body string) bool {
	if strings.Contains(strings.ToUpper(body), "DIGEST_MISMATCH") {
		return true
	}
	var envelope struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(body), &envelope) != nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(envelope.Code), "INVALID_BLOB") {
		return false
	}
	message := strings.ToLower(envelope.Message)
	return strings.Contains(message, "digest mismatch") ||
		strings.Contains(message, "does not match verified digest")
}

func responseDigest(header http.Header) (string, error) {
	for _, name := range []string{digestHeaderNib, digestHeaderLegacy, digestHeaderS3} {
		value := strings.TrimSpace(header.Get(name))
		if value == "" {
			continue
		}
		if !blob.IsValidSHA256Hex(value) {
			return "", blob.ErrDigestMismatch
		}
		return value, nil
	}
	return "", nil
}

func scrubPresignedError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("nib worker: presigned blob download canceled: %w", context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("nib worker: presigned blob download timed out: %w", context.DeadlineExceeded)
	case errors.Is(err, blob.ErrDigestMismatch):
		return fmt.Errorf("nib worker: presigned blob digest verification failed: %w", blob.ErrDigestMismatch)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("nib worker: presigned blob download timed out: %w", context.DeadlineExceeded)
	}
	return errors.New("nib worker: presigned blob download failed")
}

func normalizeDigest(digest string) string {
	return strings.ToLower(strings.TrimSpace(digest))
}

type verifyingReadCloser struct {
	body           io.ReadCloser
	hasher         hash.Hash
	expectedSHA256 string
	headerSHA256   string
	terminalErr    error
	closed         bool
}

func (r *verifyingReadCloser) Read(p []byte) (int, error) {
	if r.terminalErr != nil {
		return 0, r.terminalErr
	}
	n, err := r.body.Read(p)
	if n > 0 {
		_, _ = r.hasher.Write(p[:n])
	}
	if err == nil {
		return n, nil
	}
	r.terminalErr = r.finalize(err)
	return n, r.terminalErr
}

func (r *verifyingReadCloser) finalize(err error) error {
	if !errors.Is(err, io.EOF) {
		return scrubPresignedError(err)
	}
	sum := hex.EncodeToString(r.hasher.Sum(nil))
	if r.expectedSHA256 != "" && sum != r.expectedSHA256 {
		return blob.ErrDigestMismatch
	}
	if r.headerSHA256 != "" && sum != r.headerSHA256 {
		return blob.ErrDigestMismatch
	}
	return io.EOF
}

func (r *verifyingReadCloser) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	if err := r.body.Close(); err != nil {
		return scrubPresignedError(err)
	}
	return nil
}

func defaultBlobHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       defaultBlobHTTPTimeout,
		CheckRedirect: safeBlobRedirect,
	}
}

func normalizeBlobHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		return defaultBlobHTTPClient()
	}
	clone := *client
	callerCheck := client.CheckRedirect
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := safeBlobRedirect(req, via); err != nil {
			return err
		}
		if callerCheck != nil {
			if err := callerCheck(req, via); err != nil {
				return err
			}
		}
		return enforceBlobRedirect(req, via, nil)
	}
	return &clone
}

func blobDownloadHTTPClient(base *http.Client, signedHeaders map[string]string) *http.Client {
	if base == nil {
		base = defaultBlobHTTPClient()
	}
	clone := *base
	clone.Jar = nil
	baseCheck := base.CheckRedirect
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if baseCheck != nil {
			if err := baseCheck(req, via); err != nil {
				return err
			}
		}
		return enforceBlobRedirect(req, via, signedHeaders)
	}
	return &clone
}

func normalizeBlobLegacyReadPrefixes(prefixes map[string][]string) (map[string][]string, error) {
	if len(prefixes) == 0 {
		return nil, nil
	}
	namespaces := make([]string, 0, len(prefixes))
	for ns := range prefixes {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	normalized := make(map[string][]string, len(prefixes))
	for _, ns := range namespaces {
		rawPrefixes := prefixes[ns]
		if blob.ValidateKey(ns) != nil || strings.Contains(ns, "/") {
			return nil, fmt.Errorf("nib worker: invalid blob legacy read namespace %q", ns)
		}
		seen := make(map[string]struct{}, len(rawPrefixes))
		list := make([]string, 0, len(rawPrefixes))
		for _, raw := range rawPrefixes {
			prefix, err := blob.ValidateLegacyCompatPrefix(raw)
			if err != nil {
				return nil, fmt.Errorf("nib worker: invalid blob legacy read prefix %q for namespace %q: %w", raw, ns, err)
			}
			if _, dup := seen[prefix]; dup {
				continue
			}
			seen[prefix] = struct{}{}
			list = append(list, prefix)
		}
		normalized[ns] = list
	}
	return normalized, nil
}

func safeBlobRedirect(req *http.Request, via []*http.Request) error {
	if err := checkBlobRedirect(req, via); err != nil {
		return err
	}
	if len(via) > 0 && originDeparted(via, req.URL) {
		stripCrossOriginHeaders(req.Header, nil)
	}
	req.Header.Del("Referer")
	return nil
}

func enforceBlobRedirect(req *http.Request, via []*http.Request, signedHeaders map[string]string) error {
	if err := checkBlobRedirect(req, via); err != nil {
		return err
	}
	if len(via) > 0 && originDeparted(via, req.URL) {
		stripCrossOriginHeaders(req.Header, signedHeaders)
	}
	req.Header.Del("Referer")
	return nil
}

func checkBlobRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("nib worker: stopped after 10 redirects")
	}
	if req == nil || req.URL == nil {
		return errors.New("nib worker: invalid blob redirect")
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return errors.New("nib worker: refusing redirect to unsupported scheme")
	}
	return nil
}

func originDeparted(via []*http.Request, dest *url.URL) bool {
	if len(via) == 0 || via[0] == nil || via[0].URL == nil || dest == nil {
		return true
	}
	origin := via[0].URL
	if !sameOrigin(origin, dest) {
		return true
	}
	for _, prior := range via[1:] {
		if prior != nil && prior.URL != nil && !sameOrigin(origin, prior.URL) {
			return true
		}
	}
	return false
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if port := u.Port(); port != "" {
		if number, err := strconv.Atoi(port); err == nil {
			return strconv.Itoa(number)
		}
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func stripCrossOriginHeaders(header http.Header, signedHeaders map[string]string) {
	if header == nil {
		return
	}
	allowed := map[string]struct{}{
		"Accept":              {},
		"Accept-Encoding":     {},
		"Accept-Language":     {},
		"Cache-Control":       {},
		"If-Match":            {},
		"If-Modified-Since":   {},
		"If-None-Match":       {},
		"If-Unmodified-Since": {},
		"Pragma":              {},
		"Range":               {},
		"User-Agent":          {},
	}
	for name := range header {
		if _, ok := allowed[http.CanonicalHeaderKey(name)]; !ok {
			delete(header, name)
		}
	}
	for _, name := range []string{"Authorization", "Cookie", "Proxy-Authorization", "Referer"} {
		deleteHeaderFold(header, name)
	}
	for name := range signedHeaders {
		deleteHeaderFold(header, name)
	}
}

func deleteHeaderFold(header http.Header, name string) {
	for key := range header {
		if strings.EqualFold(key, name) {
			delete(header, key)
		}
	}
}
