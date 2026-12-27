package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	daprclient "github.com/dapr/go-sdk/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
)

const (
	eventJournalStateKey        = "nib:event-journal:v1"
	eventJournalMaxAttempts     = 8
	eventJournalSnapshotVersion = 1
)

type DaprStateClient interface {
	GetState(context.Context, string, string) (*daprclient.StateItem, error)
	SaveBulkState(context.Context, string, ...*daprclient.SetStateItem) error
}

type DaprStateClientAdapter struct{ ClientProvider DaprClientProvider }

func (a DaprStateClientAdapter) GetState(ctx context.Context, storeName, key string) (*daprclient.StateItem, error) {
	c, err := resolveDaprClient(a.ClientProvider, "event journal state")
	if err != nil {
		return nil, err
	}
	return c.GetState(ctx, storeName, key, nil)
}
func (a DaprStateClientAdapter) SaveBulkState(ctx context.Context, storeName string, items ...*daprclient.SetStateItem) error {
	c, err := resolveDaprClient(a.ClientProvider, "event journal state")
	if err != nil {
		return err
	}
	return c.SaveBulkState(ctx, storeName, items...)
}

type daprJournalSnapshot struct {
	Version        int                   `json:"version"`
	EarliestCursor uint64                `json:"earliest_cursor"`
	LastCursor     uint64                `json:"last_cursor"`
	Events         []client.JournalEvent `json:"events"`
}

type DaprEventJournalStore struct {
	client         DaprStateClient
	cfg            EventJournalConfig
	mu             sync.Mutex
	cacheValid     bool
	cachedEtag     string
	cachedRing     *journalRing
	cachedReadRing *journalRing
	subs           *journalSubscribers
	closed         bool

	// onSnapshotDecode observes actual snapshot decoding when set.
	onSnapshotDecode func()
}

func NewDaprEventJournalStore(stateClient DaprStateClient, cfg EventJournalConfig) *DaprEventJournalStore {
	return newDaprEventJournalStore(stateClient, cfg)
}

func NewDaprEventJournalStoreWithProvider(provider DaprClientProvider, cfg EventJournalConfig) *DaprEventJournalStore {
	return newDaprEventJournalStore(DaprStateClientAdapter{ClientProvider: provider}, cfg)
}

func newDaprEventJournalStore(stateClient DaprStateClient, cfg EventJournalConfig) *DaprEventJournalStore {
	return &DaprEventJournalStore{
		client: stateClient,
		cfg:    normalizeEventJournalConfig(cfg),
		subs:   newJournalSubscribers(),
	}
}

func (s *DaprEventJournalStore) Append(ctx context.Context, ev client.JournalEvent) (client.JournalEvent, bool, error) {
	stored, inserted, err := s.appendWithRetry(ctx, ev)
	if err == nil && inserted {
		s.subs.notify()
	}
	return stored, inserted, err
}

func (s *DaprEventJournalStore) appendWithRetry(ctx context.Context, ev client.JournalEvent) (client.JournalEvent, bool, error) {
	if s.isClosed() {
		return client.JournalEvent{}, false, errors.New("event journal store is closed")
	}
	if s.client == nil {
		return client.JournalEvent{}, false, errors.New("event journal: dapr state client is not configured")
	}
	var lastErr error
	for attempt := 0; attempt < eventJournalMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return client.JournalEvent{}, false, err
		}
		stored, inserted, retry, err := s.appendAttempt(ctx, ev)
		if err == nil {
			if inserted {
				s.invalidateCache()
			}
			return stored, inserted, nil
		}
		if !retry {
			return client.JournalEvent{}, false, err
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("event journal: optimistic concurrency retries exhausted")
	}
	return client.JournalEvent{}, false, lastErr
}

func (s *DaprEventJournalStore) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *DaprEventJournalStore) invalidateCache() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cacheValid = false
	s.cachedEtag = ""
	s.cachedRing = nil
	s.cachedReadRing = nil
}

func (s *DaprEventJournalStore) appendAttempt(ctx context.Context, ev client.JournalEvent) (client.JournalEvent, bool, bool, error) {
	item, err := s.client.GetState(ctx, daprhost.StateStoreComponentName, eventJournalStateKey)
	if err != nil {
		return client.JournalEvent{}, false, false, fmt.Errorf("event journal: get state: %w", err)
	}
	if item == nil {
		item = &daprclient.StateItem{}
	}
	ring, err := s.cloneRingForItem(item)
	if err != nil {
		return client.JournalEvent{}, false, false, err
	}
	stored, inserted, err := ring.append(ev)
	if err != nil || !inserted {
		return stored, inserted, false, err
	}
	raw, err := s.encodeWithinLimit(ring)
	if err != nil {
		return client.JournalEvent{}, false, false, err
	}
	setItem := newDaprJournalSetStateItem(item.Etag, raw)
	if err := s.client.SaveBulkState(ctx, daprhost.StateStoreComponentName, setItem); err != nil {
		retry, saveErr := s.classifySaveError(ctx, item.Etag, err)
		return client.JournalEvent{}, false, retry, saveErr
	}
	return stored, true, false, nil
}

func (s *DaprEventJournalStore) classifySaveError(ctx context.Context, etag string, saveErr error) (bool, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	if isJournalSaveConflict(saveErr) {
		return true, fmt.Errorf("event journal: save state: %w", saveErr)
	}
	if etag == "" {
		exists, verifyErr := s.bootstrapStateExists(ctx)
		if verifyErr != nil {
			return false, fmt.Errorf("event journal: save state: %w; verify bootstrap: %w", saveErr, verifyErr)
		}
		if exists {
			return true, fmt.Errorf("event journal: save state: %w", saveErr)
		}
	}
	return false, fmt.Errorf("event journal: save state: %w", saveErr)
}

