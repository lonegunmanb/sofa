package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/protocol"
)

type invokeCall struct {
	actorType string
	actorID   string
	method    string
	payload   []byte
}

type fakeInvoker struct {
	mu      sync.Mutex
	calls   []invokeCall
	handler func(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error)
}

func (f *fakeInvoker) InvokeActor(
	ctx context.Context,
	actorType, actorID, method string,
	payload []byte,
) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, invokeCall{
		actorType: actorType,
		actorID:   actorID,
		method:    method,
		payload:   append([]byte(nil), payload...),
	})
	handler := f.handler
	f.mu.Unlock()

	if handler != nil {
		return handler(ctx, actorType, actorID, method, payload)
	}
	return []byte(`{"accepted":true}`), nil
}

func (f *fakeInvoker) callsFor(method string) []invokeCall {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]invokeCall, 0, len(f.calls))
	for _, call := range f.calls {
		if call.method == method {
			out = append(out, call)
		}
	}
	return out
}

func (f *fakeInvoker) count(method string) int {
	return len(f.callsFor(method))
}

func waitFor(t *testing.T, ch <-chan struct{}, timeout time.Duration, message string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatal(message)
	}
}

func testOutboxEnvelope() protocol.OutboxEnvelope {
	return protocol.OutboxEnvelope{
		MessageID:       "msg-1",
		Boundary:        protocol.BoundaryNodeToRun,
		SenderActorType: "NodeActor",
		SenderActorID:   "node-1",
		TargetActorType: "RunActor",
		TargetActorID:   "run-1",
		TargetMethod:    "OnNodeEvent",
		Payload:         json.RawMessage(`{"run_id":"run-1","epoch":3}`),
		CreatedAt:       time.Now().UTC(),
	}
}

func testWakeEnvelope(actorType, actorID string) protocol.WakeEnvelope {
	return protocol.WakeEnvelope{
		TargetActorType: actorType,
		TargetActorID:   actorID,
		TargetMethod:    "Reconcile",
		Reason:          "node_event",
	}
}

func TestRelayBus_OutboxRoundTripSettlesSenderOutbox(t *testing.T) {
	t.Parallel()

	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, _, method string, _ []byte) ([]byte, error) {
			if method == "AckOutbox" {
				return []byte(`{"cleared":true,"empty":true}`), nil
			}
			return []byte(`{"accepted":true}`), nil
		},
	}
	bus, err := NewRelayBus(invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	env := testOutboxEnvelope()
	retry, dispatchErr := bus.DispatchOutbox(context.Background(), env)
	require.NoError(t, dispatchErr)
	assert.False(t, retry)

	targets := invoker.callsFor("OnNodeEvent")
	require.Len(t, targets, 1)
	assert.Equal(t, "RunActor", targets[0].actorType)
	assert.Equal(t, "run-1", targets[0].actorID)
	assert.JSONEq(t, string(env.Payload), string(targets[0].payload))

	acks := invoker.callsFor("AckOutbox")
	require.Len(t, acks, 1)
	assert.Equal(t, "NodeActor", acks[0].actorType)
	assert.Equal(t, "node-1", acks[0].actorID)

	var req protocol.AckOutboxReq
	require.NoError(t, json.Unmarshal(acks[0].payload, &req))
	assert.Equal(t, env.MessageID, req.MessageID)
	assert.Equal(t, protocol.AckAccepted, req.Verdict)
}

func TestDefaultClassifyVerdict(t *testing.T) {
	t.Parallel()

	errTransient := errors.New("connection reset")
	poisonPills := []string{
		"NOT_FOUND",
		"STALE_EPOCH",
		"INVALID_INPUT",
		"INVALID_DECISION",
		"PROTECTED_SOURCE_BRANCH",
		"BRANCH_OWNERSHIP_CONFLICT",
		"INVALID_BASE_SHA",
	}

	tests := []struct {
		name     string
		boundary protocol.HandoffBoundary
		response string
		err      error
		want     protocol.AckVerdict
	}{
		{
			name:     "invoke error is retryable",
			boundary: protocol.BoundaryNodeToRun,
			err:      errTransient,
			want:     protocol.AckRetryableError,
		},
		{
			name:     "stale epoch flag",
			boundary: protocol.BoundaryNodeToRun,
			response: `{"accepted":false,"stale_epoch":true}`,
			want:     protocol.AckStaleOrDeleted,
		},
		{
			name:     "ignored stale flag",
			boundary: protocol.BoundaryMergeToRun,
			response: `{"accepted":false,"ignored_stale":true}`,
			want:     protocol.AckStaleOrDeleted,
		},
		{
			name:     "deleted run",
			boundary: protocol.BoundaryNodeToRun,
			response: `{"accepted":false,"run_status":"DELETED"}`,
			want:     protocol.AckStaleOrDeleted,
		},
		{
			name:     "duplicate",
			boundary: protocol.BoundaryMergeToRun,
			response: `{"accepted":false,"duplicate":true}`,
			want:     protocol.AckDuplicateNoOp,
		},
		{
			name:     "accepted",
			boundary: protocol.BoundaryNodeToRun,
			response: `{"accepted":true}`,
			want:     protocol.AckAccepted,
		},
		{
			name:     "register managed branch ok",
			boundary: protocol.BoundaryNodeToRun,
			response: `{"ok":true}`,
			want:     protocol.AckAccepted,
		},
		{
			name:     "registry handled true",
			boundary: protocol.BoundaryRegistryToOwner,
			response: `{"handled":true}`,
			want:     protocol.AckAccepted,
		},
		{
			name:     "registry handled false still acknowledges",
			boundary: protocol.BoundaryRegistryToOwner,
			response: `{"handled":false}`,
			want:     protocol.AckAccepted,
		},
		{
			name:     "handled outside registry boundary is not enough",
			boundary: protocol.BoundaryMergeToRun,
			response: `{"handled":true}`,
			want:     protocol.AckRetryableError,
		},
		{
			name:     "empty payload is retryable",
			boundary: protocol.BoundaryNodeToRun,
			response: ``,
			want:     protocol.AckRetryableError,
		},
		{
			name:     "malformed payload is retryable",
			boundary: protocol.BoundaryNodeToRun,
			response: `{`,
			want:     protocol.AckRetryableError,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var raw []byte
			if tt.response != "" {
				raw = []byte(tt.response)
			}
			assert.Equal(t, tt.want, DefaultClassifyVerdict(tt.boundary, raw, tt.err))
		})
	}

	for _, code := range poisonPills {
		code := code
		t.Run("poison pill "+code, func(t *testing.T) {
			t.Parallel()
			raw, err := json.Marshal(map[string]any{
				"accepted":   false,
				"ok":         false,
				"error_code": code,
			})
			require.NoError(t, err)
			assert.Equal(t, protocol.AckStaleOrDeleted,
				DefaultClassifyVerdict(protocol.BoundaryMergeToRun, raw, nil))
		})
	}
}

