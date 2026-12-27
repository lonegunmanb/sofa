package server

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/client"
)

const (
	DefaultEventJournalMaxEvents = 50000
	DefaultEventJournalMaxAge    = 7 * 24 * time.Hour
	DefaultEventPageLimit        = 100
	MaxEventPageLimit            = 500
)

const defaultEventJournalMaxPayloadBytes = 3 << 20

var ErrEventPayloadTooLarge = errors.New("event payload too large")

type EventJournalConfig struct {
	MaxEvents       int
	MaxAge          time.Duration
	MaxPayloadBytes int
	Clock           func() time.Time
}

type EventJournalQuery struct {
	Filter client.EventFilter
	Allow  func(client.JournalEvent) bool
}

type EventJournalStore interface {
	Append(context.Context, client.JournalEvent) (client.JournalEvent, bool, error)
	ListAfter(context.Context, EventJournalQuery) (client.EventPage, error)
	Subscribe() (<-chan struct{}, func())
	Close() error
}

var (
	_ EventJournalStore = (*MemoryEventJournalStore)(nil)
	_ EventJournalStore = (*FileEventJournalStore)(nil)
	_ EventJournalStore = (*DaprEventJournalStore)(nil)
)

func normalizeEventJournalConfig(cfg EventJournalConfig) EventJournalConfig {
	if cfg.MaxEvents <= 0 {
		cfg.MaxEvents = DefaultEventJournalMaxEvents
	}
	if cfg.MaxAge <= 0 {
		cfg.MaxAge = DefaultEventJournalMaxAge
	}
	if cfg.MaxPayloadBytes <= 0 {
		cfg.MaxPayloadBytes = defaultEventJournalMaxPayloadBytes
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	return cfg
}

type journalRing struct {
	cfg            EventJournalConfig
	events         []client.JournalEvent
	byEventID      map[string]client.JournalEvent
	lastCursor     uint64
	earliestCursor uint64
}

func newJournalRing(cfg EventJournalConfig) *journalRing {
	return &journalRing{
		cfg:       normalizeEventJournalConfig(cfg),
		byEventID: make(map[string]client.JournalEvent),
	}
}

func (r *journalRing) clone() *journalRing {
	clone := &journalRing{
		cfg:            r.cfg,
		events:         append([]client.JournalEvent(nil), r.events...),
		byEventID:      make(map[string]client.JournalEvent, len(r.byEventID)),
		lastCursor:     r.lastCursor,
		earliestCursor: r.earliestCursor,
	}
	for key, ev := range r.byEventID {
		clone.byEventID[key] = ev
	}
	return clone
}

func cloneJournalEvent(ev client.JournalEvent) client.JournalEvent {
	ev.Payload = bytes.Clone(ev.Payload)
	return ev
}

func normalizeJournalEvent(ev client.JournalEvent, now time.Time) (client.JournalEvent, error) {
	ev.EventID = strings.TrimSpace(ev.EventID)
	ev.Type = strings.TrimSpace(ev.Type)
	ev.Namespace = strings.TrimSpace(ev.Namespace)
	if ev.EventID == "" || ev.Type == "" {
		return client.JournalEvent{}, errors.New("event journal: event_id and type are required")
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = now.UTC()
	}
	ev.Payload = bytes.Clone(ev.Payload)
	return ev, nil
}

func (r *journalRing) append(ev client.JournalEvent) (client.JournalEvent, bool, error) {
	return r.appendAt(ev, r.cfg.Clock().UTC())
}

func (r *journalRing) appendAt(ev client.JournalEvent, now time.Time) (client.JournalEvent, bool, error) {
	normalized, err := normalizeJournalEvent(ev, now)
	if err != nil {
		return client.JournalEvent{}, false, err
	}
	if existing, ok := r.byEventID[normalized.EventID]; ok {
		return cloneJournalEvent(existing), false, nil
	}
	evicted := r.pruneLocked(now, r.cfg.MaxEvents-1)
	r.lastCursor++
	normalized.Cursor = r.lastCursor
	if r.earliestCursor == 0 {
		r.earliestCursor = normalized.Cursor
	}
	r.events = append(r.events, normalized)
	r.byEventID[normalized.EventID] = normalized
	if evicted > 0 {
		r.advanceEarliestLocked()
	}
	return cloneJournalEvent(normalized), true, nil
}

func (r *journalRing) replayAppend(ev client.JournalEvent, appendedAt time.Time) {
	ev = cloneJournalEvent(ev)
	if ev.Timestamp.IsZero() && !appendedAt.IsZero() {
		ev.Timestamp = appendedAt.UTC()
	}
	if _, exists := r.byEventID[ev.EventID]; exists {
		if ev.Cursor > r.lastCursor {
			r.lastCursor = ev.Cursor
		}
		return
	}
	if appendedAt.IsZero() {
		appendedAt = ev.Timestamp
	}
	evicted := r.pruneLocked(appendedAt.UTC(), r.cfg.MaxEvents-1)
	if ev.Cursor > r.lastCursor {
		r.lastCursor = ev.Cursor
	}
	if r.earliestCursor == 0 {
		r.earliestCursor = ev.Cursor
	}
	r.events = append(r.events, ev)
	r.byEventID[ev.EventID] = ev
	if evicted > 0 {
		r.advanceEarliestLocked()
	}
}

func (r *journalRing) pruneLocked(now time.Time, maxRetained int) int {
	if maxRetained < 0 {
		maxRetained = 0
	}
	if len(r.events) == 0 {
		return 0
	}
	evicted := 0
	kept := r.events[:0]
	for _, ev := range r.events {
		if now.Sub(ev.Timestamp) > r.cfg.MaxAge {
			delete(r.byEventID, ev.EventID)
			evicted++
			continue
		}
		kept = append(kept, ev)
	}
	for idx := len(kept); idx < len(r.events); idx++ {
		r.events[idx] = client.JournalEvent{}
	}
	r.events = kept
	if len(r.events) > maxRetained {
		drop := len(r.events) - maxRetained
		for idx := 0; idx < drop; idx++ {
			delete(r.byEventID, r.events[idx].EventID)
			r.events[idx] = client.JournalEvent{}
		}
		r.events = r.events[drop:]
		evicted += drop
	}
	return evicted
}

func (r *journalRing) advanceEarliestLocked() {
	if len(r.events) > 0 {
		if r.events[0].Cursor > r.earliestCursor {
			r.earliestCursor = r.events[0].Cursor
		}
		return
	}
	if r.lastCursor+1 > r.earliestCursor {
		r.earliestCursor = r.lastCursor + 1
	}
}

func (r *journalRing) evictOldest() bool {
	if len(r.events) == 0 {
		return false
	}
	delete(r.byEventID, r.events[0].EventID)
	r.events[0] = client.JournalEvent{}
	r.events = r.events[1:]
	r.advanceEarliestLocked()
	return true
}

func (r *journalRing) restore(ev client.JournalEvent) {
	ev = cloneJournalEvent(ev)
	if ev.EventID != "" {
		if _, exists := r.byEventID[ev.EventID]; exists {
			if ev.Cursor > r.lastCursor {
				r.lastCursor = ev.Cursor
			}
			return
		}
	}
	if r.earliestCursor == 0 {
		r.earliestCursor = ev.Cursor
	}
	if ev.Cursor > r.lastCursor {
		r.lastCursor = ev.Cursor
	}
	r.byEventID[ev.EventID] = ev
	r.events = append(r.events, ev)
}

func (r *journalRing) applyWatermarks(earliest, last uint64) {
	if earliest > r.earliestCursor {
		r.earliestCursor = earliest
	}
	if last > r.lastCursor {
		r.lastCursor = last
	}
}

func (r *journalRing) listAfter(query EventJournalQuery) client.EventPage {
	page, _ := r.listAfterCount(query)
	return page
}

func (r *journalRing) listAfterCount(query EventJournalQuery) (client.EventPage, int) {
	now := r.cfg.Clock().UTC()
	evicted := r.pruneLocked(now, r.cfg.MaxEvents)
	if evicted > 0 {
		r.advanceEarliestLocked()
	}
	after := query.Filter.AfterCursor
	limit := normalizedEventPageLimit(query.Filter.Limit)
	gap := r.earliestCursor > 1 && after > 0 && after < r.earliestCursor-1
	matched := make([]client.JournalEvent, 0, limit)
	truncated := false
	for idx, ev := range r.events {
		if ev.Cursor <= after || !journalEventMatches(ev, query.Filter) {
			continue
		}
		if query.Allow != nil && !query.Allow(cloneJournalEvent(ev)) {
			continue
		}
		matched = append(matched, cloneJournalEvent(ev))
		if len(matched) == limit {
			truncated = idx < len(r.events)-1
			break
		}
	}
	nextCursor := r.lastCursor
	if after > nextCursor {
		nextCursor = after
	}
	if truncated {
		nextCursor = matched[len(matched)-1].Cursor
	}
	return client.EventPage{
		Events:         matched,
		NextCursor:     nextCursor,
		EarliestCursor: r.earliestCursor,
		Gap:            gap,
	}, evicted
}

func normalizedEventPageLimit(limit int) int {
	if limit <= 0 {
		return DefaultEventPageLimit
	}
	if limit > MaxEventPageLimit {
		return MaxEventPageLimit
	}
	return limit
}

func journalEventMatches(ev client.JournalEvent, filter client.EventFilter) bool {
	if filter.Namespace != "" && ev.Namespace != filter.Namespace {
		return false
	}
	if filter.Service != "" && ev.Service != filter.Service {
		return false
	}
	if filter.OwnerKind != "" && ev.OwnerKind != filter.OwnerKind {
		return false
	}
	if filter.OwnerID != "" && ev.OwnerID != filter.OwnerID {
		return false
	}
	if filter.RunID != "" && ev.RunID != filter.RunID {
		return false
	}
	if filter.TaskID != "" && ev.TaskID != filter.TaskID {
		return false
	}
	if len(filter.Types) == 0 {
		return true
	}
	for _, eventType := range filter.Types {
		if ev.Type == eventType {
			return true
		}
	}
	return false
}

type journalSubscribers struct {
	mu     sync.Mutex
	chans  map[chan struct{}]struct{}
	closed bool
}

func newJournalSubscribers() *journalSubscribers {
	return &journalSubscribers{chans: make(map[chan struct{}]struct{})}
}

func (s *journalSubscribers) subscribe() (<-chan struct{}, func()) {
	wakeup := make(chan struct{}, 1)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		close(wakeup)
		return wakeup, func() {}
	}
	s.chans[wakeup] = struct{}{}
	s.mu.Unlock()
	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if _, ok := s.chans[wakeup]; ok {
				delete(s.chans, wakeup)
				close(wakeup)
			}
		})
	}
	return wakeup, unsubscribe
}

