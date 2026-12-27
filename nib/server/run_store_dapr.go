package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	runStoreStateKey    = "nib:runs:v1"
	runStoreMaxAttempts = 8
)

// DaprRunStore is a RunStore backed by one Dapr state key.
type DaprRunStore struct {
	client     DaprStateClient
	cfg        RunStoreConfig
	mu         sync.RWMutex
	cacheValid bool
	cachedEtag string
	cachedRuns map[string]client.RunRecord
	closed     bool
}

// NewDaprRunStore constructs a Dapr-backed run store.
func NewDaprRunStore(stateClient DaprStateClient, cfg RunStoreConfig) RunStore {
	return &DaprRunStore{
		client: stateClient,
		cfg:    normalizeRunStoreConfig(cfg),
	}
}

// Upsert implements RunStore.
func (s *DaprRunStore) Upsert(ctx context.Context, req client.UpsertRunRequest, replacePlanned bool) (client.RunRecord, error) {
	if err := validateUpsertRunRequest(req); err != nil {
		return client.RunRecord{}, err
	}
	return s.writeWithRetry(ctx, req.RunID, func(items map[string]client.RunRecord, now time.Time) (client.RunRecord, bool, error) {
		record, err := buildUpsertRunRecord(items, req, replacePlanned, now)
		if err != nil {
			return client.RunRecord{}, false, err
		}
		return record, true, nil
	})
}

// AttachTasks implements RunStore.
func (s *DaprRunStore) AttachTasks(ctx context.Context, runRef model.RunRef, namespace string, taskIDs []string) (client.RunRecord, error) {
	if err := validateRunAttachment(runRef, namespace, taskIDs); err != nil {
		return client.RunRecord{}, err
	}
	return s.writeWithRetry(ctx, runRef.RunID, func(items map[string]client.RunRecord, now time.Time) (client.RunRecord, bool, error) {
		return buildAttachRunRecord(items, runRef, namespace, taskIDs, now)
	})
}

// Get implements RunStore.
func (s *DaprRunStore) Get(ctx context.Context, runID string) (client.RunRecord, bool, error) {
	items, err := s.loadForRead(ctx)
	if err != nil {
		return client.RunRecord{}, false, err
	}
	record, ok := items[runID]
	if !ok {
		return client.RunRecord{}, false, nil
	}
	return cloneRunRecord(record), true, nil
}

// List implements RunStore.
func (s *DaprRunStore) List(ctx context.Context) ([]client.RunRecord, error) {
	items, err := s.loadForRead(ctx)
	if err != nil {
		return nil, err
	}
	return sortedRunList(items), nil
}

// Close implements RunStore.
func (s *DaprRunStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.cacheValid = false
	s.cachedEtag = ""
	s.cachedRuns = nil
	return nil
}

func (s *DaprRunStore) loadForRead(ctx context.Context) (map[string]client.RunRecord, error) {
	if s.isClosed() {
		return nil, errors.New("run store is closed")
	}
	if s.client == nil {
		return nil, errors.New("run store: dapr state client is not configured")
	}
	if err := checkRunStoreContext(ctx); err != nil {
		return nil, err
	}
	item, err := s.client.GetState(ctx, daprhost.StateStoreComponentName, runStoreStateKey)
	if err != nil {
		return nil, fmt.Errorf("run store: get state: %w", err)
	}
	if item == nil || len(item.Value) == 0 {
		s.clearRunCache()
		return make(map[string]client.RunRecord), nil
	}
	if item.Etag != "" {
		if cached, ok := s.cachedRunState(item.Etag); ok {
			return cached, nil
		}
	}
	items, err := decodeRunSnapshot(item.Value)
	if err != nil {
		return nil, err
	}
	if item.Etag != "" {
		s.storeRunCache(item.Etag, items)
	} else {
		s.clearRunCache()
	}
	return items, nil
}

func (s *DaprRunStore) isClosed() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.closed
}

func (s *DaprRunStore) cachedRunState(etag string) (map[string]client.RunRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.cacheValid || s.cachedEtag != etag {
		return nil, false
	}
	return s.cachedRuns, true
}

func (s *DaprRunStore) storeRunCache(etag string, items map[string]client.RunRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cacheValid = true
	s.cachedEtag = etag
	s.cachedRuns = items
}

