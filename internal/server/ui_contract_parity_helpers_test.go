package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/blob"
)

// uiBlobStore is a thread-safe in-memory blob.Store used by the parity harness. The nib server
// and the control-plane server receive separate instances so tests can prove remote blob fallback.
type uiBlobStore struct {
	mu      sync.RWMutex
	objects map[string][]byte
}

func newUIBlobStore() *uiBlobStore {
	return &uiBlobStore{objects: map[string][]byte{}}
}

func (s *uiBlobStore) Put(_ context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if expectedSHA256 != "" && expectedSHA256 != digest {
		return blob.ObjectMeta{}, blob.ErrDigestMismatch
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = append([]byte(nil), raw...)
	return blob.ObjectMeta{Key: key, SHA256: digest, SizeBytes: int64(len(raw))}, nil
}

func (s *uiBlobStore) Get(_ context.Context, key, _ string) (io.ReadCloser, blob.ObjectMeta, error) {
	s.mu.RLock()
	raw, ok := s.objects[key]
	s.mu.RUnlock()
	if !ok {
		return nil, blob.ObjectMeta{}, blob.ErrNotFound
	}
	sum := sha256.Sum256(raw)
	return io.NopCloser(bytes.NewReader(append([]byte(nil), raw...))),
		blob.ObjectMeta{Key: key, SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(raw))}, nil
}

func (s *uiBlobStore) Stat(_ context.Context, key string) (blob.ObjectMeta, error) {
	s.mu.RLock()
	raw, ok := s.objects[key]
	s.mu.RUnlock()
	if !ok {
		return blob.ObjectMeta{}, blob.ErrNotFound
	}
	sum := sha256.Sum256(raw)
	return blob.ObjectMeta{Key: key, SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(raw))}, nil
}

func (s *uiBlobStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}

func (s *uiBlobStore) DeletePrefix(_ context.Context, prefix string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.objects {
		if strings.HasPrefix(key, prefix) {
			delete(s.objects, key)
		}
	}
	return nil
}

func (s *uiBlobStore) raw(key string) ([]byte, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	raw, ok := s.objects[key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), raw...), true
}