func TestRelayBus_PoisonPillClearsWithoutRetry(t *testing.T) {
	t.Parallel()

	for _, code := range []string{
		"NOT_FOUND",
		"STALE_EPOCH",
		"INVALID_INPUT",
		"INVALID_DECISION",
		"PROTECTED_SOURCE_BRANCH",
		"BRANCH_OWNERSHIP_CONFLICT",
		"INVALID_BASE_SHA",
	} {
		code := code
		t.Run(code, func(t *testing.T) {
			t.Parallel()

			invoker := &fakeInvoker{
				handler: func(_ context.Context, _, _, method string, _ []byte) ([]byte, error) {
					if method == "AckOutbox" {
						return []byte(`{"cleared":true,"empty":true}`), nil
					}
					return []byte(`{"accepted":false,"error_code":"` + code + `"}`), nil
				},
			}
			var retryWaited atomic.Bool
			bus, err := NewRelayBus(invoker, WithRetryWait(func(context.Context, time.Duration) error {
				retryWaited.Store(true)
				return nil
			}))
			require.NoError(t, err)
			t.Cleanup(bus.Shutdown)

			retry, dispatchErr := bus.DispatchOutbox(context.Background(), testOutboxEnvelope())
			require.NoError(t, dispatchErr)
			assert.False(t, retry, "poison pill must never retry")
			assert.False(t, retryWaited.Load())

			acks := invoker.callsFor("AckOutbox")
			require.Len(t, acks, 1)
			var req protocol.AckOutboxReq
			require.NoError(t, json.Unmarshal(acks[0].payload, &req))
			assert.Equal(t, protocol.AckStaleOrDeleted, req.Verdict)
		})
	}
}

func TestRelayBus_StaleOrDeletedClearsWithoutRetry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		boundary protocol.HandoffBoundary
		response string
	}{
		{
			name:     "stale epoch",
			boundary: protocol.BoundaryNodeToRun,
			response: `{"accepted":false,"stale_epoch":true}`,
		},
		{
			name:     "deleted run",
			boundary: protocol.BoundaryNodeToRun,
			response: `{"accepted":false,"run_status":"DELETED"}`,
		},
		{
			name:     "ignored stale merge",
			boundary: protocol.BoundaryMergeToRun,
			response: `{"accepted":false,"ignored_stale":true}`,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			invoker := &fakeInvoker{
				handler: func(_ context.Context, _, _, method string, _ []byte) ([]byte, error) {
					if method == "AckOutbox" {
						return []byte(`{"cleared":true,"empty":true}`), nil
					}
					return []byte(tt.response), nil
				},
			}
			bus, err := NewRelayBus(invoker)
			require.NoError(t, err)
			t.Cleanup(bus.Shutdown)

			env := testOutboxEnvelope()
			env.Boundary = tt.boundary
			retry, dispatchErr := bus.DispatchOutbox(context.Background(), env)
			require.NoError(t, dispatchErr)
			assert.False(t, retry)

			acks := invoker.callsFor("AckOutbox")
			require.Len(t, acks, 1)
			var req protocol.AckOutboxReq
			require.NoError(t, json.Unmarshal(acks[0].payload, &req))
			assert.Equal(t, protocol.AckStaleOrDeleted, req.Verdict)
		})
	}
}

func TestRelayBus_TransientFailureRetriesAfterRetryPeriod(t *testing.T) {
	t.Parallel()

	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, _, method string, _ []byte) ([]byte, error) {
			if method == "AckOutbox" {
				return []byte(`{"cleared":true,"empty":true}`), nil
			}
			return nil, errors.New("connection reset")
		},
	}

	var retryWaits atomic.Int32
	var retryDelay atomic.Int64
	bus, err := NewRelayBus(invoker, WithRetryWait(func(_ context.Context, d time.Duration) error {
		retryWaits.Add(1)
		retryDelay.Store(int64(d))
		return nil
	}))
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	retry, dispatchErr := bus.DispatchOutbox(context.Background(), testOutboxEnvelope())
	require.NoError(t, dispatchErr)
	assert.True(t, retry)
	assert.Equal(t, int32(1), retryWaits.Load())
	assert.Equal(t, int64(protocol.DefaultOutboxRetryPeriod), retryDelay.Load())
	assert.Zero(t, invoker.count("AckOutbox"), "transient failure must not settle the outbox")
}

func TestDaprRelayBus_HandleOutboxEventAcknowledgesToDapr(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		response []byte
		err      error
	}{
		{name: "accepted", response: []byte(`{"accepted":true}`)},
		{name: "poison pill", response: []byte(`{"accepted":false,"error_code":"INVALID_DECISION"}`)},
		{name: "transient", err: errors.New("connection reset")},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			invoker := &fakeInvoker{
				handler: func(_ context.Context, _, _, method string, _ []byte) ([]byte, error) {
					if method == "AckOutbox" {
						return []byte(`{"cleared":true,"empty":true}`), nil
					}
					return tt.response, tt.err
				},
			}
			bus, err := NewDaprRelayBus(nil, invoker)
			require.NoError(t, err)
			t.Cleanup(bus.Shutdown)

			raw, err := json.Marshal(testOutboxEnvelope())
			require.NoError(t, err)

			retry, handleErr := bus.HandleOutboxEvent(context.Background(), &common.TopicEvent{RawData: raw})
			require.NoError(t, handleErr)
			assert.False(t, retry, "Dapr handler must always ack; the sender reminder owns retry")
		})
	}
}

type publishedEvent struct {
	pubsub string
	topic  string
	data   any
	ctxErr error
	budget time.Duration
}

type fakePublisher struct {
	mu     sync.Mutex
	events []publishedEvent
}

func (p *fakePublisher) PublishEvent(
	ctx context.Context,
	pubsubName, topic string,
	data any,
	_ ...daprclient.PublishEventOption,
) error {
	event := publishedEvent{pubsub: pubsubName, topic: topic, data: data, ctxErr: ctx.Err()}
	if deadline, ok := ctx.Deadline(); ok {
		event.budget = time.Until(deadline)
	}

	p.mu.Lock()
	p.events = append(p.events, event)
	p.mu.Unlock()
	return nil
}

func (p *fakePublisher) published() []publishedEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]publishedEvent(nil), p.events...)
}

