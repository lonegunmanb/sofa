package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/client"
)

const decisionFileVersion = 1

type decisionFileDocument struct {
	Version   int               `json:"version"`
	Decisions []client.Decision `json:"decisions"`
}

// FileDecisionStore is a durable DecisionStore backed by one atomically replaced JSON file.
type FileDecisionStore struct {
	path  string
	mu    sync.RWMutex
	items map[string]client.Decision
	clock func() time.Time
}

// NewFileDecisionStore opens or creates a durable decision store at path.
func NewFileDecisionStore(path string) (*FileDecisionStore, error) {
	return NewFileDecisionStoreWithClock(path, nil)
}

// NewFileDecisionStoreWithClock opens or creates a durable decision store at path using clock.
func NewFileDecisionStoreWithClock(path string, clock func() time.Time) (*FileDecisionStore, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errors.New("decision store file path is required")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return nil, fmt.Errorf("resolve decision store path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, fmt.Errorf("create decision store directory: %w", err)
	}
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	store := &FileDecisionStore{
		path:  abs,
		items: make(map[string]client.Decision),
		clock: clock,
	}
	if err := store.load(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *FileDecisionStore) load() error {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read decision store file %q: %w", s.path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var doc decisionFileDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("decode decision store file %q: %w", s.path, err)
	}
	if doc.Version != 0 && doc.Version != decisionFileVersion {
		return fmt.Errorf("decision store file %q has unsupported version %d", s.path, doc.Version)
	}
	for _, decision := range doc.Decisions {
		if strings.TrimSpace(decision.ID) == "" {
			return fmt.Errorf("decision store file %q contains decision with empty id", s.path)
		}
		s.items[decision.ID] = cloneDecision(decision)
	}
	return nil
}

// List implements DecisionStore.
func (s *FileDecisionStore) List(ctx context.Context) ([]client.Decision, error) {
	if s == nil {
		return nil, errors.New("decision store is nil")
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	s.mu.RLock()
	out := make([]client.Decision, 0, len(s.items))
	for _, item := range s.items {
		out = append(out, cloneDecision(item))
	}
	s.mu.RUnlock()
	sortDecisions(out)
	return out, nil
}

// Get implements DecisionStore.
func (s *FileDecisionStore) Get(ctx context.Context, id string) (client.Decision, bool, error) {
	if s == nil {
		return client.Decision{}, false, errors.New("decision store is nil")
	}
	if ctx != nil && ctx.Err() != nil {
		return client.Decision{}, false, ctx.Err()
	}
	s.mu.RLock()
	item, ok := s.items[id]
	s.mu.RUnlock()
	if !ok {
		return client.Decision{}, false, nil
	}
	return cloneDecision(item), true, nil
}

// Save implements DecisionStore and atomically persists the updated decision set to disk.
func (s *FileDecisionStore) Save(ctx context.Context, decision client.Decision) error {
	if s == nil {
		return errors.New("decision store is nil")
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if strings.TrimSpace(decision.ID) == "" {
		return errors.New("decision id is required")
	}
	if decision.CreatedAt.IsZero() {
		decision.CreatedAt = s.clock().UTC()
	}
	cloned := cloneDecision(decision)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.items == nil {
		s.items = make(map[string]client.Decision)
	}
	candidate := make([]client.Decision, 0, len(s.items)+1)
	replaced := false
	for id, existing := range s.items {
		if id == cloned.ID {
			candidate = append(candidate, cloned)
			replaced = true
			continue
		}
		candidate = append(candidate, cloneDecision(existing))
	}
	if !replaced {
		candidate = append(candidate, cloned)
	}
	sortDecisions(candidate)

	if err := s.persistLocked(candidate); err != nil {
		return err
	}
	s.items[cloned.ID] = cloned
	return nil
}

func (s *FileDecisionStore) persistLocked(decisions []client.Decision) error {
	raw, err := json.Marshal(decisionFileDocument{
		Version:   decisionFileVersion,
		Decisions: decisions,
	})
	if err != nil {
		return fmt.Errorf("encode decision store file: %w", err)
	}
	raw = append(raw, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".nib-decisions-*.tmp")
	if err != nil {
		return fmt.Errorf("create decision store temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := writeDecisionTempFile(tmp, raw); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("commit decision store file %q: %w", s.path, err)
	}
	cleanup = false
	return nil
}

func writeDecisionTempFile(tmp *os.File, raw []byte) error {
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("restrict decision store temp file: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write decision store temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync decision store temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close decision store temp file: %w", err)
	}
	return nil
}

func sortDecisions(items []client.Decision) {
	sort.Slice(items, func(i, j int) bool {
		if !items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].CreatedAt.Before(items[j].CreatedAt)
		}
		return items[i].ID < items[j].ID
	})
}
