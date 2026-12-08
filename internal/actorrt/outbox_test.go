package actorrt_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actorrt"
	"github.com/lonegunmanb/sofa/internal/protocol"
)

// orderingLog is shared by the recording scheduler and publisher so the tests
// can prove the runtime registers the retry timer before it publishes.
type orderingLog struct {
	mu      sync.Mutex
	entries []string
}

func (l *orderingLog) add(entry string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, entry)
}

func (l *orderingLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.entries...)
}

type recordingScheduler struct{ log *orderingLog }

func (s recordingScheduler) RegisterReminder(
	_ context.Context, _, _, name string, _, _ time.Duration,
) error {
	s.log.add("register:" + name)
	return nil
}

func (s recordingScheduler) UnregisterReminder(_ context.Context, _, _, name string) error {
	s.log.add("unregister:" + name)
	return nil
}

type recordingPublisher struct{ log *orderingLog }

func (p recordingPublisher) PublishOutbox(_ context.Context, env protocol.OutboxEnvelope) error {
	p.log.add("publish:" + env.MessageID)
	return nil
}

func (p recordingPublisher) PublishWake(_ context.Context, _ protocol.WakeEnvelope) error {
	p.log.add("wake")
	return nil
}

func mergeConfig(h *actorrt.MemHarness) actorrt.Config[testCtrl, testDom] {
	return actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		Boundary:          protocol.BoundaryMergeToRun,
		AckReminderName:   "merge-ack-retry",
		ReminderScheduler: h.ReminderScheduler(),
		RelayPublisher:    h.Publisher(),
	}
}

func TestFlushHeadOutbox_DrainsMultipleRowsInFIFOOrder(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		Boundary:          protocol.BoundaryMergeToRun,
		AckReminderName:   "merge-ack-retry",
		ReminderScheduler: h.ReminderScheduler(),
		Fallback:          h.Fallback(),
	})
	sm := h.StateManager()
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0", "m-1", "m-2")))

	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}))

	delivered := h.FallbackDeliveries()
	require.Len(t, delivered, 3, "a settled head must chain into the next durable row")
	assert.Equal(t, []string{"m-0", "m-1", "m-2"},
		[]string{delivered[0].MessageID, delivered[1].MessageID, delivered[2].MessageID},
		"the loopback drain must preserve durable FIFO order")

	final, err := rt.LoadEnvelope(ctx, sm)
	require.NoError(t, err)
	assert.Empty(t, final.Outbox)
	assert.Empty(t, h.ReminderScheduler().RegisteredFor("MergeActor", "merge-1"),
		"an empty queue must leave no armed retry reminder")
}

func TestFlushHeadOutbox_RetryableLoopbackReArmsReminder(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		Boundary:          protocol.BoundaryMergeToRun,
		AckReminderName:   "merge-ack-retry",
		AckRetryPeriod:    50 * time.Millisecond,
		ReminderScheduler: h.ReminderScheduler(),
		Fallback:          h.Fallback(protocol.AckRetryableError),
	})
	sm := h.StateManager()
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0", "m-1")))

	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}))

	assert.Len(t, h.FallbackDeliveries(), 1, "only the head is delivered before a retryable verdict")
	reminder, ok := h.ReminderScheduler().ReminderFor("MergeActor", "merge-1", "merge-ack-retry")
	require.True(t, ok, "a retryable loopback verdict must re-arm the retry timer")
	assert.Equal(t, 50*time.Millisecond, reminder.Period)

	env, err := rt.LoadEnvelope(ctx, sm)
	require.NoError(t, err)
	assert.Len(t, env.Outbox, 2, "a retryable verdict keeps every durable row")
}

