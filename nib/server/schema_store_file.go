package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/client"
)

// FileSchemaStore is a durable SchemaStore backed by one atomically replaced JSON file.
type FileSchemaStore struct {
	path   string
	cfg    SchemaStoreConfig
	mu     sync.RWMutex
	items  map[string]client.ExecutorSchema
	closed bool
}

// NewFileSchemaStore opens or creates a durable schema store at path.
func NewFileSchemaStore(path string, cfg SchemaStoreConfig) (SchemaStore, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errors.New("schema store file path is required")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return nil, fmt.Errorf("resolve schema store path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, fmt.Errorf("create schema store directory: %w", err)
	}
	store := &FileSchemaStore{
		path:  abs,
		cfg:   normalizeSchemaStoreConfig(cfg),
		items: make(map[string]client.ExecutorSchema),
	}
	if err := store.load(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileSchemaStore) load() error {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read schema store file %q: %w", s.path, err)
	}
	items, err := decodeSchemaSnapshot(raw)
	if err != nil {
		return fmt.Errorf("load schema store file %q: %w", s.path, err)
	}
	s.items = items
	return nil
}

// Put implements SchemaStore.
func (s *FileSchemaStore) Put(ctx context.Context, schema client.ExecutorSchema) (client.ExecutorSchema, error) {
	if err := checkSchemaStoreContext(ctx); err != nil {
		return client.ExecutorSchema{}, err
	}
	prepared, err := prepareSchemaForPut(schema, s.cfg.Clock())
	if err != nil {
		return client.ExecutorSchema{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return client.ExecutorSchema{}, errors.New("schema store is closed")
	}
	candidate := make(map[string]client.ExecutorSchema, len(s.items)+1)
	for key, existing := range s.items {
		candidate[key] = existing
	}
	key := schemaStoreKey(prepared)
	candidate[key] = prepared
	candidate = evictSchemaMap(candidate, key, s.cfg.MaxSchemas)
	if err := s.persistCandidateLocked(candidate); err != nil {
		return client.ExecutorSchema{}, err
	}
	s.items = candidate
	return cloneExecutorSchema(prepared), nil
}

func (s *FileSchemaStore) persistCandidateLocked(candidate map[string]client.ExecutorSchema) error {
	raw, err := encodeSchemaSnapshot(candidate)
	if err != nil {
		return err
	}
	return writeSchemaStoreFile(s.path, raw)
}

func writeSchemaStoreFile(path string, raw []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".nib-schemas-*.tmp")
	if err != nil {
		return fmt.Errorf("create schema store temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := writeSchemaStoreTempFile(tmp, raw); err != nil {
		return err
	}
	if err := replaceRunStoreFile(tmpPath, path); err != nil {
		return fmt.Errorf("commit schema store file %q: %w", path, err)
	}
	cleanup = false
	return nil
}

func writeSchemaStoreTempFile(tmp *os.File, raw []byte) error {
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("restrict schema store temp file: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write schema store temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync schema store temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close schema store temp file: %w", err)
	}
	return nil
}

// Get implements SchemaStore.
func (s *FileSchemaStore) Get(ctx context.Context, service, executor string) (client.ExecutorSchema, bool, error) {
	if err := checkSchemaStoreContext(ctx); err != nil {
		return client.ExecutorSchema{}, false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return client.ExecutorSchema{}, false, errors.New("schema store is closed")
	}
	schema, ok := s.items[service+"/"+executor]
	if !ok {
		return client.ExecutorSchema{}, false, nil
	}
	return cloneExecutorSchema(schema), true, nil
}

// List implements SchemaStore.
func (s *FileSchemaStore) List(ctx context.Context) ([]client.ExecutorSchema, error) {
	if err := checkSchemaStoreContext(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, errors.New("schema store is closed")
	}
	return sortedSchemaList(s.items), nil
}

// Close implements SchemaStore.
func (s *FileSchemaStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}