func TestDaprRelayBus_PublishSurvivesCancelledCallerContext(t *testing.T) {
	t.Parallel()

	publisher := &fakePublisher{}
	invoker := &fakeInvoker{}
	bus, err := NewDaprRelayBus(func() EventPublisher { return publisher }, invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	env := testOutboxEnvelope()
	require.NoError(t, bus.PublishOutbox(cancelled, env))
	wake := testWakeEnvelope("RunActor", "run-1")
	require.NoError(t, bus.PublishWake(cancelled, wake))

	events := publisher.published()
	require.Len(t, events, 2)

	assert.Equal(t, DefaultPubSubName, events[0].pubsub)
	assert.Equal(t, protocol.TopicActorBus, events[0].topic)
	assert.Equal(t, protocol.TopicActorWake, events[1].topic)
	for _, event := range events {
		assert.NoError(t, event.ctxErr, "publish context must not inherit caller cancellation")
		assert.Greater(t, event.budget, time.Duration(0))
		assert.LessOrEqual(t, event.budget, protocol.DefaultRelayPublishTimeout)
	}

	assert.Equal(t, env, events[0].data)
	assert.Equal(t, wake, events[1].data)

	// No client configured (direct mode) is a best-effort no-op.
	direct, err := NewDaprRelayBus(nil, invoker)
	require.NoError(t, err)
	t.Cleanup(direct.Shutdown)
	assert.NoError(t, direct.PublishOutbox(context.Background(), env))
}

func TestRelayBus_WakeUsesBusBaseContextNotCancelledCallerContext(t *testing.T) {
	t.Parallel()

	var (
		started        = make(chan struct{})
		release        = make(chan struct{})
		startedOnce    sync.Once
		deadlineBudget atomic.Int64
		mu             sync.Mutex
		observedCtxErr error
	)

	invoker := &fakeInvoker{
		handler: func(ctx context.Context, _, _, method string, _ []byte) ([]byte, error) {
			if method != "Reconcile" {
				return nil, nil
			}
			if deadline, ok := ctx.Deadline(); ok {
				deadlineBudget.Store(int64(time.Until(deadline)))
			}
			startedOnce.Do(func() { close(started) })
			<-release
			mu.Lock()
			observedCtxErr = ctx.Err()
			mu.Unlock()
			return nil, nil
		},
	}
	bus, err := NewRelayBus(invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	callerCtx, cancelCaller := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = bus.HandleWake(callerCtx, testWakeEnvelope("RunActor", "run-1"))
	}()

	waitFor(t, started, time.Second, "wake handler did not start")
	cancelCaller()
	close(release)
	waitFor(t, done, time.Second, "wake handler did not finish after caller cancellation")

	mu.Lock()
	gotErr := observedCtxErr
	mu.Unlock()
	assert.NoError(t, gotErr)
	assert.Greater(t, deadlineBudget.Load(), int64(25*time.Second))
	assert.LessOrEqual(t, deadlineBudget.Load(), int64(protocol.DefaultStepRPCTimeout))
}

// TestDaprRelayBus_WakeRerunUsesFreshBusContext pins the blueprint §4 tail-rerun
// guarantee: the coalesced rerun must also derive from the bus lifecycle parent
// with a fresh 30s budget, even after the first subscription context was
// cancelled. A naive rerun would reuse attempt 1's request-scoped context.
func TestDaprRelayBus_WakeRerunUsesFreshBusContext(t *testing.T) {
	t.Parallel()

	type attempt struct {
		err         error
		hasDeadline bool
		remaining   time.Duration
	}

	var (
		mu       sync.Mutex
		attempts []attempt
		seq      atomic.Int32
		started  = make(chan struct{})
		release1 = make(chan struct{})
		done     = make(chan struct{})
	)

	invoker := &fakeInvoker{
		handler: func(ctx context.Context, _, _, _ string, _ []byte) ([]byte, error) {
			n := seq.Add(1)
			deadline, hasDeadline := ctx.Deadline()
			if n == 1 {
				close(started)
				<-release1
			}
			// Recorded after the subscription ctx was cancelled for attempt 1.
			rec := attempt{err: ctx.Err(), hasDeadline: hasDeadline}
			if hasDeadline {
				rec.remaining = time.Until(deadline)
			}
			mu.Lock()
			attempts = append(attempts, rec)
			mu.Unlock()
			return nil, nil
		},
	}
	bus, err := NewDaprRelayBus(nil, invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	raw, err := json.Marshal(testWakeEnvelope("RunActor", "run-1"))
	require.NoError(t, err)

	subCtx, cancelSub := context.WithCancel(context.Background())
	go func() {
		defer close(done)
		_, _ = bus.HandleWakeEvent(subCtx, &common.TopicEvent{RawData: raw})
	}()
	waitFor(t, started, time.Second, "first wake attempt did not start")

	// A second delivery for the same target coalesces into the in-flight run.
	_, err = bus.HandleWakeEvent(context.Background(), &common.TopicEvent{RawData: raw})
	require.NoError(t, err)

	// The subscription that delivered attempt 1 goes away before the rerun.
	cancelSub()
	close(release1)
	waitFor(t, done, time.Second, "wake loop did not finish")

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, attempts, 2, "a coalesced wake must produce exactly one rerun")
	for i, rec := range attempts {
		assert.NoError(t, rec.err,
			"attempt %d must derive from the bus lifecycle parent, not the cancelled subscription", i+1)
		assert.True(t, rec.hasDeadline, "attempt %d must carry a deadline", i+1)
		assert.Greater(t, rec.remaining, 25*time.Second,
			"attempt %d must have a fresh 30s budget", i+1)
		assert.LessOrEqual(t, rec.remaining, protocol.DefaultStepRPCTimeout,
			"attempt %d must not exceed the 30s step budget", i+1)
	}
}

func TestRelayBus_WakeCoalescingSingleFlightAndOneRerun(t *testing.T) {
	t.Parallel()

	var (
		runs        atomic.Int32
		started     = make(chan struct{})
		release     = make(chan struct{})
		startedOnce sync.Once
	)

	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, _, _ string, _ []byte) ([]byte, error) {
			runs.Add(1)
			startedOnce.Do(func() { close(started) })
			<-release
			return nil, nil
		},
	}
	bus, err := NewRelayBus(invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	wake := testWakeEnvelope("RunActor", "run-1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = bus.HandleWake(context.Background(), wake)
	}()
	waitFor(t, started, time.Second, "first wake run did not start")
	require.Equal(t, int32(1), runs.Load())

	var burst sync.WaitGroup
	for range 50 {
		burst.Add(1)
		go func() {
			defer burst.Done()
			_, _ = bus.HandleWake(context.Background(), wake)
		}()
	}

	coalesced := make(chan struct{})
	go func() {
		burst.Wait()
		close(coalesced)
	}()
	waitFor(t, coalesced, time.Second, "coalesced wakes blocked instead of returning")
	assert.Equal(t, int32(1), runs.Load(), "concurrent wakes must collapse into the in-flight run")

	close(release)
	waitFor(t, done, time.Second, "wake loop did not finish")
	assert.Equal(t, int32(2), runs.Load(), "a mid-flight wake must produce exactly one rerun")
}

// TestRelayBus_WakeBeforeSettlementIsHonouredNotLost pins the settlement invariant
// directly: a wake that coalesces into the running slot must be consumed by the
// same atomic step that would otherwise release that slot.
func TestRelayBus_WakeBeforeSettlementIsHonouredNotLost(t *testing.T) {
	t.Parallel()

	bus, err := NewRelayBus(&fakeInvoker{})
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	key := wakeKey(testWakeEnvelope("RunActor", "run-1"))
	state := bus.acquireWake(key, "node_event")
	require.NotNil(t, state)

	// A delivery landing in the completion window coalesces into the running slot
	// and returns without running.
	require.Nil(t, bus.acquireWake(key, "node_event"))

	rerunState := bus.settleWake(key, state)
	require.NotNil(t, rerunState,
		"a wake coalesced before settlement must produce a rerun, never be deleted")
	assert.Same(t, state, rerunState, "the permitted rerun reuses the busy period")
	assert.Nil(t, bus.settleWake(key, state),
		"the busy-period budget allows exactly one rerun")

	// Once released, the slot is free again so a later wake starts a fresh run.
	assert.NotNil(t, bus.acquireWake(key, "node_event"),
		"a wake arriving after settlement must start a fresh run")
}

