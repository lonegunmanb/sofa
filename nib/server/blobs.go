package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/client"
)

const (
	maxBlobPresignTTL  = 24 * time.Hour
	maxBlobRequestSize = 1 << 20
	blobPathPrefix     = "/api/v1/blobs/"
	blobPresignPath    = "/api/v1/blobs/presign"
)

var (
	errBlobSizeMismatch      = errors.New("nib server: blob size does not match presigned capability")
	errInvalidBlobCapability = errors.New("nib server: invalid blob capability")
	errExpiredBlobCapability = errors.New("nib server: expired blob capability")
)

type blobCapability struct {
	Method    string `json:"m"`
	Key       string `json:"k"`
	ExpiresAt int64  `json:"e"`
	SHA256    string `json:"s,omitempty"`
	SizeBytes int64  `json:"z"`
}

type blobCapabilitySigner struct {
	key   []byte
	clock func() time.Time
}

func newBlobCapabilitySigner(explicit []byte, apiToken string, clock func() time.Time) (*blobCapabilitySigner, error) {
	key := append([]byte(nil), explicit...)
	if len(key) == 0 {
		if strings.TrimSpace(apiToken) != "" {
			sum := sha256.Sum256([]byte("nib-blob-capability:" + apiToken))
			key = sum[:]
		} else {
			key = make([]byte, 32)
			if _, err := rand.Read(key); err != nil {
				return nil, fmt.Errorf("nib server: generate blob signing key: %w", err)
			}
		}
	}
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &blobCapabilitySigner{key: key, clock: clock}, nil
}

func (s *blobCapabilitySigner) mint(cap blobCapability) (string, error) {
	payload, err := json.Marshal(cap)
	if err != nil {
		return "", fmt.Errorf("nib server: encode blob capability: %w", err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	sig := base64.RawURLEncoding.EncodeToString(s.sign(payload))
	return encoded + "." + sig, nil
}

func (s *blobCapabilitySigner) sign(payload []byte) []byte {
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write(payload)
	return mac.Sum(nil)
}

func (s *blobCapabilitySigner) verify(token string) (blobCapability, error) {
	if s == nil || strings.TrimSpace(token) == "" {
		return blobCapability{}, errInvalidBlobCapability
	}
	rawPayload, rawSig, ok := strings.Cut(token, ".")
	if !ok || rawPayload == "" || rawSig == "" {
		return blobCapability{}, errInvalidBlobCapability
	}
	payload, err := base64.RawURLEncoding.DecodeString(rawPayload)
	if err != nil {
		return blobCapability{}, errInvalidBlobCapability
	}
	sig, err := base64.RawURLEncoding.DecodeString(rawSig)
	if err != nil {
		return blobCapability{}, errInvalidBlobCapability
	}
	if !hmac.Equal(sig, s.sign(payload)) {
		return blobCapability{}, errInvalidBlobCapability
	}
	var cap blobCapability
	if err := json.Unmarshal(payload, &cap); err != nil {
		return blobCapability{}, errInvalidBlobCapability
	}
	if cap.Method == "" || cap.Key == "" {
		return blobCapability{}, errInvalidBlobCapability
	}
	if s.clock().UnixNano() > cap.ExpiresAt {
		return blobCapability{}, errExpiredBlobCapability
	}
	return cap, nil
}

func (s *Server) handleBlobPath(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == blobPresignPath && r.Method == http.MethodPost {
		principal, ok := s.authenticateBearer(r)
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
			return
		}
		r = r.WithContext(withAuthPrincipal(r.Context(), principal))
		s.handlePresignBlob(w, r)
		return
	}
	s.handleBlobObject(w, r)
}

func (s *Server) handlePresignBlob(w http.ResponseWriter, r *http.Request) {
	if s.cfg.BlobStore == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "BLOB_STORE_UNAVAILABLE", "blob store is not configured")
		return
	}
	var req client.PresignBlobRequest
	if !decodeJSONBody(w, r, &req, maxBlobRequestSize) {
		return
	}
	if err := normalizePresignRequest(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_BLOB_REQUEST", err.Error())
		return
	}
	if req.Method == http.MethodPut && !s.requireMutateRole(w, r) {
		return
	}
	ttl := s.resolveBlobPresignTTL(req.TTL)
	resp, err := s.presignBlob(r, req, ttl)
	if err != nil {
		writeBlobError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func normalizePresignRequest(req *client.PresignBlobRequest) error {
	if err := blob.ValidateKey(req.Key); err != nil {
		return err
	}
	req.Method = strings.ToUpper(strings.TrimSpace(req.Method))
	if req.Method == "" {
		req.Method = http.MethodGet
	}
	req.SHA256 = strings.TrimSpace(req.SHA256)
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		if req.SHA256 != "" && !blob.IsValidSHA256Hex(req.SHA256) {
			return fmt.Errorf("%w: sha256 must be 64 lowercase hex characters", blob.ErrDigestMismatch)
		}
		return nil
	case http.MethodPut:
		if !blob.IsValidSHA256Hex(req.SHA256) {
			return fmt.Errorf("%w: sha256 must be 64 lowercase hex characters", blob.ErrDigestMismatch)
		}
		if req.SizeBytes < 0 {
			return fmt.Errorf("%w: size_bytes must be non-negative", blob.ErrDigestMismatch)
		}
		return nil
	default:
		return fmt.Errorf("unsupported blob method %q", req.Method)
	}
}