func (s *DaprRunStore) clearRunCache() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cacheValid = false
	s.cachedEtag = ""
	s.cachedRuns = nil
}

func (s *DaprRunStore) writeWithRetry(
	ctx context.Context,
	currentRunID string,
	apply func(map[string]client.RunRecord, time.Time) (client.RunRecord, bool, error),
) (client.RunRecord, error) {
	if s.isClosed() {
		return client.RunRecord{}, errors.New("run store is closed")
	}
	if s.client == nil {
		return client.RunRecord{}, errors.New("run store: dapr state client is not configured")
	}
	var lastErr error
	for attempt := 0; attempt < runStoreMaxAttempts; attempt++ {
		if err := checkRunStoreContext(ctx); err != nil {
			return client.RunRecord{}, err
		}
		record, changed, retry, err := s.writeAttempt(ctx, currentRunID, apply)
		if err == nil {
			if changed {
				s.clearRunCache()
			}
			return record, nil
		}
		if !retry {
			return client.RunRecord{}, err
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("run store: optimistic concurrency retries exhausted")
	}
	return client.RunRecord{}, lastErr
}

func (s *DaprRunStore) writeAttempt(
	ctx context.Context,
	currentRunID string,
	apply func(map[string]client.RunRecord, time.Time) (client.RunRecord, bool, error),
) (client.RunRecord, bool, bool, error) {
	item, err := s.client.GetState(ctx, daprhost.StateStoreComponentName, runStoreStateKey)
	if err != nil {
		return client.RunRecord{}, false, false, fmt.Errorf("run store: get state: %w", err)
	}
	if item == nil {
		item = &daprclient.StateItem{}
	}
	items := make(map[string]client.RunRecord)
	if len(item.Value) > 0 {
		items, err = decodeRunSnapshot(item.Value)
		if err != nil {
			return client.RunRecord{}, false, false, err
		}
	}
	record, changed, err := apply(items, s.cfg.Clock().UTC())
	if err != nil {
		return client.RunRecord{}, false, false, err
	}
	if !changed {
		return cloneRunRecord(record), false, false, nil
	}
	items[record.RunID] = record
	raw, err := s.encodeBoundedRunState(items, currentRunID)
	if err != nil {
		return client.RunRecord{}, false, false, err
	}
	setItem := newRunSetStateItem(item.Etag, raw)
	if err := s.client.SaveBulkState(ctx, daprhost.StateStoreComponentName, setItem); err != nil {
		retry, saveErr := s.classifyRunSaveError(ctx, item.Etag, err)
		return client.RunRecord{}, false, retry, saveErr
	}
	return cloneRunRecord(record), true, false, nil
}

func (s *DaprRunStore) encodeBoundedRunState(items map[string]client.RunRecord, currentRunID string) ([]byte, error) {
	runs := make([]client.RunRecord, 0, len(items))
	for _, record := range items {
		runs = append(runs, cloneRunRecord(record))
	}
	sortRunRecords(runs)
	for len(runs) > s.cfg.MaxRuns && len(runs) > 1 {
		victim := oldestOtherRunIndex(runs, currentRunID)
		if victim < 0 {
			break
		}
		runs = removeRunAt(runs, victim)
	}
	encoded, err := encodeRunRecordEntries(runs)
	if err != nil {
		return nil, err
	}
	prefix, suffix, err := runSnapshotFraming()
	if err != nil {
		return nil, err
	}
	total := runSnapshotEncodedSize(prefix, suffix, encoded)
	for total > s.cfg.MaxPayloadBytes && len(encoded) > 1 {
		victim := oldestOtherEncodedRunIndex(encoded, currentRunID)
		if victim < 0 {
			break
		}
		total -= len(encoded[victim].raw) + 1
		encoded = removeEncodedRunAt(encoded, victim)
	}
	if total > s.cfg.MaxPayloadBytes {
		return nil, ErrRunPayloadTooLarge
	}
	return assembleRunSnapshot(prefix, suffix, encoded), nil
}

type encodedRunRecord struct {
	record client.RunRecord
	raw    []byte
}

func encodeRunRecordEntries(runs []client.RunRecord) ([]encodedRunRecord, error) {
	encoded := make([]encodedRunRecord, len(runs))
	for index, record := range runs {
		raw, err := json.Marshal(record)
		if err != nil {
			return nil, fmt.Errorf("run store: encode snapshot: %w", err)
		}
		encoded[index] = encodedRunRecord{record: record, raw: raw}
	}
	return encoded, nil
}

func runSnapshotFraming() ([]byte, []byte, error) {
	empty, err := json.Marshal(runStoreSnapshot{
		Version: runStoreSnapshotVersion,
		Runs:    []client.RunRecord{},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("run store: encode snapshot: %w", err)
	}
	if len(empty) < 2 || empty[len(empty)-2] != ']' || empty[len(empty)-1] != '}' {
		return nil, nil, errors.New("run store: unexpected snapshot framing")
	}
	return empty[:len(empty)-2], empty[len(empty)-2:], nil
}

func runSnapshotEncodedSize(prefix, suffix []byte, encoded []encodedRunRecord) int {
	total := len(prefix) + len(suffix)
	if len(encoded) > 0 {
		total += len(encoded) - 1
	}
	for _, entry := range encoded {
		total += len(entry.raw)
	}
	return total
}

func assembleRunSnapshot(prefix, suffix []byte, encoded []encodedRunRecord) []byte {
	out := make([]byte, 0)
	out = append(out, prefix...)
	for index, entry := range encoded {
		if index > 0 {
			out = append(out, ',')
		}
		out = append(out, entry.raw...)
	}
	out = append(out, suffix...)
	return out
}

func oldestOtherRunIndex(runs []client.RunRecord, protectedID string) int {
	victim := -1
	for index, record := range runs {
		if record.RunID == protectedID {
			continue
		}
		if victim == -1 || runRecordOlder(record, runs[victim]) {
			victim = index
		}
	}
	return victim
}

func removeRunAt(runs []client.RunRecord, index int) []client.RunRecord {
	copy(runs[index:], runs[index+1:])
	runs[len(runs)-1] = client.RunRecord{}
	return runs[:len(runs)-1]
}

func oldestOtherEncodedRunIndex(runs []encodedRunRecord, protectedID string) int {
	victim := -1
	for index := range runs {
		if runs[index].record.RunID == protectedID {
			continue
		}
		if victim == -1 || runRecordOlder(runs[index].record, runs[victim].record) {
			victim = index
		}
	}
	return victim
}

func removeEncodedRunAt(runs []encodedRunRecord, index int) []encodedRunRecord {
	copy(runs[index:], runs[index+1:])
	runs[len(runs)-1] = encodedRunRecord{}
	return runs[:len(runs)-1]
}

func runRecordOlder(left, right client.RunRecord) bool {
	if !left.UpdatedAt.Equal(right.UpdatedAt) {
		return left.UpdatedAt.Before(right.UpdatedAt)
	}
	return left.RunID < right.RunID
}

func newRunSetStateItem(etag string, raw []byte) *daprclient.SetStateItem {
	item := &daprclient.SetStateItem{
		Key:   runStoreStateKey,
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

func (s *DaprRunStore) classifyRunSaveError(ctx context.Context, etag string, saveErr error) (bool, error) {
	if ctxErr := checkRunStoreContext(ctx); ctxErr != nil {
		return false, ctxErr
	}
	if isDeterministicRunError(saveErr) {
		return false, saveErr
	}
	if isRunSaveConflict(saveErr) {
		return true, fmt.Errorf("run store: save state: %w", saveErr)
	}
	if etag == "" {
		exists, verifyErr := s.bootstrapRunStateExists(ctx)
		if verifyErr != nil {
			return false, fmt.Errorf("run store: save state: %w; verify bootstrap: %w", saveErr, verifyErr)
		}
		if exists {
			return true, fmt.Errorf("run store: save state: %w", saveErr)
		}
	}
	return false, fmt.Errorf("run store: save state: %w", saveErr)
}

func isDeterministicRunError(err error) bool {
	return errors.Is(err, ErrRunNamespaceConflict) ||
		errors.Is(err, ErrInvalidRunRecord) ||
		errors.Is(err, ErrRunPayloadTooLarge)
}

func isRunSaveConflict(err error) bool {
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

func (s *DaprRunStore) bootstrapRunStateExists(ctx context.Context) (bool, error) {
	item, err := s.client.GetState(ctx, daprhost.StateStoreComponentName, runStoreStateKey)
	if err != nil {
		return false, err
	}
	return item != nil && (item.Etag != "" || len(item.Value) > 0), nil
}
