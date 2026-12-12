package daprhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/dapr/go-sdk/actor"
	"github.com/dapr/go-sdk/client"
)

const (
	actorStateOperationUpsert = "upsert"
	actorStateOperationDelete = "delete"
)

// opKind is the pending change kind staged for a tracked actor state key.
type opKind int

const (
	opNone opKind = iota
	opAdd
	opUpdate
	opRemove
)

// trackedEntry is both the read cache and the change tracker for a single state key.
type trackedEntry struct {
	kind     opKind
	rawBytes []byte // last durable bytes; authoritative for opNone reads
	value    any    // staged payload for opAdd/opUpdate
	ttl      time.Duration
}

// cachedStateManager is an actor.StateManagerContext that caches the bytes fetched by
// GetActorState so a Contains-then-Get pair costs exactly one RPC, and that marshals every
// staged add/update itself instead of relying on the SDK's stale-buffer ApplyContext path.
type cachedStateManager struct {
	mu        sync.Mutex
	actorType string
	actorID   string
	client    client.Client
	entries   map[string]*trackedEntry
	absent    map[string]struct{}
}

// newCachedStateManager builds the caching StateManagerContext backing NewActorStateManager.
func newCachedStateManager(actorType, actorID string, c client.Client) actor.StateManagerContext {
	return &cachedStateManager{
		actorType: actorType,
		actorID:   actorID,
		client:    c,
		entries:   map[string]*trackedEntry{},
		absent:    map[string]struct{}{},
	}
}