func (s *Server) resolveBlobPresignTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		ttl = s.cfg.BlobPresignTTL
	}
	if ttl <= 0 {
		ttl = blob.DefaultPresignTTL
	}
	if ttl > maxBlobPresignTTL {
		return maxBlobPresignTTL
	}
	return ttl
}

func (s *Server) presignBlob(r *http.Request, req client.PresignBlobRequest, ttl time.Duration) (client.PresignBlobResponse, error) {
	if presigner, ok := s.cfg.BlobStore.(blob.Presigner); ok {
		return presignWithStore(r.Context(), presigner, req, ttl)
	}
	return s.presignLocal(r, req, ttl)
}

func presignWithStore(ctx context.Context, presigner blob.Presigner, req client.PresignBlobRequest, ttl time.Duration) (client.PresignBlobResponse, error) {
	var signed blob.PresignedURL
	var err error
	switch req.Method {
	case http.MethodGet:
		signed, err = presigner.PresignGet(ctx, req.Key, ttl)
	case http.MethodHead:
		signed, err = presigner.PresignHead(ctx, req.Key, ttl)
	default:
		signed, err = presigner.PresignPut(ctx, req.Key, req.SHA256, req.SizeBytes, ttl)
	}
	if err != nil {
		return client.PresignBlobResponse{}, err
	}
	method := signed.Method
	if method == "" {
		method = req.Method
	}
	return client.PresignBlobResponse{
		URL:       signed.URL,
		Method:    method,
		ExpiresAt: signed.ExpiresAt,
		Headers:   signed.Headers,
	}, nil
}

func (s *Server) presignLocal(r *http.Request, req client.PresignBlobRequest, ttl time.Duration) (client.PresignBlobResponse, error) {
	expires := s.cfg.Clock().Add(ttl)
	cap := blobCapability{
		Method:    req.Method,
		Key:       req.Key,
		ExpiresAt: expires.UnixNano(),
		SHA256:    req.SHA256,
		SizeBytes: -1,
	}
	if req.Method == http.MethodPut {
		cap.SizeBytes = req.SizeBytes
	}
	token, err := s.blobSigner.mint(cap)
	if err != nil {
		return client.PresignBlobResponse{}, err
	}
	target := publicURL(r)
	target.Path = blobPathPrefix + req.Key
	query := target.Query()
	query.Set("cap", token)
	target.RawQuery = query.Encode()
	return client.PresignBlobResponse{URL: target.String(), Method: req.Method, ExpiresAt: expires}, nil
}

func publicURL(r *http.Request) url.URL {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = "127.0.0.1"
	}
	return url.URL{Scheme: scheme, Host: host}
}

