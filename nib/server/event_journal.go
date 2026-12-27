package server

import (
	"context"
	"errors"
	"time"

	"github.com/lonegunmanb/sofa/nib/client"
)

const (
	DefaultEventJournalMaxEvents = 50000
	DefaultEventJournalMaxAge    = 7 * 24 * time.Hour
	DefaultEventPageLimit        = 100
	MaxEventPageLimit            = 500
)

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

type journalRing struct{}

func newJournalRing(EventJournalConfig) *journalRing { return &journalRing{} }
func (*journalRing) append(client.JournalEvent) (client.JournalEvent, bool, error) {
	return client.JournalEvent{}, false, errors.New("pending implementation")
}
func (*journalRing) listAfter(EventJournalQuery) client.EventPage { return client.EventPage{} }
func (*journalRing) restore(client.JournalEvent)                  {}

type MemoryEventJournalStore struct{}

func NewMemoryEventJournalStore(EventJournalConfig) *MemoryEventJournalStore {
	return &MemoryEventJournalStore{}
}
func (*MemoryEventJournalStore) Append(context.Context, client.JournalEvent) (client.JournalEvent, bool, error) {
	return client.JournalEvent{}, false, errors.New("pending implementation")
}
func (*MemoryEventJournalStore) ListAfter(context.Context, EventJournalQuery) (client.EventPage, error) {
	return client.EventPage{}, errors.New("pending implementation")
}
func (*MemoryEventJournalStore) Subscribe() (<-chan struct{}, func()) {
	return make(chan struct{}), func() {}
}
func (*MemoryEventJournalStore) Close() error { return nil }