func (s *journalSubscribers) notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for wakeup := range s.chans {
		select {
		case wakeup <- struct{}{}:
		default:
		}
	}
}

func (s *journalSubscribers) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	for wakeup := range s.chans {
		delete(s.chans, wakeup)
		close(wakeup)
	}
}

type MemoryEventJournalStore struct {
	mu   sync.Mutex
	ring *journalRing
	subs *journalSubscribers
}

func NewMemoryEventJournalStore(cfg EventJournalConfig) *MemoryEventJournalStore {
	return &MemoryEventJournalStore{
		ring: newJournalRing(cfg),
		subs: newJournalSubscribers(),
	}
}

func (s *MemoryEventJournalStore) Append(ctx context.Context, ev client.JournalEvent) (client.JournalEvent, bool, error) {
	if err := ctx.Err(); err != nil {
		return client.JournalEvent{}, false, err
	}
	s.mu.Lock()
	stored, inserted, err := s.ring.append(ev)
	s.mu.Unlock()
	if err == nil && inserted {
		s.subs.notify()
	}
	return stored, inserted, err
}

func (s *MemoryEventJournalStore) ListAfter(ctx context.Context, query EventJournalQuery) (client.EventPage, error) {
	if err := ctx.Err(); err != nil {
		return client.EventPage{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ring.listAfter(query), nil
}

func (s *MemoryEventJournalStore) Subscribe() (<-chan struct{}, func()) {
	return s.subs.subscribe()
}

func (s *MemoryEventJournalStore) Close() error {
	s.subs.close()
	return nil
}
