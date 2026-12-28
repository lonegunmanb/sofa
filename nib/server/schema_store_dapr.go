package server

import (
	"context"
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
	schemaStoreDaprStateKey    = "nib:schemas:v1"
	schemaStoreDaprMaxAttempts = 8
)

// DaprSchemaStore is a SchemaStore backed by one Dapr state key.
type DaprSchemaStore struct {
	client      DaprStateClient
	cfg         SchemaStoreConfig
	mu          sync.RWMutex
	cacheValid  bool
	cachedEtag  string
	cachedItems map[string]client.ExecutorSchema
	closed      bool
}

// NewDaprSchemaStore constructs a Dapr-backed schema store.
func NewDaprSchemaStore(stateClient DaprStateClient, cfg SchemaStoreConfig) SchemaStore {
	return &DaprSchemaStore{
		client: stateClient,
		cfg:    normalizeSchemaStoreConfig(cfg),
	}
}

// Put implements SchemaStore.
func (s *DaprSchemaStore) Put(ctx context.Context, schema client.ExecutorSchema) (client.ExecutorSchema, error) {
	prepared, err := prepareSchemaForPut(schema, s.cfg.Clock())
	if err != nil {
		return client.ExecutorSchema{}, err
	}
	return s.writeWithRetry(ctx, prepared)
}