// TestRelayBus_WakeInCompletionWindowIsNotLost is the end-to-end regression test
// for the lost-rerun race: the wake is injected after the invoker returns and
// before settlement, the exact window the old check-then-delete sequence dropped.
func TestRelayBus_WakeInCompletionWindowIsNotLost(t *testing.T) {
	t.Parallel()

	var (
		runs       atomic.Int32
		injected   = make(chan struct{})
		injectOnce sync.Once
		done       = make(chan struct{})
	)

	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, _, _ string, _ []byte) ([]byte, error) {
			runs.Add(1)
			return nil, nil
		},
	}
	bus, err := NewRelayBus(invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	wake := testWakeEnvelope("RunActor", "run-1")
	// The seam fires after the first rerun check and before the slot release, so
	// this nested call lands exactly in the completion window; it coalesces into
	// the in-flight slot (no lock is held) and returns immediately.
	bus.afterWakeSettleCheck = func() {
		injectOnce.Do(func() {
			_, _ = bus.HandleWake(context.Background(), wake)
			close(injected)
		})
	}

	go func() {
		defer close(done)
		_, _ = bus.HandleWake(context.Background(), wake)
	}()

	waitFor(t, injected, time.Second, "completion-window wake was not injected")
	waitFor(t, done, time.Second, "wake loop did not finish")
	assert.Equal(t, int32(2), runs.Load(),
		"a wake arriving in the completion window must be rerun, not dropped")
}

// TestRelayBus_WakeAfterSettlementStartsFreshRun pins the other side of the
// window: once the slot is released, the next wake must run again.
func TestRelayBus_WakeAfterSettlementStartsFreshRun(t *testing.T) {
	t.Parallel()

	var runs atomic.Int32
	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, _, _ string, _ []byte) ([]byte, error) {
			runs.Add(1)
			return nil, nil
		},
	}
	bus, err := NewRelayBus(invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	wake := testWakeEnvelope("RunActor", "run-1")
	_, err = bus.HandleWake(context.Background(), wake)
	require.NoError(t, err)
	require.Equal(t, int32(1), runs.Load())

	bus.mu.Lock()
	_, present := bus.wakes[wakeKey(wake)]
	bus.mu.Unlock()
	assert.False(t, present, "settlement must release the wake slot")

	_, err = bus.HandleWake(context.Background(), wake)
	require.NoError(t, err)
	assert.Equal(t, int32(2), runs.Load(), "a wake after settlement must start a fresh run")
}

// TestRelayBus_WakeDuringRerunStartsFreshCycle pins the busy-period budget: the
// initial run plus exactly one rerun may share a slot, and a wake that arrives
// during that rerun is handed off to a brand-new slot instead of extending the
// same busy period indefinitely.
func TestRelayBus_WakeDuringRerunStartsFreshCycle(t *testing.T) {
	t.Parallel()

	var (
		runs     atomic.Int32
		started  = make(chan struct{}, 3)
		release1 = make(chan struct{})
		release2 = make(chan struct{})
		release3 = make(chan struct{})
		done     = make(chan struct{})
	)

	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, _, _ string, _ []byte) ([]byte, error) {
			switch runs.Add(1) {
			case 1:
				started <- struct{}{}
				<-release1
			case 2:
				started <- struct{}{}
				<-release2
			default:
				started <- struct{}{}
				<-release3
			}
			return nil, nil
		},
	}
	bus, err := NewRelayBus(invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	wake := testWakeEnvelope("RunActor", "run-1")
	key := wakeKey(wake)

	go func() {
		defer close(done)
		_, _ = bus.HandleWake(context.Background(), wake)
	}()

	waitFor(t, started, time.Second, "first run did not start")
	firstSlot := bus.slotFor(key)
	require.NotNil(t, firstSlot)

	// Wake B coalesces into the busy period and is served by its one rerun.
	_, err = bus.HandleWake(context.Background(), wake)
	require.NoError(t, err)
	close(release1)

	waitFor(t, started, time.Second, "rerun did not start")
	assert.Same(t, firstSlot, bus.slotFor(key), "the permitted rerun shares the busy period")

	// Wake C arrives *during* the rerun. The budget is exhausted, so it must be
	// handed off to a fresh single-flight cycle rather than a third run on the
	// same slot.
	_, err = bus.HandleWake(context.Background(), wake)
	require.NoError(t, err)
	close(release2)

	waitFor(t, started, time.Second, "handed-off run did not start")
	secondSlot := bus.slotFor(key)
	require.NotNil(t, secondSlot)
	assert.NotSame(t, firstSlot, secondSlot,
		"a wake during the rerun must start a fresh single-flight cycle")

	close(release3)
	waitFor(t, done, time.Second, "wake loop did not finish")
	assert.Equal(t, int32(3), runs.Load(),
		"a wake during the rerun must not be lost at handoff")
}

func (b *RelayBus) slotFor(key string) *wakeState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.wakes[key]
}

func TestRelayBus_DifferentWakeTargetsRunConcurrently(t *testing.T) {
	t.Parallel()

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})

	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, _, _ string, _ []byte) ([]byte, error) {
			current := inFlight.Add(1)
			for {
				observed := maxInFlight.Load()
				if current <= observed || maxInFlight.CompareAndSwap(observed, current) {
					break
				}
			}
			entered <- struct{}{}
			<-release
			inFlight.Add(-1)
			return nil, nil
		},
	}
	bus, err := NewRelayBus(invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	done := make(chan struct{}, 2)
	for _, id := range []string{"run-1", "run-2"} {
		id := id
		go func() {
			defer func() { done <- struct{}{} }()
			_, _ = bus.HandleWake(context.Background(), testWakeEnvelope("RunActor", id))
		}()
	}

	waitFor(t, entered, time.Second, "first target did not start")
	waitFor(t, entered, time.Second, "second target was serialized behind the first")
	assert.Equal(t, int32(2), maxInFlight.Load())

	close(release)
	waitFor(t, done, 2*time.Second, "wakes did not finish")
	waitFor(t, done, 2*time.Second, "wakes did not finish")
}

