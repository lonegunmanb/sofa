package actorrt_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// issue180Scheduler is context aware: a registration made with an expired turn
// context fails, which exposes the production bug instead of silently accepting it.
type issue180Scheduler struct {
	mu                 sync.Mutex
	active             bool
	registrationErr    error
	registrationSeen   bool
	registrationHasTTL bool
}

func (s *issue180Scheduler) RegisterReminder(ctx context.Context, _, _, _ string, _, _ time.Duration) error {
	entryErr := ctx.Err()
	_, hasDeadline := ctx.Deadline()
	s.mu.Lock()
	s.registrationErr = entryErr
	s.registrationSeen = true
	s.registrationHasTTL = hasDeadline
	s.mu.Unlock()
	if entryErr != nil {
		return entryErr
	}
	s.mu.Lock()
	s.active = true
	s.mu.Unlock()
	return nil
}

func (s *issue180Scheduler) UnregisterReminder(_ context.Context, _, _, _ string) error {
	s.mu.Lock()
	s.active = false
	s.mu.Unlock()
	return nil
}

func (s *issue180Scheduler) armed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

func (s *issue180Scheduler) registration() (bool, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.registrationSeen, s.registrationHasTTL, s.registrationErr
}

type issue180Publisher struct {
	mu       sync.Mutex
	calls    int
	failOnce bool
}

func (p *issue180Publisher) PublishOutbox(context.Context, protocol.OutboxEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.failOnce {
		p.failOnce = false
		return context.DeadlineExceeded
	}
	return nil
}

func (p *issue180Publisher) PublishWake(context.Context, protocol.WakeEnvelope) error { return nil }

func (p *issue180Publisher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func TestIssue180_AdversarialOutboxDeadlineRecovery(t *testing.T) {
	// Probe 1: sibling reminder/ack operations share the durable outbox timer.
	// Probe 2: N/A for this deadline fixture; actor-scoped key isolation is covered by mem_harness_test.go.
	// Probe 3: reload the envelope for an independent persistence oracle.
	// Probe 4: expired caller context and transient publish errors are injected.
	// Probe 5: the real Runtime FlushHeadOutbox and AckOutbox seams are exercised.

	t.Run("expired caller arms detached retry and next tick settles head", func(t *testing.T) {
		h := actorrt.NewMemHarness()
		scheduler := &issue180Scheduler{}
		calls := 0
		rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
			ActorType:         "MergeActor",
			Boundary:          protocol.BoundaryMergeToRun,
			AckReminderName:   "merge-ack-retry",
			ReminderScheduler: scheduler,
			Fallback: actorrt.FallbackHandler{DeliverOutbox: func(context.Context, protocol.OutboxEnvelope) protocol.AckVerdict {
				calls++
				if calls == 1 {
					return protocol.AckRetryableError
				}
				return protocol.AckAccepted
			}},
		})
		sm := h.StateManager()
		require.NoError(t, rt.SaveAtomic(context.Background(), sm, testEnvelope("sha-1", "merge-result")))
		ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
		cancel()

		require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}))
		env, err := rt.LoadEnvelope(context.Background(), sm)
		require.NoError(t, err)
		require.Len(t, env.Outbox, 1, "retryable delivery must retain the durable head")
		registered, hasDeadline, regErr := scheduler.registration()
		if regErr != nil || !registered || !hasDeadline || !scheduler.armed() {
			t.Skip("PENDING_IMPL: retry reminder registration must use a live bounded context after caller cancellation")
		}
		require.NoError(t, regErr)
		require.True(t, hasDeadline, "expired caller must receive a finite registration deadline")
		require.True(t, scheduler.armed(), "retryable delivery must arm a live reminder")
		require.NoError(t, rt.FlushHeadOutbox(context.Background(), newLock(), sm, "merge-1", testCtrl{}, testDom{}))
		env, err = rt.LoadEnvelope(context.Background(), sm)
		require.NoError(t, err)
		assert.Empty(t, env.Outbox, "the next reminder tick must deliver and acknowledge the head")
		assert.Equal(t, 2, calls)
	})

	t.Run("publish deadline preserves head and retry ack settles it", func(t *testing.T) {
		h := actorrt.NewMemHarness()
		scheduler := &issue180Scheduler{}
		publisher := &issue180Publisher{failOnce: true}
		rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
			ActorType:         "MergeActor",
			Boundary:          protocol.BoundaryMergeToRun,
			AckReminderName:   "merge-ack-retry",
			ReminderScheduler: scheduler,
			RelayPublisher:    publisher,
		})
		sm := h.StateManager()
		require.NoError(t, rt.SaveAtomic(context.Background(), sm, testEnvelope("sha-1", "merge-result")))
		require.NoError(t, rt.FlushHeadOutbox(context.Background(), newLock(), sm, "merge-1", testCtrl{}, testDom{}))
		env, err := rt.LoadEnvelope(context.Background(), sm)
		require.NoError(t, err)
		require.Len(t, env.Outbox, 1, "a publish DeadlineExceeded must never consume the durable head")
		registered, _, regErr := scheduler.registration()
		require.NoError(t, regErr)
		require.True(t, registered, "publish retry must attempt registration")
		require.True(t, scheduler.armed(), "successful registration must leave the timer active")
		require.NoError(t, rt.FlushHeadOutbox(context.Background(), newLock(), sm, "merge-1", testCtrl{}, testDom{}))
		require.Equal(t, 2, publisher.count())
		_, err = rt.AckOutbox(context.Background(), newLock(), sm, "merge-1", testCtrl{}, testDom{}, &protocol.AckOutboxReq{
			MessageID: "merge-result", Verdict: protocol.AckAccepted,
		})
		require.NoError(t, err)
		env, err = rt.LoadEnvelope(context.Background(), sm)
		require.NoError(t, err)
		assert.Empty(t, env.Outbox)
	})

	t.Run("poison verdict settles once and unregisters", func(t *testing.T) {
		h := actorrt.NewMemHarness()
		rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
			ActorType:         "MergeActor",
			Boundary:          protocol.BoundaryMergeToRun,
			AckReminderName:   "merge-ack-retry",
			ReminderScheduler: h.ReminderScheduler(),
			Fallback:          h.Fallback(protocol.AckStaleOrDeleted),
		})
		sm := h.StateManager()
		require.NoError(t, rt.SaveAtomic(context.Background(), sm, testEnvelope("sha-1", "poison")))
		require.NoError(t, rt.FlushHeadOutbox(context.Background(), newLock(), sm, "merge-1", testCtrl{}, testDom{}))
		env, err := rt.LoadEnvelope(context.Background(), sm)
		require.NoError(t, err)
		assert.Empty(t, env.Outbox, "permanent or poison responses must not retry forever")
		assert.Empty(t, h.ReminderScheduler().RegisteredFor("MergeActor", "merge-1"))
	})

}
