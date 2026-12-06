package uidemo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/internal/blob"
)

type memBlobEntry struct {
	data []byte
	meta blob.ObjectMeta
}

// MemBlobStore is a thread-safe in-memory implementation of blob.Store with SHA-256 verification.
type MemBlobStore struct {
	mu      sync.RWMutex
	entries map[string]memBlobEntry
}

// NewMemBlobStore returns an empty in-memory blob.Store.
func NewMemBlobStore() *MemBlobStore {
	return &MemBlobStore{
		entries: make(map[string]memBlobEntry),
	}
}

func (s *MemBlobStore) Put(_ context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	if err := blob.ValidateKey(key); err != nil {
		return blob.ObjectMeta{}, err
	}
	if expectedSHA256 != "" && !blob.IsValidSHA256Hex(expectedSHA256) {
		return blob.ObjectMeta{}, fmt.Errorf("%w: invalid sha256 %q", blob.ErrDigestMismatch, expectedSHA256)
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if expectedSHA256 != "" && digest != expectedSHA256 {
		return blob.ObjectMeta{}, fmt.Errorf("%w: expected %s got %s", blob.ErrDigestMismatch, expectedSHA256, digest)
	}
	meta := blob.ObjectMeta{
		Key:       key,
		SHA256:    digest,
		SizeBytes: int64(len(raw)),
	}
	s.mu.Lock()
	s.entries[key] = memBlobEntry{data: raw, meta: meta}
	s.mu.Unlock()
	return meta, nil
}

func (s *MemBlobStore) Get(_ context.Context, key string, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	if err := blob.ValidateKey(key); err != nil {
		return nil, blob.ObjectMeta{}, err
	}
	if expectedSHA256 != "" && !blob.IsValidSHA256Hex(expectedSHA256) {
		return nil, blob.ObjectMeta{}, fmt.Errorf("%w: invalid sha256 %q", blob.ErrDigestMismatch, expectedSHA256)
	}
	s.mu.RLock()
	entry, ok := s.entries[key]
	s.mu.RUnlock()
	if !ok {
		return nil, blob.ObjectMeta{}, fmt.Errorf("%w: %s", blob.ErrNotFound, key)
	}
	if expectedSHA256 != "" && entry.meta.SHA256 != expectedSHA256 {
		return nil, blob.ObjectMeta{}, fmt.Errorf("%w: expected %s got %s", blob.ErrDigestMismatch, expectedSHA256, entry.meta.SHA256)
	}
	cp := make([]byte, len(entry.data))
	copy(cp, entry.data)
	return io.NopCloser(bytes.NewReader(cp)), entry.meta, nil
}

func (s *MemBlobStore) Stat(_ context.Context, key string) (blob.ObjectMeta, error) {
	if err := blob.ValidateKey(key); err != nil {
		return blob.ObjectMeta{}, err
	}
	s.mu.RLock()
	entry, ok := s.entries[key]
	s.mu.RUnlock()
	if !ok {
		return blob.ObjectMeta{}, fmt.Errorf("%w: %s", blob.ErrNotFound, key)
	}
	return entry.meta, nil
}

func (s *MemBlobStore) Delete(_ context.Context, key string) error {
	if err := blob.ValidateKey(key); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.entries, key)
	s.mu.Unlock()
	return nil
}

func (s *MemBlobStore) DeletePrefix(_ context.Context, prefix string) error {
	if err := blob.ValidatePrefix(prefix); err != nil {
		return err
	}
	s.mu.Lock()
	for k := range s.entries {
		if prefix == "" || strings.HasPrefix(k, prefix) {
			delete(s.entries, k)
		}
	}
	s.mu.Unlock()
	return nil
}

// AppendBytes appends raw bytes to an existing blob (or creates it), recomputing its SHA-256 digest.
// Used by the demo live-log ticker so GET /logs reflects newly streamed lines.
func (s *MemBlobStore) AppendBytes(key string, extra []byte) error {
	if err := blob.ValidateKey(key); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.entries[key].data
	combined := make([]byte, len(prev)+len(extra))
	copy(combined, prev)
	copy(combined[len(prev):], extra)
	sum := sha256.Sum256(combined)
	s.entries[key] = memBlobEntry{
		data: combined,
		meta: blob.ObjectMeta{
			Key:       key,
			SHA256:    hex.EncodeToString(sum[:]),
			SizeBytes: int64(len(combined)),
		},
	}
	return nil
}
