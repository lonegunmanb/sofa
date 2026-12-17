package merge

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actorrt"
)

type qcReminderScheduler struct {
	mu           sync.Mutex
	unregistered []string
}

func (s *qcReminderScheduler) RegisterSlotRetryReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

func (s *qcReminderScheduler) UnregisterSlotRetryReminder(_ context.Context, _, _, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unregistered = append(s.unregistered, name)
	return nil
}

func (s *qcReminderScheduler) unregisteredNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.unregistered...)
}

func TestReminderAdapterUnregisterRechecksDurableState(t *testing.T) {
	t.Parallel()
	scheduler := &qcReminderScheduler{}
	actor := NewMergeActor(Options{ReminderScheduler: scheduler})
	const actorID = "merge-test"
	actor.SetID(actorID)
	sm := actorrt.NewMemStateManager()
	actor.SetStateManager(sm)
	adapter, ok := actor.rt.Config().ReminderScheduler.(*reminderAdapter)
	require.True(t, ok)
	ctx := context.Background()

	seed := func(ctrl MergeCtrl) {
		t.Helper()
		env := actorrt.PersistedEnvelope[MergeCtrl, MergeDomain]{
			Control: ctrl,
			Domain:  NewMergeDomain(),
		}
		require.NoError(t, sm.Set(ctx, actorrt.KeyActorEnvelope, env))
		require.NoError(t, sm.Save(ctx))
	}

	seed(MergeCtrl{
		TicketRuns:    map[string]string{"t1": "run-1"},
		DispatchPhase: "IDLE",
		InFlight:      "none",
		PendingAcks:   []string{"t1"},
	})
	require.NoError(t, adapter.UnregisterReminder(ctx, ActorType, actorID, TaskAckRetryReminderName))
	assert.Empty(t, scheduler.unregisteredNames(), "a committed pending ACK must keep its retry reminder armed")

	seed(MergeCtrl{
		TicketRuns:    map[string]string{"t2": "run-1"},
		Queue:         []string{"t2"},
		DispatchPhase: "IDLE",
		InFlight:      "none",
	})
	require.NoError(t, adapter.UnregisterReminder(ctx, ActorType, actorID, DefaultSlotRetryReminderName))
	assert.Empty(t, scheduler.unregisteredNames(), "a refilled queue must keep its slot reminder armed")

	require.NoError(t, adapter.UnregisterReminder(ctx, ActorType, actorID, TaskAckRetryReminderName))
	assert.Equal(t, []string{TaskAckRetryReminderName}, scheduler.unregisteredNames())

	seed(MergeCtrl{
		TicketRuns:    map[string]string{},
		DispatchPhase: "IDLE",
		InFlight:      "none",
	})
	require.NoError(t, adapter.UnregisterReminder(ctx, ActorType, actorID, DefaultSlotRetryReminderName))
	assert.Equal(t, []string{TaskAckRetryReminderName, DefaultSlotRetryReminderName}, scheduler.unregisteredNames())
}