func TestDaprRelayBus_HandleWakeEventDecodesEnvelope(t *testing.T) {
	t.Parallel()

	invoker := &fakeInvoker{}
	bus, err := NewDaprRelayBus(nil, invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	raw, err := json.Marshal(testWakeEnvelope("MergeActor", "merge-1"))
	require.NoError(t, err)
	retry, handleErr := bus.HandleWakeEvent(context.Background(), &common.TopicEvent{RawData: raw})
	require.NoError(t, handleErr)
	assert.False(t, retry)

	calls := invoker.callsFor("Reconcile")
	require.Len(t, calls, 1)
	assert.Equal(t, "MergeActor", calls[0].actorType)
	assert.Equal(t, "merge-1", calls[0].actorID)

	var decoded protocol.WakeEnvelope
	require.NoError(t, json.Unmarshal(calls[0].payload, &decoded))
	assert.Equal(t, "merge-1", decoded.TargetActorID)

	// Malformed payloads and nil events are dropped without invocation.
	retry, handleErr = bus.HandleWakeEvent(context.Background(), &common.TopicEvent{RawData: []byte(`{`)})
	require.NoError(t, handleErr)
	assert.False(t, retry)
	retry, handleErr = bus.HandleWakeEvent(context.Background(), nil)
	require.NoError(t, handleErr)
	assert.False(t, retry)
	assert.Len(t, invoker.callsFor("Reconcile"), 1)
}

func TestRelayBus_DropsInvalidOutboxEnvelope(t *testing.T) {
	t.Parallel()

	invoker := &fakeInvoker{}
	bus, err := NewRelayBus(invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	for _, mutate := range []func(*protocol.OutboxEnvelope){
		func(env *protocol.OutboxEnvelope) { env.MessageID = "" },
		func(env *protocol.OutboxEnvelope) { env.TargetActorType = "" },
		func(env *protocol.OutboxEnvelope) { env.TargetActorID = "" },
		func(env *protocol.OutboxEnvelope) { env.TargetMethod = "" },
	} {
		env := testOutboxEnvelope()
		mutate(&env)
		retry, dispatchErr := bus.DispatchOutbox(context.Background(), env)
		require.NoError(t, dispatchErr)
		assert.False(t, retry)
	}
	assert.Empty(t, invoker.callsFor("OnNodeEvent"))
}

// TestInMemoryBus_SlowTargetDoesNotHeadOfLineBlock measures the blueprint §4
// guarantee: while one target stays blocked, another message is delivered *and
// settled* (AckOutbox observed) well inside the 20ms bound.
func TestInMemoryBus_SlowTargetDoesNotHeadOfLineBlock(t *testing.T) {
	t.Parallel()

	slowStarted := make(chan struct{})
	slowRelease := make(chan struct{})
	fastSettled := make(chan struct{})
	var slowStartedOnce, fastSettledOnce sync.Once
	var slowReturned atomic.Bool

	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, actorID, method string, payload []byte) ([]byte, error) {
			if method == "AckOutbox" {
				var req protocol.AckOutboxReq
				if err := json.Unmarshal(payload, &req); err == nil && req.MessageID == "msg-fast" {
					fastSettledOnce.Do(func() { close(fastSettled) })
				}
				return []byte(`{"cleared":true,"empty":true}`), nil
			}
			if actorID == "run-slow" {
				slowStartedOnce.Do(func() { close(slowStarted) })
				<-slowRelease
				slowReturned.Store(true)
			}
			return []byte(`{"accepted":true}`), nil
		},
	}
	bus, err := NewInMemoryBus(invoker)
	require.NoError(t, err)

	var releaseOnce sync.Once
	releaseSlow := func() { releaseOnce.Do(func() { close(slowRelease) }) }
	// Registered after Close so it runs first (LIFO): an assertion failure can
	// never leave the pool blocked inside Close.
	t.Cleanup(bus.Close)
	t.Cleanup(releaseSlow)

	// Warm-up: exclude first-touch allocator/scheduler noise from the measurement.
	warm := testOutboxEnvelope()
	warm.MessageID = "msg-warm"
	warm.TargetActorID = "run-warm"
	warm.SenderActorID = "node-warm"
	require.NoError(t, bus.PublishOutbox(context.Background(), warm))
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDrain()
	require.NoError(t, bus.WaitIdle(drainCtx))

	slow := testOutboxEnvelope()
	slow.MessageID = "msg-slow"
	slow.TargetActorID = "run-slow"
	slow.SenderActorID = "node-slow"
	require.NoError(t, bus.PublishOutbox(context.Background(), slow))
	waitFor(t, slowStarted, time.Second, "slow target did not start")

	fast := testOutboxEnvelope()
	fast.MessageID = "msg-fast"
	fast.TargetActorID = "run-fast"
	fast.SenderActorID = "node-fast"
	start := time.Now()
	require.NoError(t, bus.PublishOutbox(context.Background(), fast))
	waitFor(t, fastSettled, 5*time.Second, "fast message was head-of-line blocked by the slow target")
	elapsed := time.Since(start)

	assert.False(t, slowReturned.Load(), "the slow target must still be blocked while measuring")
	assert.Less(t, elapsed, 20*time.Millisecond,
		"fast delivery and settlement must stay inside the 20ms bound")
	assert.Equal(t, 1, countCalls(invoker.callsFor("AckOutbox"), "node-fast"),
		"the fast message must be settled exactly once")

	releaseSlow()
}

func countCalls(calls []invokeCall, actorID string) int {
	count := 0
	for _, call := range calls {
		if call.actorID == actorID {
			count++
		}
	}
	return count
}

// TestInMemoryBus_SenderTurnOutboxPublishAndAck exercises the blueprint §4
// sender-turn scenario end to end: the sender publishes its outbox while holding
// its own non-reentrant turn, the target then calls back into the sender
// synchronously, and the relay settles the outbox with a byte-identical payload.
func TestInMemoryBus_SenderTurnOutboxPublishAndAck(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		captured    []byte
		readBack    []byte
		ackRequests []protocol.AckOutboxReq
		bus         *InMemoryBus
		turnLocked  *turnLockedInvoker
	)

	inner := &fakeInvoker{
		handler: func(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error) {
			switch {
			case actorType == "NodeActor" && method == "PublishOutbox":
				// Publishing happens inside the sender's turn and must not block
				// on target execution.
				return nil, bus.PublishOutbox(ctx, testOutboxEnvelope())
			case actorType == "RunActor" && method == "OnNodeEvent":
				mu.Lock()
				captured = append([]byte(nil), payload...)
				mu.Unlock()

				// Synchronous read-back into the sender: only possible because the
				// sender's turn was released after publishing.
				resp, err := turnLocked.InvokeActor(ctx, "NodeActor", "node-1", "GetOutbox", nil)
				if err != nil {
					return nil, err
				}
				mu.Lock()
				readBack = resp
				mu.Unlock()
				return []byte(`{"accepted":true}`), nil
			case actorType == "NodeActor" && method == "GetOutbox":
				return []byte(`{"empty":false}`), nil
			case actorType == "NodeActor" && method == "AckOutbox":
				var req protocol.AckOutboxReq
				if err := json.Unmarshal(payload, &req); err != nil {
					return nil, err
				}
				mu.Lock()
				ackRequests = append(ackRequests, req)
				mu.Unlock()
				return []byte(`{"cleared":true,"empty":true}`), nil
			}
			return []byte(`{}`), nil
		},
	}

	invoker := NewTurnLockedInvoker(inner)
	turnLocked = invoker.(*turnLockedInvoker)

	var err error
	bus, err = NewInMemoryBus(invoker, WithWorkers(4))
	require.NoError(t, err)
	t.Cleanup(bus.Close)

	turnCtx, cancelTurn := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelTurn()
	_, err = invoker.InvokeActor(turnCtx, "NodeActor", "node-1", "PublishOutbox", nil)
	require.NoError(t, err)

	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDrain()
	require.NoError(t, bus.WaitIdle(drainCtx))

	env := testOutboxEnvelope()
	mu.Lock()
	defer mu.Unlock()

	assert.True(t, bytes.Equal(env.Payload, captured),
		"the target must receive the envelope payload byte-identically")
	assert.JSONEq(t, `{"empty":false}`, string(readBack))

	require.Len(t, ackRequests, 1, "exactly one AckOutbox must settle the sender outbox")
	assert.Equal(t, env.MessageID, ackRequests[0].MessageID)
	assert.Equal(t, protocol.AckAccepted, ackRequests[0].Verdict)

	turnLocked.mu.Lock()
	assert.Empty(t, turnLocked.turns, "turn locks must not leak")
	turnLocked.mu.Unlock()
}

