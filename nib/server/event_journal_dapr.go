package server

import (
	"context"
	"errors"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/nib/client"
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

type DaprEventJournalStore struct {
	// onSnapshotDecode observes actual snapshot decoding when set.
	onSnapshotDecode func()
}

func NewDaprEventJournalStore(DaprStateClient, EventJournalConfig) *DaprEventJournalStore {
	return &DaprEventJournalStore{}
}
func NewDaprEventJournalStoreWithProvider(DaprClientProvider, EventJournalConfig) *DaprEventJournalStore {
	return &DaprEventJournalStore{}
}
func (*DaprEventJournalStore) Append(context.Context, client.JournalEvent) (client.JournalEvent, bool, error) {
	return client.JournalEvent{}, false, errors.New("pending implementation")
}
func (*DaprEventJournalStore) ListAfter(context.Context, EventJournalQuery) (client.EventPage, error) {
	return client.EventPage{}, errors.New("pending implementation")
}
func (*DaprEventJournalStore) Subscribe() (<-chan struct{}, func()) {
	return make(chan struct{}), func() {}
}
func (*DaprEventJournalStore) Close() error { return nil }