func TestFlushHeadOutbox_HasDaprClientSuppressesLoopback(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		Boundary:          protocol.BoundaryMergeToRun,
		AckReminderName:   "merge-ack-retry",
		ReminderScheduler: h.ReminderScheduler(),
		HasDaprClient:     true,
		Fallback:          h.Fallback(protocol.AckAccepted),
	})
	sm := h.StateManager()
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0")))

	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}))

	assert.Empty(t, h.FallbackDeliveries(), "a real Dapr client owns dispatch; the loopback must stay idle")
	assert.Empty(t, h.Publisher().PublishedOutbox())
	_, armed := h.ReminderScheduler().ReminderFor("MergeActor", "merge-1", "merge-ack-retry")
	assert.True(t, armed, "the Dapr-client path still arms the retry timer")
}

func TestFlushHeadOutbox_EmptyAckReminderNameDisablesRegistration(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("registry-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "ProcessRegistryActor",
		Boundary:          protocol.BoundaryRegistryToOwner,
		ReminderScheduler: h.ReminderScheduler(),
		RelayPublisher:    h.Publisher(),
	})
	sm := h.StateManager()
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0")))

	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "registry-1", testCtrl{}, testDom{}))

	assert.Len(t, h.Publisher().PublishedOutbox(), 1, "publishing still happens without a dedicated timer")
	assert.Empty(t, h.ReminderScheduler().Registered(), "an empty AckReminderName disables registration")
	assert.Empty(t, h.ReminderScheduler().Unregistered())
}

func TestFlushHeadOutbox_RegistersReminderBeforePublish(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	log := &orderingLog{}
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		Boundary:          protocol.BoundaryMergeToRun,
		AckReminderName:   "merge-ack-retry",
		ReminderScheduler: recordingScheduler{log: log},
		RelayPublisher:    recordingPublisher{log: log},
	})
	sm := h.StateManager()
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0", "m-1")))

	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}))

	assert.Equal(t, []string{"register:merge-ack-retry", "publish:m-0"}, log.snapshot(),
		"the retry timer must be armed before the payload leaves, and only the queue head may be published")

	env, err := rt.LoadEnvelope(ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, []string{"m-0", "m-1"}, []string{env.Outbox[0].MessageID, env.Outbox[1].MessageID},
		"publishing the head must not consume or reorder the durable tail")
}

func TestFlushHeadOutbox_UsesCustomAndDefaultAckRetryPeriod(t *testing.T) {
	ctx := context.Background()

	custom := actorrt.NewMemHarness()
	customRT := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		AckReminderName:   "merge-ack-retry",
		AckRetryPeriod:    250 * time.Millisecond,
		ReminderScheduler: custom.ReminderScheduler(),
		RelayPublisher:    custom.Publisher(),
	})
	require.NoError(t, customRT.SaveAtomic(ctx, custom.StateManager(), testEnvelope("sha-1", "m-0")))
	require.NoError(t, customRT.FlushHeadOutbox(ctx, newLock(), custom.StateManager(), "merge-1", testCtrl{}, testDom{}))
	customReminder, ok := custom.ReminderScheduler().ReminderFor("MergeActor", "merge-1", "merge-ack-retry")
	require.True(t, ok)
	assert.Equal(t, 250*time.Millisecond, customReminder.Period)

	def := actorrt.NewMemHarness()
	defaultRT := actorrt.NewRuntime[testCtrl, testDom]("merge-1", mergeConfig(def))
	require.NoError(t, defaultRT.SaveAtomic(ctx, def.StateManager(), testEnvelope("sha-1", "m-0")))
	require.NoError(t, defaultRT.FlushHeadOutbox(ctx, newLock(), def.StateManager(), "merge-1", testCtrl{}, testDom{}))
	defaultReminder, ok := def.ReminderScheduler().ReminderFor("MergeActor", "merge-1", "merge-ack-retry")
	require.True(t, ok)
	assert.Equal(t, protocol.DefaultOutboxRetryPeriod, defaultReminder.Period,
		"an unset AckRetryPeriod must fall back to the protocol default")
}

