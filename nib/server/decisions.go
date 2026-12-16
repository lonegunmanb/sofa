package server

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/client"
)

const (
	// DecisionStatusPending marks an unanswered decision.
	DecisionStatusPending = "PENDING"
	// DecisionStatusAnswered marks a persisted human answer.
	DecisionStatusAnswered = "ANSWERED"
)

// DecisionStore persists Decision Center records.
type DecisionStore interface {
	List(ctx context.Context) ([]client.Decision, error)
	Get(ctx context.Context, id string) (client.Decision, bool, error)
	Save(ctx context.Context, decision client.Decision) error
}

// MemoryDecisionStore is the default in-process DecisionStore.
type MemoryDecisionStore struct {
	mu    sync.RWMutex
	items map[string]client.Decision
	clock func() time.Time
}

// NewMemoryDecisionStore returns an empty in-memory decision store.
func NewMemoryDecisionStore(clock func() time.Time) *MemoryDecisionStore {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &MemoryDecisionStore{items: make(map[string]client.Decision), clock: clock}
}

// Put seeds or replaces a decision record and returns the stored copy.
func (s *MemoryDecisionStore) Put(d client.Decision) client.Decision {
	if d.Status == "" {
		d.Status = DecisionStatusPending
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = s.clock().UTC()
	}
	d = cloneDecision(d)
	s.mu.Lock()
	s.items[d.ID] = d
	s.mu.Unlock()
	return cloneDecision(d)
}

// List implements DecisionStore.
func (s *MemoryDecisionStore) List(_ context.Context) ([]client.Decision, error) {
	s.mu.RLock()
	out := make([]client.Decision, 0, len(s.items))
	for _, item := range s.items {
		out = append(out, cloneDecision(item))
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Get implements DecisionStore.
func (s *MemoryDecisionStore) Get(_ context.Context, id string) (client.Decision, bool, error) {
	s.mu.RLock()
	item, ok := s.items[id]
	s.mu.RUnlock()
	if !ok {
		return client.Decision{}, false, nil
	}
	return cloneDecision(item), true, nil
}

// Save implements DecisionStore.
func (s *MemoryDecisionStore) Save(_ context.Context, decision client.Decision) error {
	if decision.CreatedAt.IsZero() {
		decision.CreatedAt = s.clock().UTC()
	}
	s.mu.Lock()
	s.items[decision.ID] = cloneDecision(decision)
	s.mu.Unlock()
	return nil
}

func cloneDecision(d client.Decision) client.Decision {
	out := d
	out.Answer = append(json.RawMessage(nil), d.Answer...)
	return out
}

func decisionsEqualAnswer(a, b json.RawMessage) bool {
	return string(a) == string(b)
}
