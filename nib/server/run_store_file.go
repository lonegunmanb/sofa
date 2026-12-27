package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

// FileRunStore is a durable RunStore backed by one atomically replaced JSON file.
type FileRunStore struct {
	path   string
	cfg    RunStoreConfig
	mu     sync.RWMutex
	items  map[string]client.RunRecord
	closed bool
}

// NewFileRunStore opens or creates a durable run store at path.
func NewFileRunStore(path string, cfg RunStoreConfig) (RunStore, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errors.New("run store file path is required")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return nil, fmt.Errorf("resolve run store path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, fmt.Errorf("create run store directory: %w", err)
	}
	store := &FileRunStore{
		path:  abs,
		cfg:   normalizeRunStoreConfig(cfg),
		items: make(map[string]client.RunRecord),
	}
	if err := store.load(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileRunStore) load() error {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read run store file %q: %w", s.path, err)
	}
	items, err := decodeRunSnapshot(raw)
	if err != nil {
		return fmt.Errorf("load run store file %q: %w", s.path, err)
	}
	s.items = items
	return nil
}

// Upsert implements RunStore.
func (s *FileRunStore) Upsert(ctx context.Context, req client.UpsertRunRequest, replacePlanned bool) (client.RunRecord, error) {
	if err := validateUpsertRunRequest(req); err != nil {
		return client.RunRecord{}, err
	}
	if err := checkRunStoreContext(ctx); err != nil {
		return client.RunRecord{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return client.RunRecord{}, errors.New("run store is closed")
	}
	record, err := buildUpsertRunRecord(s.items, req, replacePlanned, s.cfg.Clock().UTC())
	if err != nil {
		return client.RunRecord{}, err
	}
	if err := s.persistCandidateLocked(record); err != nil {
		return client.RunRecord{}, err
	}
	return cloneRunRecord(record), nil
}

// AttachTasks implements RunStore.
func (s *FileRunStore) AttachTasks(ctx context.Context, runRef model.RunRef, namespace string, taskIDs []string) (client.RunRecord, error) {
	if err := validateRunAttachment(runRef, namespace, taskIDs); err != nil {
		return client.RunRecord{}, err
	}
	if err := checkRunStoreContext(ctx); err != nil {
		return client.RunRecord{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return client.RunRecord{}, errors.New("run store is closed")
	}
	record, changed, err := buildAttachRunRecord(s.items, runRef, namespace, taskIDs, s.cfg.Clock().UTC())
	if err != nil {
		return client.RunRecord{}, err
	}
	if changed {
		if err := s.persistCandidateLocked(record); err != nil {
			return client.RunRecord{}, err
		}
	}
	return cloneRunRecord(record), nil
}

func (s *FileRunStore) persistCandidateLocked(record client.RunRecord) error {
	candidate := make(map[string]client.RunRecord, len(s.items)+1)
	for id, existing := range s.items {
		candidate[id] = existing
	}
	candidate[record.RunID] = record
	raw, err := encodeRunSnapshot(candidate)
	if err != nil {
		return err
	}
	if err := writeRunStoreFile(s.path, raw); err != nil {
		return err
	}
	s.items[record.RunID] = record
	return nil
}

// Get implements RunStore.
func (s *FileRunStore) Get(ctx context.Context, runID string) (client.RunRecord, bool, error) {
	if err := checkRunStoreContext(ctx); err != nil {
		return client.RunRecord{}, false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return client.RunRecord{}, false, errors.New("run store is closed")
	}
	record, ok := s.items[runID]
	if !ok {
		return client.RunRecord{}, false, nil
	}
	return cloneRunRecord(record), true, nil
}

// List implements RunStore.
func (s *FileRunStore) List(ctx context.Context) ([]client.RunRecord, error) {
	if err := checkRunStoreContext(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, errors.New("run store is closed")
	}
	return sortedRunList(s.items), nil
}

// Close implements RunStore.
func (s *FileRunStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func writeRunStoreFile(path string, raw []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".nib-runs-*.tmp")
	if err != nil {
		return fmt.Errorf("create run store temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := writeRunStoreTempFile(tmp, raw); err != nil {
		return err
	}
	if err := replaceRunStoreFile(tmpPath, path); err != nil {
		return fmt.Errorf("commit run store file %q: %w", path, err)
	}
	cleanup = false
	return nil
}

func writeRunStoreTempFile(tmp *os.File, raw []byte) error {
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("restrict run store temp file: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write run store temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync run store temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close run store temp file: %w", err)
	}
	return nil
}

func replaceRunStoreFile(source, target string) error {
	delay := journalRenameInitialDelay
	var lastErr error
	for attempt := 0; attempt < journalRenameMaxAttempts; attempt++ {
		lastErr = os.Rename(source, target)
		if lastErr == nil {
			return nil
		}
		if !blob.IsTransientRenameError(lastErr) || attempt == journalRenameMaxAttempts-1 {
			return lastErr
		}
		time.Sleep(delay)
		if delay > journalRenameMaxDelay/2 {
			delay = journalRenameMaxDelay
		} else {
			delay *= 2
		}
	}
	return lastErr
}