func TestAckOutbox_StaleMessageIDIsIgnoredWithoutDispatch(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	pub := h.Publisher()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", mergeConfig(h))
	inner := h.StateManager()
	sm := &observingStateManager{StateManagerContext: inner}
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0", "m-1")))
	sm.reset()

	resp, err := rt.AckOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}, &protocol.AckOutboxReq{
		MessageID: "ghost",
		Verdict:   protocol.AckAccepted,
	})
	require.NoError(t, err)
	assert.False(t, resp.Cleared, "an unmatched acknowledgement settles nothing")
	assert.False(t, resp.Empty)
	assert.Empty(t, pub.PublishedOutbox(), "an unmatched acknowledgement must not dispatch")
	assert.Equal(t, 0, sm.setCalls, "an unmatched acknowledgement must not stage anything")
	assert.Equal(t, 0, sm.saveCalls, "an unmatched acknowledgement must not save")
	assert.Equal(t, 0, sm.flushCalls)

	env, err := rt.LoadEnvelope(ctx, sm)
	require.NoError(t, err)
	require.Len(t, env.Outbox, 2)
	assert.Equal(t, "m-0", env.Outbox[0].MessageID)
}

func TestAckOutbox_NonHeadAckClearsRowWithoutDispatch(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	pub := h.Publisher()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", mergeConfig(h))
	sm := &observingStateManager{StateManagerContext: h.StateManager()}
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0", "m-1", "m-2")))
	sm.reset()

	resp, err := rt.AckOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}, &protocol.AckOutboxReq{
		MessageID: "m-1",
		Verdict:   protocol.AckAccepted,
	})
	require.NoError(t, err)
	assert.True(t, resp.Cleared)
	assert.False(t, resp.Empty)
	assert.Empty(t, pub.PublishedOutbox(),
		"settling a non-head row must not re-dispatch the unchanged head")
	assert.Equal(t, 1, sm.setCalls, "settling one row is exactly one Set")
	assert.Equal(t, 1, sm.saveCalls, "settling one row is exactly one Save")
	assert.Equal(t, 0, sm.flushCalls, "a successful settlement must not Flush")

	env, err := rt.LoadEnvelope(ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, []string{"m-0", "m-2"}, []string{env.Outbox[0].MessageID, env.Outbox[1].MessageID})
}

func TestAckOutbox_FailedSavePreservesHeadAndSuppressesDispatch(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	pub := h.Publisher()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", mergeConfig(h))
	inner := h.StateManager()
	sm := &observingStateManager{StateManagerContext: inner}
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0", "m-1")))
	sm.reset()
	inner.FailNextSave = true

	_, err := rt.AckOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}, &protocol.AckOutboxReq{
		MessageID: "m-0",
		Verdict:   protocol.AckAccepted,
	})
	require.Error(t, err, "a failed acknowledgement save must surface")

	assert.Empty(t, pub.PublishedOutbox(), "no dispatch may happen when the settlement was not durable")
	assert.Equal(t, 1, sm.setCalls)
	assert.Equal(t, 1, sm.saveCalls)
	assert.Equal(t, 1, sm.flushCalls, "a failed acknowledgement save must flush exactly once")
	env, err := rt.LoadEnvelope(ctx, sm)
	require.NoError(t, err)
	require.Len(t, env.Outbox, 2, "the failed settlement must leave the queue intact")
	assert.Equal(t, "m-0", env.Outbox[0].MessageID, "the head must be preserved")
}

func TestAckOutbox_RedeliversNewHeadAfterClearingHead(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	pub := h.Publisher()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", mergeConfig(h))
	sm := &observingStateManager{StateManagerContext: h.StateManager()}
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0", "m-1")))
	sm.reset()

	resp, err := rt.AckOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}, &protocol.AckOutboxReq{
		MessageID: "m-0",
		Verdict:   protocol.AckAccepted,
	})
	require.NoError(t, err)
	require.True(t, resp.Cleared)
	require.False(t, resp.Empty)
	assert.Equal(t, 1, sm.setCalls, "clearing the head is exactly one Set")
	assert.Equal(t, 1, sm.saveCalls, "clearing the head is exactly one Save, not one per dispatch")
	assert.Equal(t, 0, sm.flushCalls)

	published := pub.PublishedOutbox()
	require.Len(t, published, 1, "the new head is dispatched exactly once")
	assert.Equal(t, "m-1", published[0].MessageID)
}