// TestInMemoryBus_PublishAdmissionIsDetachedAndBounded covers FR-005: local
// publishing never inherits caller cancellation and never blocks past the bound.
func TestInMemoryBus_PublishAdmissionIsDetachedAndBounded(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	started := make(chan struct{}, 1)
	invoker := &fakeInvoker{
		handler: func(context.Context, string, string, string, []byte) ([]byte, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return []byte(`{"accepted":true}`), nil
		},
	}
	bus, err := NewInMemoryBus(invoker, WithWorkers(1), WithPublishTimeout(50*time.Millisecond))
	require.NoError(t, err)
	t.Cleanup(bus.Close)
	t.Cleanup(unblock)

	// A cancelled caller context must still deliver: admission is detached.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, bus.PublishOutbox(cancelled, testOutboxEnvelope()))
	waitFor(t, started, time.Second, "detached publish was not admitted")

	// Saturate the single worker and the queue, then require the bound.
	env := testOutboxEnvelope()
	for i := 0; i < inMemoryQueueCapacity; i++ {
		env.MessageID = fmt.Sprintf("msg-%d", i)
		require.NoError(t, bus.PublishOutbox(context.Background(), env))
	}
	env.MessageID = "msg-overflow"
	start := time.Now()
	overflowErr := bus.PublishOutbox(context.Background(), env)
	elapsed := time.Since(start)

	assert.ErrorIs(t, overflowErr, ErrPublishTimeout,
		"a full queue must fail at the publish bound, not block forever")
	assert.Less(t, elapsed, time.Second, "admission must be bounded by the publish timeout")
}

// TestInMemoryBus_CloseUnblocksBlockedPublisher proves shutdown cannot deadlock
// behind a publisher parked on a full queue.
func TestInMemoryBus_CloseUnblocksBlockedPublisher(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	started := make(chan struct{}, 1)
	invoker := &fakeInvoker{
		handler: func(context.Context, string, string, string, []byte) ([]byte, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return []byte(`{"accepted":true}`), nil
		},
	}
	bus, err := NewInMemoryBus(invoker, WithWorkers(1), WithPublishTimeout(time.Minute))
	require.NoError(t, err)
	t.Cleanup(unblock)

	require.NoError(t, bus.PublishOutbox(context.Background(), testOutboxEnvelope()))
	waitFor(t, started, time.Second, "worker did not start")

	env := testOutboxEnvelope()
	for i := 0; i < inMemoryQueueCapacity; i++ {
		require.NoError(t, bus.PublishOutbox(context.Background(), env))
	}

	blocked := make(chan error, 1)
	go func() {
		blocked <- bus.PublishOutbox(context.Background(), env)
	}()

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		bus.Close()
	}()

	select {
	case pubErr := <-blocked:
		assert.ErrorIs(t, pubErr, ErrBusClosed,
			"a blocked publisher must be released by Close")
	case <-time.After(2 * time.Second):
		t.Fatal("blocked publisher was not released by Close")
	}

	unblock()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
}

func TestInMemoryBus_RejectsNilInvoker(t *testing.T) {
	t.Parallel()

	bus, err := NewInMemoryBus(nil)
	require.Error(t, err)
	assert.Nil(t, bus)
}

func TestInMemoryBus_WaitIdleAndClose(t *testing.T) {
	t.Parallel()

	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, _, method string, _ []byte) ([]byte, error) {
			if method == "AckOutbox" {
				return []byte(`{"cleared":true,"empty":true}`), nil
			}
			return []byte(`{"accepted":true}`), nil
		},
	}
	bus, err := NewInMemoryBus(invoker, WithWorkers(4))
	require.NoError(t, err)

	wake := testWakeEnvelope("RunActor", "run-1")
	env := testOutboxEnvelope()
	for range 16 {
		require.NoError(t, bus.PublishWake(context.Background(), wake))
		require.NoError(t, bus.PublishOutbox(context.Background(), env))
	}

	drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, bus.WaitIdle(drainCtx))
	assert.GreaterOrEqual(t, invoker.count("Reconcile"), 1)
	assert.Zero(t, bus.Pending())

	bus.Close()
	assert.ErrorIs(t, bus.PublishOutbox(context.Background(), env), ErrBusClosed)
	assert.ErrorIs(t, bus.PublishWake(context.Background(), wake), ErrBusClosed)
}

func TestNewTurnLockedInvoker_SerializesSameActor(t *testing.T) {
	t.Parallel()

	var current atomic.Int32
	var maxConcurrent atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})

	inner := &fakeInvoker{
		handler: func(_ context.Context, _, _, _ string, _ []byte) ([]byte, error) {
			running := current.Add(1)
			for {
				observed := maxConcurrent.Load()
				if running <= observed || maxConcurrent.CompareAndSwap(observed, running) {
					break
				}
			}
			entered <- struct{}{}
			<-release
			current.Add(-1)
			return nil, nil
		},
	}
	locked := NewTurnLockedInvoker(inner)
	require.NotNil(t, locked)

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = locked.InvokeActor(context.Background(), "RunActor", "run-1", "Reconcile", nil)
		}()
	}

	waitFor(t, entered, time.Second, "first turn did not start")
	select {
	case <-entered:
		t.Fatal("second turn entered while the first still held the actor lock")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	waitFor(t, entered, time.Second, "second turn never acquired the lock")
	wg.Wait()
	assert.Equal(t, int32(1), maxConcurrent.Load())
	assert.Equal(t, 2, inner.count("Reconcile"))
}

