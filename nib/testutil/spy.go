package testutil

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dapr/go-sdk/actor"
	"github.com/dapr/go-sdk/client"
)

var (
	// ErrNilStateManager is returned by CountingStateManager operations when
	// constructed with a nil underlying actor.StateManagerContext.
	ErrNilStateManager = errors.New("testutil: underlying StateManagerContext is nil")
	// ErrNilDaprClient is returned by CountingActorStateClient operations when
	// constructed with a nil underlying Dapr client.Client.
	ErrNilDaprClient = errors.New("testutil: underlying Dapr client is nil")
)

// IOCounter records independent atomic storage I/O counts and byte totals.
type IOCounter struct {
	Reads        atomic.Int64
	Writes       atomic.Int64
	Deletes      atomic.Int64
	BytesRead    atomic.Int64
	BytesWritten atomic.Int64
}

// RecordRead increments Reads by 1 and adds non-negative n to BytesRead.
func (c *IOCounter) RecordRead(n int64) {
	c.Reads.Add(1)
	if n > 0 {
		c.BytesRead.Add(n)
	}
}

// RecordWrite increments Writes by 1 and adds non-negative n to BytesWritten.
func (c *IOCounter) RecordWrite(n int64) {
	c.Writes.Add(1)
	if n > 0 {
		c.BytesWritten.Add(n)
	}
}

// RecordDelete increments Deletes by 1.
func (c *IOCounter) RecordDelete() {
	c.Deletes.Add(1)
}

// Reset zeroes all counters.
func (c *IOCounter) Reset() {
	c.Reads.Store(0)
	c.Writes.Store(0)
	c.Deletes.Store(0)
	c.BytesRead.Store(0)
	c.BytesWritten.Store(0)
}

// CountingStateManager wraps any actor.StateManagerContext with logical I/O
// counters and rollback-pure fault injection for loads, saves, and deletes.
//
// CountingStateManager never invokes json.Marshal or user MarshalJSON methods
// on staged values or read replies, so wrapping a state manager cannot alter
// serialization side effects or persisted payloads. BytesRead and BytesWritten
// are recorded only for raw byte/string values; for exact downstream physical
// backend I/O and serialized JSON wire-byte accounting with
// daprhost.NewActorStateManager, wrap the Dapr client with
// CountingActorStateClient.
type CountingStateManager struct {
	IOCounter

	inner        actor.StateManagerContext
	loadFaults   FaultSchedule
	saveFaults   FaultSchedule
	deleteFaults FaultSchedule

	mu         sync.Mutex
	stagedKeys map[string]int64
}

var _ actor.StateManagerContext = (*CountingStateManager)(nil)

// NewCountingStateManager wraps inner with logical I/O accounting and fault
// injection.
func NewCountingStateManager(inner actor.StateManagerContext) *CountingStateManager {
	return &CountingStateManager{inner: inner}
}

// FailNextLoad schedules err on the next Contains or Get call without touching
// the underlying state manager.
func (c *CountingStateManager) FailNextLoad(err error) {
	c.loadFaults.FailNext(err)
}

// FailNextSave schedules err on the next Save call without committing staged
// mutations to the underlying state manager.
func (c *CountingStateManager) FailNextSave(err error) {
	c.saveFaults.FailNext(err)
}

// FailNextDelete schedules err on the next Remove call without mutating the
// underlying state manager.
func (c *CountingStateManager) FailNextDelete(err error) {
	c.deleteFaults.FailNext(err)
}

// Add delegates to the wrapped state manager and tracks raw byte size if value
// is already a byte slice or string.
func (c *CountingStateManager) Add(ctx context.Context, stateName string, value any) error {
	if c.inner == nil {
		return ErrNilStateManager
	}
	if err := c.inner.Add(ctx, stateName, value); err != nil {
		return err
	}
	c.setStagedKey(stateName, rawByteSize(value))
	return nil
}

// Get checks injected load faults before delegating to the wrapped state
// manager and records a logical read (plus raw byte size when reply is a raw
// byte/string pointer) without invoking any marshaler.
func (c *CountingStateManager) Get(ctx context.Context, stateName string, reply any) error {
	if c.inner == nil {
		return ErrNilStateManager
	}
	if err := c.loadFaults.Next(); err != nil {
		return err
	}
	err := c.inner.Get(ctx, stateName, reply)
	if err != nil {
		c.RecordRead(0)
		return err
	}
	c.RecordRead(rawByteSize(reply))
	return nil
}

// Set delegates to the wrapped state manager and tracks raw byte size if value
// is already a byte slice or string.
func (c *CountingStateManager) Set(ctx context.Context, stateName string, value any) error {
	if c.inner == nil {
		return ErrNilStateManager
	}
	if err := c.inner.Set(ctx, stateName, value); err != nil {
		return err
	}
	c.setStagedKey(stateName, rawByteSize(value))
	return nil
}