func (s *Server) handleBlobObject(w http.ResponseWriter, r *http.Request) {
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPut {
		writeAPIError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}
	if s.cfg.BlobStore == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "BLOB_STORE_UNAVAILABLE", "blob store is not configured")
		return
	}
	key := strings.TrimPrefix(r.URL.Path, blobPathPrefix)
	if key == "" || blob.ValidateKey(key) != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_BLOB_KEY", "invalid blob key")
		return
	}
	cap, err := s.blobSigner.verify(q.Get("cap"))
	if err != nil || cap.Method != r.Method || cap.Key != key {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "invalid or expired blob capability")
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.serveBlobGet(w, r, key, cap)
	case http.MethodHead:
		s.serveBlobHead(w, r, key, cap)
	default:
		s.serveBlobPut(w, r, key, cap)
	}
}

func (s *Server) serveBlobGet(w http.ResponseWriter, r *http.Request, key string, cap blobCapability) {
	rc, meta, err := s.cfg.BlobStore.Get(r.Context(), key, cap.SHA256)
	if err != nil {
		writeBlobError(w, err)
		return
	}
	defer func() { _ = rc.Close() }()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(meta.SizeBytes, 10))
	w.Header().Set("X-Nib-Sha256", meta.SHA256)
	// compat: legacy sofa digest header kept alongside the nib header
	w.Header().Set("X-Sofa-Sha256", meta.SHA256)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (s *Server) serveBlobHead(w http.ResponseWriter, r *http.Request, key string, cap blobCapability) {
	meta, err := s.cfg.BlobStore.Stat(r.Context(), key)
	if err != nil {
		writeBlobError(w, err)
		return
	}
	if cap.SHA256 != "" && meta.SHA256 != cap.SHA256 {
		writeAPIError(w, http.StatusBadRequest, "DIGEST_MISMATCH", "stored digest does not match presigned capability")
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(meta.SizeBytes, 10))
	w.Header().Set("X-Nib-Sha256", meta.SHA256)
	// compat: legacy sofa digest header kept alongside the nib header
	w.Header().Set("X-Sofa-Sha256", meta.SHA256)
	w.WriteHeader(http.StatusOK)
}

func (s *Server) serveBlobPut(w http.ResponseWriter, r *http.Request, key string, cap blobCapability) {
	if cap.SizeBytes < 0 {
		writeAPIError(w, http.StatusBadRequest, "INVALID_BLOB_CAPABILITY", "upload capability has no size binding")
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != cap.SizeBytes {
		writeAPIError(w, http.StatusBadRequest, "SIZE_MISMATCH", "content length does not match presigned size")
		return
	}
	reader := &exactLengthReader{r: r.Body, remaining: cap.SizeBytes}
	meta, err := s.cfg.BlobStore.Put(r.Context(), key, reader, cap.SHA256)
	if err != nil {
		writeBlobError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meta)
}

type exactLengthReader struct {
	r          io.Reader
	remaining  int64
	eofChecked bool
}

func (e *exactLengthReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if e.remaining == 0 {
		return e.checkEOF()
	}
	if int64(len(p)) > e.remaining {
		p = p[:e.remaining]
	}
	n, err := e.r.Read(p)
	e.remaining -= int64(n)
	if n == 0 && err == nil {
		return 0, io.ErrNoProgress
	}
	if errors.Is(err, io.EOF) && e.remaining > 0 {
		if n > 0 {
			return n, nil
		}
		return 0, errBlobSizeMismatch
	}
	return n, err
}

func (e *exactLengthReader) checkEOF() (int, error) {
	if e.eofChecked {
		return 0, io.EOF
	}
	var probe [1]byte
	n, err := e.r.Read(probe[:])
	e.eofChecked = true
	if n > 0 {
		return 0, errBlobSizeMismatch
	}
	if err == nil {
		return 0, io.ErrNoProgress
	}
	if !errors.Is(err, io.EOF) {
		return 0, err
	}
	return 0, io.EOF
}

func writeBlobError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, blob.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "BLOB_NOT_FOUND", "blob not found")
	case errors.Is(err, blob.ErrDigestMismatch), errors.Is(err, blob.ErrInvalidKey), errors.Is(err, errBlobSizeMismatch):
		writeAPIError(w, http.StatusBadRequest, "INVALID_BLOB", err.Error())
	default:
		writeAPIError(w, http.StatusInternalServerError, "BLOB_ERROR", err.Error())
	}
}