func TestNewTurnLockedInvoker_AllowsDifferentActorsConcurrently(t *testing.T) {
	t.Parallel()

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})

	inner := &fakeInvoker{
		handler: func(_ context.Context, _, _, _ string, _ []byte) ([]byte, error) {
			running := inFlight.Add(1)
			for {
				observed := maxInFlight.Load()
				if running <= observed || maxInFlight.CompareAndSwap(observed, running) {
					break
				}
			}
			entered <- struct{}{}
			<-release
			inFlight.Add(-1)
			return nil, nil
		},
	}
	locked := NewTurnLockedInvoker(inner)

	var wg sync.WaitGroup
	for _, id := range []string{"run-1", "run-2"} {
		id := id
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = locked.InvokeActor(context.Background(), "RunActor", id, "Reconcile", nil)
		}()
	}

	waitFor(t, entered, time.Second, "first actor did not start")
	waitFor(t, entered, time.Second, "second actor was serialized behind the first")
	assert.Equal(t, int32(2), maxInFlight.Load())

	close(release)
	wg.Wait()
}

func TestNewTurnLockedInvoker_HonorsContextCancellation(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	inner := &fakeInvoker{
		handler: func(_ context.Context, _, _, _ string, _ []byte) ([]byte, error) {
			entered <- struct{}{}
			<-release
			return nil, nil
		},
	}
	locked := NewTurnLockedInvoker(inner)

	holderDone := make(chan struct{})
	go func() {
		defer close(holderDone)
		_, _ = locked.InvokeActor(context.Background(), "RunActor", "run-1", "Reconcile", nil)
	}()
	waitFor(t, entered, time.Second, "holder turn did not start")

	waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := locked.InvokeActor(waitCtx, "RunActor", "run-1", "Reconcile", nil)
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	close(release)
	waitFor(t, holderDone, time.Second, "holder turn did not finish")
	assert.Equal(t, 1, inner.count("Reconcile"))

	// The lock map must not retain idle entries after everyone left.
	impl := locked.(*turnLockedInvoker)
	assert.Empty(t, impl.turns)
}

func TestDaprRelayBus_HandleOutboxEventDeduplicatesByDurableMessageIdentity(t *testing.T) {
	t.Parallel()

	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, _, method string, _ []byte) ([]byte, error) {
			if method == "AckOutbox" {
				return []byte(`{"cleared":true,"empty":true}`), nil
			}
			return []byte(`{"accepted":true}`), nil
		},
	}
	bus, err := NewDaprRelayBus(nil, invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	raw, err := json.Marshal(testOutboxEnvelope())
	require.NoError(t, err)

	for i := 0; i < 3; i++ {
		retry, handleErr := bus.HandleOutboxEvent(context.Background(), &common.TopicEvent{
			ID: fmt.Sprintf("evt-%d", i+1), RawData: raw,
		})
		require.NoError(t, handleErr)
		assert.False(t, retry)
	}
	assert.Len(t, invoker.callsFor("OnNodeEvent"), 1, "the same durable message under new transport IDs must not re-invoke the target")
	assert.Len(t, invoker.callsFor("AckOutbox"), 1, "duplicate deliveries must not settle twice")

	distinct := testOutboxEnvelope()
	distinct.MessageID = "msg-2"
	distinctRaw, err := json.Marshal(distinct)
	require.NoError(t, err)
	retry, handleErr := bus.HandleOutboxEvent(context.Background(), &common.TopicEvent{ID: "evt-4", RawData: distinctRaw})
	require.NoError(t, handleErr)
	assert.False(t, retry)
	assert.Len(t, invoker.callsFor("OnNodeEvent"), 2, "a distinct business message dispatches independently")

	otherSender := testOutboxEnvelope()
	otherSender.SenderActorID = "node-2"
	otherRaw, err := json.Marshal(otherSender)
	require.NoError(t, err)
	_, handleErr = bus.HandleOutboxEvent(context.Background(), &common.TopicEvent{ID: "evt-5", RawData: otherRaw})
	require.NoError(t, handleErr)
	assert.Len(t, invoker.callsFor("OnNodeEvent"), 3, "durable identity includes the sender")
}

func TestDaprRelayBus_HandleOutboxEventFallsBackToMessageID(t *testing.T) {
	t.Parallel()

	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, _, method string, _ []byte) ([]byte, error) {
			if method == "AckOutbox" {
				return []byte(`{"cleared":true,"empty":true}`), nil
			}
			return []byte(`{"accepted":true}`), nil
		},
	}
	bus, err := NewDaprRelayBus(nil, invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	env := testOutboxEnvelope()
	raw, err := json.Marshal(env)
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		_, _ = bus.HandleOutboxEvent(context.Background(), &common.TopicEvent{RawData: raw})
	}
	assert.Len(t, invoker.callsFor("OnNodeEvent"), 1, "empty CloudEvent ID must fall back to MessageID")

	env.MessageID = "msg-2"
	raw, err = json.Marshal(env)
	require.NoError(t, err)
	_, _ = bus.HandleOutboxEvent(context.Background(), &common.TopicEvent{RawData: raw})
	assert.Len(t, invoker.callsFor("OnNodeEvent"), 2)
}

func TestDaprRelayBus_InboxEvictsOldestAtCapacity(t *testing.T) {
	t.Parallel()

	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, _, method string, _ []byte) ([]byte, error) {
			if method == "AckOutbox" {
				return []byte(`{"cleared":true,"empty":true}`), nil
			}
			return []byte(`{"accepted":true}`), nil
		},
	}
	bus, err := NewDaprRelayBus(nil, invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)
	bus.outbox = newOutboxInbox(2)

	send := func(msgID string) {
		env := testOutboxEnvelope()
		env.MessageID = msgID
		raw, err := json.Marshal(env)
		require.NoError(t, err)
		_, _ = bus.HandleOutboxEvent(context.Background(), &common.TopicEvent{RawData: raw})
	}
	send("msg-a")
	send("msg-b")
	send("msg-a")
	assert.Len(t, invoker.callsFor("OnNodeEvent"), 2)
	send("msg-c")
	send("msg-a")
	assert.Len(t, invoker.callsFor("OnNodeEvent"), 4, "evicted messages must be accepted again")
}

func TestDaprRelayBus_HandleOutboxEventRetriesTransientTargetFailure(t *testing.T) {
	t.Parallel()

	var targetCalls atomic.Int32
	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, _, method string, _ []byte) ([]byte, error) {
			if method == "AckOutbox" {
				return []byte(`{"cleared":true,"empty":true}`), nil
			}
			if targetCalls.Add(1) == 1 {
				return nil, errors.New("temporary target failure")
			}
			return []byte(`{"accepted":true}`), nil
		},
	}
	bus, err := NewDaprRelayBus(nil, invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	raw, err := json.Marshal(testOutboxEnvelope())
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		_, handleErr := bus.HandleOutboxEvent(context.Background(), &common.TopicEvent{RawData: raw})
		require.NoError(t, handleErr)
	}
	assert.Equal(t, int32(2), targetCalls.Load(), "a transient target failure must allow redelivery to retry")
	assert.Len(t, invoker.callsFor("AckOutbox"), 1, "the accepted retry must settle the sender")
}