// SetWithTTL delegates to the wrapped state manager and tracks raw byte size
// if value is already a byte slice or string.
func (c *CountingStateManager) SetWithTTL(ctx context.Context, stateName string, value any, ttl time.Duration) error {
	if c.inner == nil {
		return ErrNilStateManager
	}
	if err := c.inner.SetWithTTL(ctx, stateName, value, ttl); err != nil {
		return err
	}
	c.setStagedKey(stateName, rawByteSize(value))
	return nil
}

// Remove checks injected delete faults before delegating to the wrapped state
// manager so an injected failure never mutates underlying state.
func (c *CountingStateManager) Remove(ctx context.Context, stateName string) error {
	if c.inner == nil {
		return ErrNilStateManager
	}
	if err := c.deleteFaults.Next(); err != nil {
		return err
	}
	if err := c.inner.Remove(ctx, stateName); err != nil {
		return err
	}
	c.deleteStagedKey(stateName)
	c.RecordDelete()
	return nil
}

// Contains checks injected load faults before delegating to the wrapped state
// manager.
func (c *CountingStateManager) Contains(ctx context.Context, stateName string) (bool, error) {
	if c.inner == nil {
		return false, ErrNilStateManager
	}
	if err := c.loadFaults.Next(); err != nil {
		return false, err
	}
	return c.inner.Contains(ctx, stateName)
}

// Save checks injected save faults before committing to the wrapped state
// manager. An injected save fault returns without calling inner.Save and
// without incrementing Writes or BytesWritten.
func (c *CountingStateManager) Save(ctx context.Context) error {
	if c.inner == nil {
		return ErrNilStateManager
	}
	if err := c.saveFaults.Next(); err != nil {
		return err
	}

	c.mu.Lock()
	pending := c.stagedKeys
	c.stagedKeys = nil
	c.mu.Unlock()

	if err := c.inner.Save(ctx); err != nil {
		c.restoreStagedKeys(pending)
		return err
	}

	var bytesWritten int64
	for _, n := range pending {
		bytesWritten += n
	}
	c.RecordWrite(bytesWritten)
	return nil
}

// Flush clears pending staged byte accounting and delegates to inner.Flush.
func (c *CountingStateManager) Flush(ctx context.Context) {
	c.mu.Lock()
	c.stagedKeys = nil
	c.mu.Unlock()
	if c.inner != nil {
		c.inner.Flush(ctx)
	}
}

func (c *CountingStateManager) setStagedKey(stateName string, n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stagedKeys == nil {
		c.stagedKeys = make(map[string]int64)
	}
	c.stagedKeys[stateName] = n
}

func (c *CountingStateManager) deleteStagedKey(stateName string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.stagedKeys, stateName)
}

func (c *CountingStateManager) restoreStagedKeys(pending map[string]int64) {
	if len(pending) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stagedKeys == nil {
		c.stagedKeys = pending
		return
	}
	for k, v := range pending {
		if _, exists := c.stagedKeys[k]; !exists {
			c.stagedKeys[k] = v
		}
	}
}

// rawByteSize returns the byte length of already-serialized byte/string
// payloads without ever invoking json.Marshal or user MarshalJSON methods.
func rawByteSize(v any) int64 {
	switch x := v.(type) {
	case []byte:
		return int64(len(x))
	case *[]byte:
		if x != nil {
			return int64(len(*x))
		}
	case json.RawMessage:
		return int64(len(x))
	case *json.RawMessage:
		if x != nil {
			return int64(len(*x))
		}
	case string:
		return int64(len(x))
	case *string:
		if x != nil {
			return int64(len(*x))
		}
	}
	return 0
}

// CountingActorStateClient wraps a Dapr client.Client at the raw actor-state
// storage boundary (GetActorState and SaveStateTransactionally) so tests
// observe exact physical backend reads, transactions, deletes, and serialized
// wire bytes downstream of daprhost.NewActorStateManager without invoking any
// user marshalers.
type CountingActorStateClient struct {
	IOCounter
	client.Client

	loadFaults FaultSchedule
	saveFaults FaultSchedule
}

// NewCountingActorStateClient wraps inner with exact downstream actor-state
// I/O accounting and rollback-pure fault injection.
func NewCountingActorStateClient(inner client.Client) *CountingActorStateClient {
	return &CountingActorStateClient{Client: inner}
}

// FailNextLoad schedules err on the next GetActorState call without invoking
// the wrapped client.
func (c *CountingActorStateClient) FailNextLoad(err error) {
	c.loadFaults.FailNext(err)
}