func (s *DaprEventJournalStore) bootstrapStateExists(ctx context.Context) (bool, error) {
	item, err := s.client.GetState(ctx, daprhost.StateStoreComponentName, eventJournalStateKey)
	if err != nil {
		return false, err
	}
	return item != nil && (item.Etag != "" || len(item.Value) > 0), nil
}

func newDaprJournalSetStateItem(etag string, raw []byte) *daprclient.SetStateItem {
	item := &daprclient.SetStateItem{
		Key:   eventJournalStateKey,
		Value: raw,
		Options: &daprclient.StateOptions{
			Concurrency: daprclient.StateConcurrencyFirstWrite,
			Consistency: daprclient.StateConsistencyStrong,
		},
	}
	if etag != "" {
		item.Etag = &daprclient.ETag{Value: etag}
	}
	return item
}

func (s *DaprEventJournalStore) encodeWithinLimit(ring *journalRing) ([]byte, error) {
	raw, err := encodeDaprJournalSnapshot(ring)
	if err != nil {
		return nil, err
	}
	for len(raw) > s.cfg.MaxPayloadBytes && len(ring.events) > 1 {
		ring.evictOldest()
		raw, err = encodeDaprJournalSnapshot(ring)
		if err != nil {
			return nil, err
		}
	}
	if len(raw) > s.cfg.MaxPayloadBytes {
		return nil, ErrEventPayloadTooLarge
	}
	return raw, nil
}

func encodeDaprJournalSnapshot(ring *journalRing) ([]byte, error) {
	events := ring.events
	if events == nil {
		events = []client.JournalEvent{}
	}
	snapshot := daprJournalSnapshot{
		Version:        eventJournalSnapshotVersion,
		EarliestCursor: ring.earliestCursor,
		LastCursor:     ring.lastCursor,
		Events:         events,
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return nil, fmt.Errorf("event journal: encode snapshot: %w", err)
	}
	return raw, nil
}

func isJournalSaveConflict(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if grpcStatus, ok := status.FromError(err); ok {
		switch grpcStatus.Code() {
		case codes.Aborted, codes.FailedPrecondition:
			return true
		}
	}
	return strings.Contains(strings.ToLower(err.Error()), "etag")
}

func (s *DaprEventJournalStore) cloneRingForItem(item *daprclient.StateItem) (*journalRing, error) {
	ring, err := s.ringForItem(item)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	clone := ring.clone()
	s.mu.Unlock()
	return clone, nil
}

func (s *DaprEventJournalStore) ringForItem(item *daprclient.StateItem) (*journalRing, error) {
	s.mu.Lock()
	if s.cacheValid && s.cachedRing != nil && s.cachedEtag == item.Etag {
		ring := s.cachedRing
		s.mu.Unlock()
		return ring, nil
	}
	s.mu.Unlock()
	ring, err := s.decodeSnapshot(item.Value)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.cachedRing = ring
	s.cachedEtag = item.Etag
	s.cachedReadRing = nil
	s.cacheValid = true
	s.mu.Unlock()
	return ring, nil
}

func (s *DaprEventJournalStore) decodeSnapshot(raw []byte) (*journalRing, error) {
	ring := newJournalRing(s.cfg)
	if len(raw) == 0 {
		return ring, nil
	}
	var snapshot daprJournalSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, fmt.Errorf("event journal: decode snapshot: %w", err)
	}
	if snapshot.Version != eventJournalSnapshotVersion {
		return nil, fmt.Errorf("event journal: unsupported snapshot version %d", snapshot.Version)
	}
	if s.onSnapshotDecode != nil {
		s.onSnapshotDecode()
	}
	ring.applyWatermarks(snapshot.EarliestCursor, snapshot.LastCursor)
	for _, ev := range snapshot.Events {
		ring.restore(ev)
	}
	return ring, nil
}

func (s *DaprEventJournalStore) listRingForItem(item *daprclient.StateItem) (*journalRing, error) {
	ring, err := s.ringForItem(item)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cacheValid && s.cachedEtag == item.Etag && s.cachedReadRing != nil {
		return s.cachedReadRing.clone(), nil
	}
	return ring.clone(), nil
}

func (s *DaprEventJournalStore) ListAfter(ctx context.Context, query EventJournalQuery) (client.EventPage, error) {
	if s.isClosed() {
		return client.EventPage{}, errors.New("event journal store is closed")
	}
	if s.client == nil {
		return client.EventPage{}, errors.New("event journal: dapr state client is not configured")
	}
	if err := ctx.Err(); err != nil {
		return client.EventPage{}, err
	}
	item, err := s.client.GetState(ctx, daprhost.StateStoreComponentName, eventJournalStateKey)
	if err != nil {
		return client.EventPage{}, fmt.Errorf("event journal: get state: %w", err)
	}
	if item == nil {
		item = &daprclient.StateItem{}
	}
	ring, err := s.listRingForItem(item)
	if err != nil {
		return client.EventPage{}, err
	}
	page := ring.listAfter(query)
	s.mu.Lock()
	if s.cacheValid && s.cachedEtag == item.Etag &&
		(s.cachedReadRing == nil || len(ring.events) <= len(s.cachedReadRing.events)) {
		s.cachedReadRing = ring.clone()
	}
	s.mu.Unlock()
	return page, nil
}

func (s *DaprEventJournalStore) Subscribe() (<-chan struct{}, func()) {
	return s.subs.subscribe()
}

func (s *DaprEventJournalStore) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.subs.close()
	return nil
}
