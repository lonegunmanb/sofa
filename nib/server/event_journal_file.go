package server

import (
	"context"
	"errors"
	"os"

	"github.com/lonegunmanb/sofa/nib/client"
)

type FileEventJournalStore struct {
	file         *os.File
	droppedLines int
	// renameFile observes individual replace attempts when set; nil uses the platform default.
	renameFile func(oldPath, newPath string) error
}

func NewFileEventJournalStore(string, EventJournalConfig) (*FileEventJournalStore, error) {
	return &FileEventJournalStore{}, nil
}
func (*FileEventJournalStore) Append(context.Context, client.JournalEvent) (client.JournalEvent, bool, error) {
	return client.JournalEvent{}, false, errors.New("pending implementation")
}
func (*FileEventJournalStore) ListAfter(context.Context, EventJournalQuery) (client.EventPage, error) {
	return client.EventPage{}, errors.New("pending implementation")
}
func (*FileEventJournalStore) Subscribe() (<-chan struct{}, func()) {
	return make(chan struct{}), func() {}
}
func (*FileEventJournalStore) Close() error { return nil }