// FailNextSave schedules err on the next SaveStateTransactionally call without
// invoking the wrapped client.
func (c *CountingActorStateClient) FailNextSave(err error) {
	c.saveFaults.FailNext(err)
}

// GetActorState checks injected load faults, delegates to the wrapped client,
// and records one backend read plus the exact response payload byte length.
func (c *CountingActorStateClient) GetActorState(
	ctx context.Context,
	req *client.GetActorStateRequest,
) (*client.GetActorStateResponse, error) {
	if c.Client == nil {
		return nil, ErrNilDaprClient
	}
	if err := c.loadFaults.Next(); err != nil {
		return nil, err
	}
	resp, err := c.Client.GetActorState(ctx, req)
	if err != nil {
		c.RecordRead(0)
		return resp, err
	}
	var n int64
	if resp != nil {
		n = int64(len(resp.Data))
	}
	c.RecordRead(n)
	return resp, nil
}

// SaveStateTransactionally checks injected save faults, delegates to the
// wrapped client, and on success records one backend write transaction, delete
// operation count, and exact serialized value bytes across all operations.
func (c *CountingActorStateClient) SaveStateTransactionally(
	ctx context.Context,
	actorType, actorID string,
	operations []*client.ActorStateOperation,
) error {
	if c.Client == nil {
		return ErrNilDaprClient
	}
	if err := c.saveFaults.Next(); err != nil {
		return err
	}
	if err := c.Client.SaveStateTransactionally(ctx, actorType, actorID, operations); err != nil {
		return err
	}
	var written int64
	for _, op := range operations {
		if op == nil {
			continue
		}
		if op.OperationType == "delete" {
			c.RecordDelete()
			continue
		}
		written += int64(len(op.Value))
	}
	c.RecordWrite(written)
	return nil
}

// Counter is a lightweight concurrency-safe call counter for exact count
// assertions in place of wall-clock sleeps.
type Counter struct {
	n atomic.Int64
}

// Inc increments the counter by 1 and returns the new value.
func (c *Counter) Inc() int64 {
	return c.n.Add(1)
}

// Add adds delta to the counter and returns the new value.
func (c *Counter) Add(delta int64) int64 {
	return c.n.Add(delta)
}

// Load returns the current counter value.
func (c *Counter) Load() int64 {
	return c.n.Load()
}

// Reset sets the counter back to zero.
func (c *Counter) Reset() {
	c.n.Store(0)
}

// CallSpy records typed arguments passed to an RPC, callback, or handler in a
// concurrency-safe slice and supports deterministic channel-based waiting.
// A zero-value CallSpy is ready to use.
type CallSpy[T any] struct {
	mu      sync.Mutex
	calls   []T
	waiters []callWaiter
}

type callWaiter struct {
	target int
	ch     chan struct{}
}

// NewCallSpy returns an empty CallSpy.
func NewCallSpy[T any]() *CallSpy[T] {
	return &CallSpy[T]{}
}

// Record appends arg to the recorded calls and wakes any WaitForCount callers
// whose target count has been reached.
func (s *CallSpy[T]) Record(arg T) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.calls = append(s.calls, arg)
	count := len(s.calls)
	if len(s.waiters) == 0 {
		return
	}
	remaining := s.waiters[:0]
	for _, w := range s.waiters {
		if count >= w.target {
			close(w.ch)
			continue
		}
		remaining = append(remaining, w)
	}
	s.waiters = remaining
}

// Count returns the exact number of recorded calls.
func (s *CallSpy[T]) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

// Calls returns a defensive copy of all recorded arguments in call order.
func (s *CallSpy[T]) Calls() []T {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// Last returns the most recently recorded argument and true, or the zero value
// and false if no calls have been recorded.
func (s *CallSpy[T]) Last() (T, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) == 0 {
		var zero T
		return zero, false
	}
	return s.calls[len(s.calls)-1], true
}

// WaitForCount blocks until at least n calls have been recorded or ctx is
// canceled, avoiding wall-clock polling sleeps in concurrency tests.
func (s *CallSpy[T]) WaitForCount(ctx context.Context, n int) error {
	if n <= 0 {
		return nil
	}
	s.mu.Lock()
	if len(s.calls) >= n {
		s.mu.Unlock()
		return nil
	}
	ch := make(chan struct{})
	s.waiters = append(s.waiters, callWaiter{target: n, ch: ch})
	s.mu.Unlock()

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		s.removeWaiter(ch)
		return ctx.Err()
	}
}

func (s *CallSpy[T]) removeWaiter(ch chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, w := range s.waiters {
		if w.ch == ch {
			s.waiters = append(s.waiters[:i], s.waiters[i+1:]...)
			return
		}
	}
}

// Reset clears all recorded calls. Existing waiters remain armed for future
// calls after the reset.
func (s *CallSpy[T]) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = nil
}