func (s *DaprSchemaStore) writeWithRetry(ctx context.Context, prepared client.ExecutorSchema) (client.ExecutorSchema, error) {
	if s.isClosed() {
		return client.ExecutorSchema{}, errors.New("schema store is closed")
	}
	if s.client == nil {
		return client.ExecutorSchema{}, errors.New("schema store: dapr state client is not configured")
	}
	var lastErr error
	for attempt := 0; attempt < schemaStoreDaprMaxAttempts; attempt++ {
		if err := checkSchemaStoreContext(ctx); err != nil {
			return client.ExecutorSchema{}, err
		}
		retry, err := s.writeAttempt(ctx, prepared)
		if err == nil {
			return cloneExecutorSchema(prepared), nil
		}
		if !retry {
			return client.ExecutorSchema{}, err
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("schema store: optimistic concurrency retries exhausted")
	}
	return client.ExecutorSchema{}, lastErr
}

func (s *DaprSchemaStore) writeAttempt(ctx context.Context, prepared client.ExecutorSchema) (bool, error) {
	item, err := s.client.GetState(ctx, daprhost.StateStoreComponentName, schemaStoreDaprStateKey)
	if err != nil {
		return false, fmt.Errorf("schema store: get state: %w", err)
	}
	items, err := schemaItemsForWrite(item)
	if err != nil {
		return false, err
	}
	key := schemaStoreKey(prepared)
	items[key] = prepared
	items = evictSchemaMap(items, key, s.cfg.MaxSchemas)
	raw, err := s.encodeWithinLimit(items, key)
	if err != nil {
		return false, err
	}
	etag := ""
	if item != nil {
		etag = item.Etag
	}
	if err := s.client.SaveBulkState(ctx, daprhost.StateStoreComponentName, newSchemaSetStateItem(etag, raw)); err != nil {
		return s.classifySchemaSaveError(ctx, etag, err)
	}
	s.clearCache()
	return false, nil
}

func schemaItemsForWrite(item *daprclient.StateItem) (map[string]client.ExecutorSchema, error) {
	if item == nil || len(item.Value) == 0 {
		return make(map[string]client.ExecutorSchema), nil
	}
	return decodeSchemaSnapshot(item.Value)
}

func (s *DaprSchemaStore) encodeWithinLimit(items map[string]client.ExecutorSchema, keepKey string) ([]byte, error) {
	slice := schemaMapToSlice(items)
	raw, err := encodeSchemaSliceSnapshot(slice)
	if err != nil {
		return nil, err
	}
	for len(raw) > s.cfg.MaxPayloadBytes && len(slice) > 1 {
		next, ok := evictOneSchema(slice, keepKey)
		if !ok {
			break
		}
		slice = next
		raw, err = encodeSchemaSliceSnapshot(slice)
		if err != nil {
			return nil, err
		}
	}
	if len(raw) > s.cfg.MaxPayloadBytes {
		return nil, fmt.Errorf("%w: serialized snapshot exceeds %d bytes", ErrSchemaPayloadTooLarge, s.cfg.MaxPayloadBytes)
	}
	return raw, nil
}

func newSchemaSetStateItem(etag string, raw []byte) *daprclient.SetStateItem {
	item := &daprclient.SetStateItem{
		Key:   schemaStoreDaprStateKey,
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

func (s *DaprSchemaStore) classifySchemaSaveError(ctx context.Context, etag string, saveErr error) (bool, error) {
	if ctxErr := checkSchemaStoreContext(ctx); ctxErr != nil {
		return false, ctxErr
	}
	if errors.Is(saveErr, ErrInvalidSchema) || errors.Is(saveErr, ErrSchemaPayloadTooLarge) {
		return false, saveErr
	}
	if isSchemaSaveConflict(saveErr) {
		return true, fmt.Errorf("schema store: save state: %w", saveErr)
	}
	if etag == "" {
		exists, verifyErr := s.bootstrapSchemaStateExists(ctx)
		if verifyErr != nil {
			return false, fmt.Errorf("schema store: save state: %w; verify bootstrap: %w", saveErr, verifyErr)
		}
		if exists {
			return true, fmt.Errorf("schema store: save state: %w", saveErr)
		}
	}
	return false, fmt.Errorf("schema store: save state: %w", saveErr)
}

func isSchemaSaveConflict(err error) bool {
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

func (s *DaprSchemaStore) bootstrapSchemaStateExists(ctx context.Context) (bool, error) {
	item, err := s.client.GetState(ctx, daprhost.StateStoreComponentName, schemaStoreDaprStateKey)
	if err != nil {
		return false, err
	}
	return item != nil && (item.Etag != "" || len(item.Value) > 0), nil
}

// Get implements SchemaStore.
func (s *DaprSchemaStore) Get(ctx context.Context, service, executor string) (client.ExecutorSchema, bool, error) {
	items, err := s.loadForRead(ctx)
	if err != nil {
		return client.ExecutorSchema{}, false, err
	}
	schema, ok := items[service+"/"+executor]
	if !ok {
		return client.ExecutorSchema{}, false, nil
	}
	return cloneExecutorSchema(schema), true, nil
}

// List implements SchemaStore.
func (s *DaprSchemaStore) List(ctx context.Context) ([]client.ExecutorSchema, error) {
	items, err := s.loadForRead(ctx)
	if err != nil {
		return nil, err
	}
	return sortedSchemaList(items), nil
}

func (s *DaprSchemaStore) loadForRead(ctx context.Context) (map[string]client.ExecutorSchema, error) {
	if s.isClosed() {
		return nil, errors.New("schema store is closed")
	}
	if s.client == nil {
		return nil, errors.New("schema store: dapr state client is not configured")
	}
	if err := checkSchemaStoreContext(ctx); err != nil {
		return nil, err
	}
	item, err := s.client.GetState(ctx, daprhost.StateStoreComponentName, schemaStoreDaprStateKey)
	if err != nil {
		return nil, fmt.Errorf("schema store: get state: %w", err)
	}
	if item == nil || len(item.Value) == 0 {
		s.clearCache()
		return make(map[string]client.ExecutorSchema), nil
	}
	if item.Etag != "" {
		if cached, ok := s.cachedState(item.Etag); ok {
			return cached, nil
		}
	}
	items, err := decodeSchemaSnapshot(item.Value)
	if err != nil {
		return nil, err
	}
	if item.Etag != "" {
		s.storeCache(item.Etag, items)
	} else {
		s.clearCache()
	}
	return items, nil
}

func (s *DaprSchemaStore) isClosed() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.closed
}

func (s *DaprSchemaStore) cachedState(etag string) (map[string]client.ExecutorSchema, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.cacheValid || s.cachedEtag != etag || s.cachedItems == nil {
		return nil, false
	}
	return s.cachedItems, true
}

func (s *DaprSchemaStore) storeCache(etag string, items map[string]client.ExecutorSchema) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cacheValid = true
	s.cachedEtag = etag
	s.cachedItems = items
}

func (s *DaprSchemaStore) clearCache() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cacheValid = false
	s.cachedEtag = ""
	s.cachedItems = nil
}

// Close implements SchemaStore.
func (s *DaprSchemaStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.cacheValid = false
	s.cachedEtag = ""
	s.cachedItems = nil
	return nil
}