func TestAckOutbox_RetryableVerdictReArmsCustomReminderAndEmptyUnregisters(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		Boundary:          protocol.BoundaryMergeToRun,
		AckReminderName:   "merge-ack-retry",
		AckRetryPeriod:    10 * time.Millisecond,
		ReminderScheduler: h.ReminderScheduler(),
	})
	sm := h.StateManager()
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0", "m-1")))

	mu := newLock()
	resp, err := rt.AckOutbox(ctx, mu, sm, "merge-1", testCtrl{}, testDom{}, &protocol.AckOutboxReq{
		MessageID: "m-0",
		Verdict:   protocol.AckRetryableError,
	})
	require.NoError(t, err)
	assert.False(t, resp.Cleared)
	assert.False(t, resp.Empty)
	assert.Equal(t, []string{"merge-ack-retry"}, h.ReminderScheduler().RegisteredFor("MergeActor", "merge-1"))

	for _, id := range []string{"m-0", "m-1"} {
		resp, err = rt.AckOutbox(ctx, mu, sm, "merge-1", testCtrl{}, testDom{}, &protocol.AckOutboxReq{
			MessageID: id,
			Verdict:   protocol.AckAccepted,
		})
		require.NoError(t, err)
		assert.True(t, resp.Cleared)
	}
	assert.True(t, resp.Empty)
	assert.NotEmpty(t, h.ReminderScheduler().Unregistered())
	assert.Equal(t,
		"MergeActor/merge-1/merge-ack-retry",
		h.ReminderScheduler().Unregistered()[0],
		"cancellation must be scoped to the owning actor")
}

func TestFlushHeadOutbox_UnregistersReminderWhenEmpty(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		AckReminderName:   "merge-ack-retry",
		ReminderScheduler: h.ReminderScheduler(),
	})
	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), h.StateManager(), "merge-1", testCtrl{}, testDom{}))
	assert.Equal(t, []string{"MergeActor/merge-1/merge-ack-retry"}, h.ReminderScheduler().Unregistered())
}

func TestFlushHeadOutbox_TransformOutgoingRefreshesHeadPayload(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		Boundary:          protocol.BoundaryMergeToRun,
		AckReminderName:   "merge-ack-retry",
		ReminderScheduler: h.ReminderScheduler(),
		Fallback:          h.Fallback(protocol.AckRetryableError, protocol.AckAccepted),
		TransformOutgoing: func(ctrl testCtrl, _ testDom, env protocol.OutboxEnvelope) protocol.OutboxEnvelope {
			env.Payload = json.RawMessage(`{"sha":"` + ctrl.LatestSHA + `"}`)
			return env
		},
	})
	sm := h.StateManager()
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0")))

	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}))
	delivered := h.FallbackDeliveries()
	require.Len(t, delivered, 1)
	assert.Equal(t, "sha-1", payloadSHA(t, delivered[0]))

	env, err := rt.LoadEnvelope(ctx, sm)
	require.NoError(t, err)
	env.Control.LatestSHA = "sha-2"
	require.NoError(t, rt.SaveAtomic(ctx, sm, env))

	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}))
	delivered = h.FallbackDeliveries()
	require.Len(t, delivered, 2)
	assert.Equal(t, "sha-2", payloadSHA(t, delivered[1]),
		"TransformOutgoing must refresh the head on every redelivery")

	final, err := rt.LoadEnvelope(ctx, sm)
	require.NoError(t, err)
	assert.Empty(t, final.Outbox, "an accepted verdict clears the durable head")
}

