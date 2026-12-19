package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
)

const maxArtifactPreviewBlobBytes = artifact.DefaultMaxTotalBytes + (64 << 20)

var errArtifactBlobUnavailable = errors.New("server: artifact blob source unavailable")

// NibBlobPresigner is the optional nib/client capability used to read artifact blobs
// from a remote nib work plane when the control plane has no local copy.
type NibBlobPresigner interface {
	PresignBlob(ctx context.Context, req nibclient.PresignBlobRequest) (*nibclient.PresignBlobResponse, error)
}

type artifactBlobSource struct {
	store     blob.Store
	presigner NibBlobPresigner
	client    *http.Client
}

func (s *Server) artifactBlobSource() artifactBlobSource {
	src := artifactBlobSource{client: &http.Client{Timeout: time.Minute}}
	if s == nil {
		return src
	}
	src.store = s.cfg.BlobStore
	if presigner, ok := s.cfg.NibClient.(NibBlobPresigner); ok {
		src.presigner = presigner
	}
	if src.presigner == nil {
		if proxy := s.nibProxy(); proxy != nil {
			if presigner, ok := proxy.client.(NibBlobPresigner); ok {
				src.presigner = presigner
			}
		}
	}
	return src
}

// hasArtifactBlobSource reports whether at least one artifact blob reader
// (local store or remote nib presigner) is configured.
func (s *Server) hasArtifactBlobSource() bool {
	src := s.artifactBlobSource()
	return src.store != nil || src.presigner != nil
}

// readArtifactBlob reads one artifact blob from the local store, falling back to a
// short-lived presigned GET against the remote nib work plane when the local store
// does not hold the object.
func (s *Server) readArtifactBlob(ctx context.Context, blobKey, expectedSHA256 string) ([]byte, error) {
	src := s.artifactBlobSource()
	if src.store == nil && src.presigner == nil {
		return nil, errArtifactBlobUnavailable
	}
	if src.store != nil {
		data, err := readLocalArtifactBlob(ctx, src.store, blobKey, expectedSHA256)
		if err == nil {
			return data, nil
		}
		if !errors.Is(err, blob.ErrNotFound) || src.presigner == nil {
			return nil, err
		}
	}
	return src.readRemoteArtifactBlob(ctx, blobKey, expectedSHA256)
}

func readLocalArtifactBlob(ctx context.Context, store blob.Store, blobKey, expectedSHA256 string) ([]byte, error) {
	rc, _, err := store.Get(ctx, blobKey, expectedSHA256)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	data, readErr := io.ReadAll(rc)
	if readErr != nil {
		return nil, readErr
	}
	return data, nil
}

func (s artifactBlobSource) readRemoteArtifactBlob(ctx context.Context, blobKey, expectedSHA256 string) ([]byte, error) {
	expected := strings.TrimSpace(expectedSHA256)
	if expected != "" && !blob.IsValidSHA256Hex(expected) {
		return nil, fmt.Errorf("%w: invalid expected sha256 %q", blob.ErrDigestMismatch, expectedSHA256)
	}
	presign, err := s.presigner.PresignBlob(ctx, nibclient.PresignBlobRequest{
		Key:    blobKey,
		Method: http.MethodGet,
		SHA256: expected,
	})
	if err != nil {
		if isNibBlobNotFound(err) {
			return nil, fmt.Errorf("%w: %w", blob.ErrNotFound, err)
		}
		return nil, fmt.Errorf("presign artifact blob %q: %w", blobKey, err)
	}
	if presign == nil || strings.TrimSpace(presign.URL) == "" {
		return nil, fmt.Errorf("presign artifact blob %q: empty URL", blobKey)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, presign.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("build remote artifact blob request %q: invalid signed URL", blobKey)
	}
	for key, value := range presign.Headers {
		req.Header.Set(key, value)
	}
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch remote artifact blob %q: remote fetch failed", blobKey)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: remote artifact blob %q", blob.ErrNotFound, blobKey)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("fetch remote artifact blob %q: status %d", blobKey, resp.StatusCode)
	}
	if resp.ContentLength > maxArtifactPreviewBlobBytes {
		return nil, fmt.Errorf("remote artifact blob %q exceeds preview size limit", blobKey)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArtifactPreviewBlobBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read remote artifact blob %q: remote read failed", blobKey)
	}
	if int64(len(data)) > maxArtifactPreviewBlobBytes {
		return nil, fmt.Errorf("remote artifact blob %q exceeds preview size limit", blobKey)
	}
	if expected != "" {
		sum := sha256.Sum256(data)
		actual := hex.EncodeToString(sum[:])
		if !strings.EqualFold(actual, expected) {
			return nil, fmt.Errorf("%w: expected %s, got %s", blob.ErrDigestMismatch, expected, actual)
		}
	}
	return data, nil
}

func (s artifactBlobSource) httpClient() *http.Client {
	if s.client != nil {
		return s.client
	}
	return &http.Client{Timeout: time.Minute}
}

func isNibBlobNotFound(err error) bool {
	var apiErr *nibclient.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}