func (s *cachedStateManager) Add(ctx context.Context, stateName string, value any) error {
	if stateName == "" {
		return errors.New("state name can't be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if entry, ok := s.entries[stateName]; ok {
		if entry.kind == opRemove {
			entry.kind = opUpdate
			entry.value = value
			entry.ttl = 0
			delete(s.absent, stateName)
			return nil
		}
		return fmt.Errorf("duplicate cached state: %s", stateName)
	}
	if _, ok := s.absent[stateName]; ok {
		s.entries[stateName] = &trackedEntry{kind: opAdd, value: value}
		delete(s.absent, stateName)
		return nil
	}
	raw, err := s.fetchLocked(ctx, stateName)
	if err != nil {
		return err
	}
	if len(raw) > 0 {
		return fmt.Errorf("duplicate state: %s", stateName)
	}
	s.entries[stateName] = &trackedEntry{kind: opAdd, value: value}
	return nil
}

func (s *cachedStateManager) Get(ctx context.Context, stateName string, reply any) error {
	if stateName == "" {
		return errors.New("state name can't be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if entry, ok := s.entries[stateName]; ok {
		return entry.load(stateName, reply)
	}
	if _, ok := s.absent[stateName]; ok {
		return fmt.Errorf("state not found: %s", stateName)
	}
	raw, err := s.fetchLocked(ctx, stateName)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return fmt.Errorf("get actor state result empty, with actorType: %s, actorID: %s, stateName %s", s.actorType, s.actorID, stateName)
	}
	if err := json.Unmarshal(raw, reply); err != nil {
		return fmt.Errorf("unmarshal state data error = %w", err)
	}
	return nil
}

func (s *cachedStateManager) Set(_ context.Context, stateName string, value any) error {
	if stateName == "" {
		return errors.New("state name can't be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stageValueLocked(stateName, value, 0)
	return nil
}

func (s *cachedStateManager) SetWithTTL(_ context.Context, stateName string, value any, ttl time.Duration) error {
	if stateName == "" {
		return errors.New("state name can't be empty")
	}
	if ttl < 0 {
		return errors.New("ttl can't be negative")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stageValueLocked(stateName, value, ttl)
	return nil
}

func (s *cachedStateManager) Remove(_ context.Context, stateName string) error {
	if stateName == "" {
		return errors.New("state name can't be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.entries[stateName]
	if !ok {
		s.entries[stateName] = &trackedEntry{kind: opRemove}
		delete(s.absent, stateName)
		return nil
	}
	if entry.kind == opAdd {
		delete(s.entries, stateName)
		return nil
	}
	entry.kind = opRemove
	entry.value = nil
	entry.rawBytes = nil
	entry.ttl = 0
	return nil
}

func (s *cachedStateManager) Contains(ctx context.Context, stateName string) (bool, error) {
	if stateName == "" {
		return false, errors.New("state name can't be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if entry, ok := s.entries[stateName]; ok {
		return entry.kind != opRemove, nil
	}
	if _, ok := s.absent[stateName]; ok {
		return false, nil
	}
	raw, err := s.fetchLocked(ctx, stateName)
	if err != nil {
		return false, err
	}
	return len(raw) > 0, nil
}

func (s *cachedStateManager) Save(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	operations := make([]*client.ActorStateOperation, 0, len(s.entries))
	keys := make([]string, 0, len(s.entries))
	for stateName, entry := range s.entries {
		switch entry.kind {
		case opAdd, opUpdate:
			data, err := json.Marshal(entry.value)
			if err != nil {
				return fmt.Errorf("marshal actor state %s: %w", stateName, err)
			}
			operations = append(operations, &client.ActorStateOperation{
				OperationType: actorStateOperationUpsert,
				Key:           stateName,
				Value:         data,
				TTLInSeconds:  ttlInSeconds(entry.ttl),
			})
		case opRemove:
			operations = append(operations, &client.ActorStateOperation{
				OperationType: actorStateOperationDelete,
				Key:           stateName,
			})
		default:
			continue
		}
		keys = append(keys, stateName)
	}
	if len(operations) == 0 {
		return nil
	}
	if err := s.client.SaveStateTransactionally(ctx, s.actorType, s.actorID, operations); err != nil {
		return fmt.Errorf("save actor state %s/%s: %w", s.actorType, s.actorID, err)
	}
	for i, stateName := range keys {
		entry := s.entries[stateName]
		if entry.kind == opRemove {
			delete(s.entries, stateName)
			s.absent[stateName] = struct{}{}
			continue
		}
		entry.kind = opNone
		entry.rawBytes = slices.Clone(operations[i].Value)
		entry.value = nil
	}
	return nil
}

func (s *cachedStateManager) Flush(_ context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for stateName, entry := range s.entries {
		if entry.kind == opRemove {
			delete(s.entries, stateName)
			s.absent[stateName] = struct{}{}
			continue
		}
		if entry.kind == opAdd && len(entry.rawBytes) == 0 {
			// A never-fetched key staged only through Set has no durable bytes. Drop it
			// entirely and never record it as absent: a direct Set may not have consulted
			// remote state, so the next read must still perform the cold fetch.
			delete(s.entries, stateName)
			continue
		}
		entry.kind = opNone
		entry.value = nil
	}
}

// stagedSnapshot exposes the pending change kind per key for tests.
func (s *cachedStateManager) stagedSnapshot() map[string]opKind {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]opKind, len(s.entries))
	for stateName, entry := range s.entries {
		out[stateName] = entry.kind
	}
	return out
}

func (s *cachedStateManager) stageValueLocked(stateName string, value any, ttl time.Duration) {
	entry, ok := s.entries[stateName]
	if !ok {
		s.entries[stateName] = &trackedEntry{kind: opAdd, value: value, ttl: ttl}
		delete(s.absent, stateName)
		return
	}
	if entry.kind != opAdd {
		entry.kind = opUpdate
	}
	entry.value = value
	entry.ttl = ttl
	delete(s.absent, stateName)
}

// fetchLocked performs the single GetActorState RPC a cold key is allowed to cost and
// records the result. An empty payload marks the key absent without caching a zero value,
// so a later Contains cannot report a false positive.
func (s *cachedStateManager) fetchLocked(ctx context.Context, stateName string) ([]byte, error) {
	resp, err := s.client.GetActorState(ctx, &client.GetActorStateRequest{
		ActorType: s.actorType,
		ActorID:   s.actorID,
		KeyName:   stateName,
	})
	if err != nil {
		return nil, fmt.Errorf("get actor state %s/%s/%s: %w", s.actorType, s.actorID, stateName, err)
	}
	var data []byte
	if resp != nil {
		data = resp.Data
	}
	if len(data) == 0 {
		s.absent[stateName] = struct{}{}
		delete(s.entries, stateName)
		return nil, nil
	}
	raw := slices.Clone(data)
	s.entries[stateName] = &trackedEntry{kind: opNone, rawBytes: raw}
	delete(s.absent, stateName)
	return raw, nil
}

// load resolves a tracked entry into reply without any RPC.
func (e *trackedEntry) load(stateName string, reply any) error {
	if e.kind == opRemove {
		return fmt.Errorf("state is marked for removal: %s", stateName)
	}
	if e.value != nil {
		return assignValue(reply, e.value)
	}
	if len(e.rawBytes) == 0 {
		return fmt.Errorf("state is not loaded: %s", stateName)
	}
	if err := json.Unmarshal(e.rawBytes, reply); err != nil {
		return fmt.Errorf("unmarshal state data error = %w", err)
	}
	return nil
}

func assignValue(reply, value any) error {
	target := reflect.ValueOf(reply)
	if target.Kind() != reflect.Pointer || target.IsNil() {
		return errors.New("reply must be a non-nil pointer")
	}
	target = target.Elem()
	source := reflect.ValueOf(value)
	if source.Kind() == reflect.Pointer {
		if source.IsNil() {
			return errors.New("state value is a nil pointer")
		}
		source = source.Elem()
	}
	if !source.Type().AssignableTo(target.Type()) {
		return fmt.Errorf("state value type %s is not assignable to %s", source.Type(), target.Type())
	}
	target.Set(source)
	return nil
}

func ttlInSeconds(ttl time.Duration) *int64 {
	if ttl <= 0 {
		return nil
	}
	seconds := int64(ttl / time.Second)
	return &seconds
}