func TestDaprRelayBus_HandleOutboxEventRetriesLostAckWithoutRedispatch(t *testing.T) {
	t.Parallel()

	var ackCalls atomic.Int32
	invoker := &fakeInvoker{
		handler: func(_ context.Context, _, _, method string, _ []byte) ([]byte, error) {
			if method == "AckOutbox" {
				if ackCalls.Add(1) == 1 {
					return nil, errors.New("ack transport lost")
				}
				return []byte(`{"cleared":true,"empty":true}`), nil
			}
			return []byte(`{"accepted":true}`), nil
		},
	}
	bus, err := NewDaprRelayBus(nil, invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	raw, err := json.Marshal(testOutboxEnvelope())
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		_, handleErr := bus.HandleOutboxEvent(context.Background(), &common.TopicEvent{
			ID: fmt.Sprintf("evt-%d", i+1), RawData: raw,
		})
		require.NoError(t, handleErr)
	}
	assert.Len(t, invoker.callsFor("OnNodeEvent"), 1, "an accepted target must not run again after a lost ACK")
	assert.Equal(t, int32(2), ackCalls.Load(), "settlement must retry until AckOutbox succeeds")
}

func TestDaprRelayBus_HandleWakeEventDeduplicatesByCloudEventID(t *testing.T) {
	t.Parallel()

	invoker := &fakeInvoker{}
	bus, err := NewDaprRelayBus(nil, invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	raw, err := json.Marshal(testWakeEnvelope("RunActor", "run-1"))
	require.NoError(t, err)
	event := &common.TopicEvent{ID: "wake-evt-1", RawData: raw}
	_, _ = bus.HandleWakeEvent(context.Background(), event)
	_, _ = bus.HandleWakeEvent(context.Background(), event)
	assert.Len(t, invoker.callsFor("Reconcile"), 1)

	_, _ = bus.HandleWakeEvent(context.Background(), &common.TopicEvent{ID: "wake-evt-2", RawData: raw})
	assert.Len(t, invoker.callsFor("Reconcile"), 2)
}

func TestDeliveryInbox_EmptyKeyNeverDeduplicates(t *testing.T) {
	t.Parallel()

	inbox := newDeliveryInbox(2)
	assert.True(t, inbox.markSeen(""))
	assert.True(t, inbox.markSeen(""))
}

func TestDefaultClassifyVerdict_UnhostedActorErrorsSettleStale(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
	}{
		{
			name: "ERR_ACTOR_INSTANCE_MISSING",
			err:  errors.New("rpc error: code = Internal desc = ERR_ACTOR_INSTANCE_MISSING: did not find address for actor"),
		},
		{
			name: "did not find address for actor",
			err:  errors.New("did not find address for actor sofa.node/run-1"),
		},
		{
			name: "actor type not registered",
			err:  errors.New("actor type GhostActor is not registered"),
		},
		{
			name: "grpc unimplemented",
			err:  status.Error(codes.Unimplemented, "method OnTaskTerminal not found"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := DefaultClassifyVerdict(protocol.BoundaryWorkerToActor, nil, tc.err)
			assert.Equal(t, protocol.AckStaleOrDeleted, got)
		})
	}
}

func TestDaprRelayBus_NonDaprTargetSettlesImmediatelyAndUnblocksMergeToRun(t *testing.T) {
	t.Parallel()

	invoker := &fakeInvoker{
		handler: func(_ context.Context, actorType, _, method string, _ []byte) ([]byte, error) {
			if actorType == "sofa.node" || actorType == "sofa.merge" {
				t.Errorf("non-Dapr target %q must not be invoked via Dapr", actorType)
				return nil, errors.New("unexpected invoke of non-Dapr target")
			}
			if method == "AckOutbox" {
				return []byte(`{"cleared":true,"empty":true}`), nil
			}
			return []byte(`{"accepted":true}`), nil
		},
	}
	bus, err := NewDaprRelayBus(nil, invoker)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)

	// Poisoned TaskActor outboxes targeting logical OwnerRef.Kinds.
	poisonTargets := []string{"sofa.node", "sofa.merge"}
	for i, targetType := range poisonTargets {
		env := protocol.OutboxEnvelope{
			MessageID:       fmt.Sprintf("TaskActor|task-%d|1", i+1),
			Boundary:        protocol.BoundaryWorkerToActor,
			SenderActorType: "TaskActor",
			SenderActorID:   fmt.Sprintf("task-%d", i+1),
			TargetActorType: targetType,
			TargetActorID:   "run-1",
			TargetMethod:    "OnTaskTerminal",
			Payload:         json.RawMessage(`{"task_id":"task-1"}`),
			CreatedAt:       time.Now().UTC(),
		}
		raw, marshalErr := json.Marshal(env)
		require.NoError(t, marshalErr)
		retry, handleErr := bus.HandleOutboxEvent(context.Background(), &common.TopicEvent{
			ID:      fmt.Sprintf("poison-%d", i+1),
			RawData: raw,
		})
		require.NoError(t, handleErr)
		assert.False(t, retry)
	}

	// Legitimate MergeActor -> RunActor delivery alongside poisoned TaskActor rows.
	mergeEnv := protocol.OutboxEnvelope{
		MessageID:       "MergeActor|run-1::merge.main|1",
		Boundary:        protocol.BoundaryMergeToRun,
		SenderActorType: "MergeActor",
		SenderActorID:   "run-1::merge.main",
		TargetActorType: "RunActor",
		TargetActorID:   "run-1",
		TargetMethod:    "OnMergeCandidateResult",
		Payload:         json.RawMessage(`{"run_id":"run-1","merge_node_addr":"merge.main"}`),
		CreatedAt:       time.Now().UTC(),
	}
	rawMerge, err := json.Marshal(mergeEnv)
	require.NoError(t, err)
	retry, err := bus.HandleOutboxEvent(context.Background(), &common.TopicEvent{
		ID:      "merge-1",
		RawData: rawMerge,
	})
	require.NoError(t, err)
	assert.False(t, retry)

	assert.Empty(t, invoker.callsFor("OnTaskTerminal"), "non-Dapr targets must be settled without calling InvokeActor")
	mergeCalls := invoker.callsFor("OnMergeCandidateResult")
	require.Len(t, mergeCalls, 1)
	assert.Equal(t, "RunActor", mergeCalls[0].actorType)
	assert.Equal(t, "run-1", mergeCalls[0].actorID)

	acks := invoker.callsFor("AckOutbox")
	require.Len(t, acks, 3, "both poisoned TaskActor rows and the MergeActor row must settle")
	for i := 0; i < 2; i++ {
		assert.Equal(t, "TaskActor", acks[i].actorType)
		var req protocol.AckOutboxReq
		require.NoError(t, json.Unmarshal(acks[i].payload, &req))
		assert.Equal(t, protocol.AckStaleOrDeleted, req.Verdict)
	}
	assert.Equal(t, "MergeActor", acks[2].actorType)
	var mergeAck protocol.AckOutboxReq
	require.NoError(t, json.Unmarshal(acks[2].payload, &mergeAck))
	assert.Equal(t, protocol.AckAccepted, mergeAck.Verdict)
}