// lockProbePublisher records whether the turn mutex was already released when
// the external publish ran. TryLock succeeds only when nobody holds the lock.
type lockProbePublisher struct {
	mu        *sync.Mutex
	published []protocol.OutboxEnvelope
	heldLock  bool
}

func (p *lockProbePublisher) PublishOutbox(_ context.Context, env protocol.OutboxEnvelope) error {
	if p.mu.TryLock() {
		p.heldLock = true
		p.mu.Unlock()
	}
	p.published = append(p.published, env)
	return nil
}

func (p *lockProbePublisher) PublishWake(_ context.Context, _ protocol.WakeEnvelope) error {
	return nil
}

func TestFlushHeadOutbox_TransformRunsUnderLockAndPublishAfterUnlock(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	mu := newLock()
	pub := &lockProbePublisher{mu: mu}
	transformSawUnlocked := false
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		Boundary:          protocol.BoundaryMergeToRun,
		AckReminderName:   "merge-ack-retry",
		ReminderScheduler: h.ReminderScheduler(),
		RelayPublisher:    pub,
		TransformOutgoing: func(ctrl testCtrl, _ testDom, env protocol.OutboxEnvelope) protocol.OutboxEnvelope {
			if mu.TryLock() {
				transformSawUnlocked = true
				mu.Unlock()
			}
			env.Payload = json.RawMessage(`{"sha":"` + ctrl.LatestSHA + `"}`)
			return env
		},
	})
	sm := h.StateManager()
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0", "m-1")))

	require.NoError(t, rt.FlushHeadOutbox(ctx, mu, sm, "merge-1", testCtrl{}, testDom{}))

	assert.False(t, transformSawUnlocked, "TransformOutgoing must read Control/Domain under the turn lock")
	assert.True(t, pub.heldLock, "the external publish must happen after the turn lock is released")
	require.Len(t, pub.published, 1, "only the head of a multi-row queue may be published")
	assert.Equal(t, "m-0", pub.published[0].MessageID)
	assert.Equal(t, "sha-1", payloadSHA(t, pub.published[0]))
}

func TestFlushHeadOutbox_NoTransportKeepsQueueDurableAndArmsReminder(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		Boundary:          protocol.BoundaryMergeToRun,
		AckReminderName:   "merge-ack-retry",
		AckRetryPeriod:    123 * time.Millisecond,
		ReminderScheduler: h.ReminderScheduler(),
	})
	sm := h.StateManager()
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0", "m-1")))

	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}))

	assert.Empty(t, h.Publisher().PublishedOutbox(), "no relay publisher is configured")
	assert.Empty(t, h.FallbackDeliveries(), "no loopback handler is configured")

	// The queue must stay durable across a deactivation, not merely in the cache.
	reloaded, err := rt.LoadEnvelope(ctx, sm.SimulateDeactivate())
	require.NoError(t, err)
	require.Len(t, reloaded.Outbox, 2, "a transport-less flush must keep every durable row")
	assert.Equal(t, []string{"m-0", "m-1"},
		[]string{reloaded.Outbox[0].MessageID, reloaded.Outbox[1].MessageID},
		"the durable queue must keep FIFO order")
	assert.Equal(t, "sha-1", payloadSHA(t, reloaded.Outbox[0]))

	reminder, ok := h.ReminderScheduler().ReminderFor("MergeActor", "merge-1", "merge-ack-retry")
	require.True(t, ok, "the no-transport branch must arm the retry timer")
	assert.Equal(t, 123*time.Millisecond, reminder.Period)
}

func TestAckOutbox_EmptyAckReminderNameNeverCancelsReminder(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("registry-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "ProcessRegistryActor",
		Boundary:          protocol.BoundaryRegistryToOwner,
		ReminderScheduler: h.ReminderScheduler(),
	})
	sm := h.StateManager()
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0")))

	mu := newLock()
	require.NoError(t, rt.FlushHeadOutbox(ctx, mu, sm, "registry-1", testCtrl{}, testDom{}))
	assert.Empty(t, h.ReminderScheduler().Unregistered(), "a nonempty queue is not cancelled")

	// Acknowledging the only row empties the queue and would unregister a
	// configured timer. With an empty AckReminderName the guard must skip it.
	resp, err := rt.AckOutbox(ctx, mu, sm, "registry-1", testCtrl{}, testDom{}, &protocol.AckOutboxReq{
		MessageID: "m-0",
		Verdict:   protocol.AckAccepted,
	})
	require.NoError(t, err)
	require.True(t, resp.Empty)

	assert.Empty(t, h.ReminderScheduler().Registered())
	assert.Empty(t, h.ReminderScheduler().Unregistered(),
		"an empty AckReminderName must disable cancellation as well as registration")
	assert.Empty(t, h.ReminderScheduler().Triggered())
}

func TestAckOutbox_ReminderOwnerIsTheBoundActor(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	shared := h.ReminderScheduler()

	newActor := func(id string) (*actorrt.Runtime[testCtrl, testDom], *actorrt.MemStateManager) {
		rt := actorrt.NewRuntime[testCtrl, testDom](id, actorrt.Config[testCtrl, testDom]{
			ActorType:         "MergeActor",
			Boundary:          protocol.BoundaryMergeToRun,
			AckReminderName:   "merge-ack-retry",
			ReminderScheduler: shared,
		})
		return rt, actorrt.NewMemStateManager()
	}
	actorA, smA := newActor("merge-a")
	actorB, smB := newActor("merge-b")

	require.NoError(t, actorA.SaveAtomic(ctx, smA, testEnvelope("sha-1", "a-0")))
	require.NoError(t, actorB.SaveAtomic(ctx, smB, testEnvelope("sha-1", "b-0")))

	// Register for both actors, then settle B's head through an actor-A call that
	// claims B's id. The mismatch must fail closed before any state or reminder
	// operation, leaving B's timer armed.
	require.NoError(t, actorA.FlushHeadOutbox(ctx, newLock(), smA, "merge-a", testCtrl{}, testDom{}))
	require.NoError(t, actorB.FlushHeadOutbox(ctx, newLock(), smB, "merge-b", testCtrl{}, testDom{}))
	assert.Equal(t, []string{"MergeActor/merge-a/merge-ack-retry", "MergeActor/merge-b/merge-ack-retry"},
		shared.Registered())

	_, err := actorB.AckOutbox(ctx, newLock(), smA, "merge-a", testCtrl{}, testDom{}, &protocol.AckOutboxReq{
		MessageID: "a-0",
		Verdict:   protocol.AckAccepted,
	})
	require.ErrorIs(t, err, actorrt.ErrActorIDMismatch,
		"a runtime must never act on another actor's id")
	assert.Equal(t, []string{"merge-ack-retry"}, shared.RegisteredFor("MergeActor", "merge-a"),
		"a mismatched call must not disturb actor A's reminder")
	assert.Equal(t, []string{"merge-ack-retry"}, shared.RegisteredFor("MergeActor", "merge-b"),
		"a mismatched call must not disturb actor B's reminder")
	assert.Empty(t, shared.Unregistered())

	// The rejected call must also leave actor A's durable queue untouched.
	unsettled, err := actorA.LoadEnvelope(ctx, smA)
	require.NoError(t, err)
	require.Len(t, unsettled.Outbox, 1, "a mismatched call must not settle another actor's row")
	assert.Equal(t, "a-0", unsettled.Outbox[0].MessageID)

	// Its own identity still works end to end.
	resp, err := actorB.AckOutbox(ctx, newLock(), smB, "merge-b", testCtrl{}, testDom{}, &protocol.AckOutboxReq{
		MessageID: "b-0",
		Verdict:   protocol.AckAccepted,
	})
	require.NoError(t, err)
	require.True(t, resp.Empty)
	assert.Equal(t, []string{"MergeActor/merge-b/merge-ack-retry"}, shared.Unregistered(),
		"cancellation must target only the bound actor's reminder")
}
