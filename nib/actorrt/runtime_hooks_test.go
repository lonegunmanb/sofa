package actorrt_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

func TestRuntimeBeforeSaveFailureDoesNotCommit(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	boom := errors.New("write-ahead reminder failed")
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		AckReminderName:   "merge-ack-retry",
		ReminderScheduler: h.ReminderScheduler(),
		BeforeSave: func(_ context.Context, _ *actorrt.PersistedEnvelope[testCtrl, testDom]) error {
			return boom
		},
	})

	err := rt.SaveAtomic(ctx, h.StateManager(), testEnvelope("sha-1", "m-0"))
	require.ErrorIs(t, err, boom)
	assert.Empty(t, h.StateManager().Keys(), "a failed pre-save hook must leave the committed store untouched")
}

func TestRuntimeBeforeSaveRunsBeforePersistence(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	order := make([]string, 0, 2)
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		AckReminderName:   "merge-ack-retry",
		ReminderScheduler: h.ReminderScheduler(),
		BeforeSave: func(_ context.Context, env *actorrt.PersistedEnvelope[testCtrl, testDom]) error {
			order = append(order, "before")
			env.NextOutboxSeq++
			env.Outbox = append(env.Outbox, testEnvelope("sha-1", "m-hook").Outbox...)
			return nil
		},
	})

	env := testEnvelope("sha-1")
	env.Outbox = nil
	require.NoError(t, rt.SaveAtomic(ctx, h.StateManager(), env))
	assert.Equal(t, []string{"before"}, order)
	loaded, err := rt.LoadEnvelope(ctx, h.StateManager())
	require.NoError(t, err)
	assert.Len(t, loaded.Outbox, 1, "the hook's staged outbox must commit in the same atomic save")
	assert.Equal(t, uint64(1), loaded.NextOutboxSeq)
}

func TestRuntimeKeepReminderSurvivesEmptyOutbox(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		AckReminderName:   "merge-ack-retry",
		ReminderScheduler: h.ReminderScheduler(),
		KeepReminder: func(_ testCtrl, dom testDom) bool {
			return dom.Counter > 0
		},
	})
	sm := h.StateManager()
	env := testEnvelope("sha-1")
	env.Outbox = nil
	env.Domain.Counter = 1
	require.NoError(t, rt.SaveAtomic(ctx, sm, env))

	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}))
	assert.Empty(t, h.ReminderScheduler().Unregistered(), "a retained obligation keeps the reminder armed")

	env.Domain.Counter = 0
	require.NoError(t, rt.SaveAtomic(ctx, sm, env))
	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}))
	assert.Equal(t, []string{"MergeActor/merge-1/merge-ack-retry"}, h.ReminderScheduler().Unregistered())
}

func TestRuntimeKeepReminderChecksReceiptAfterAckOutbox(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		AckReminderName:   "merge-ack-retry",
		AckRetryPeriod:    10 * time.Millisecond,
		ReminderScheduler: h.ReminderScheduler(),
		KeepReminder: func(_ testCtrl, dom testDom) bool {
			return dom.Counter > 0
		},
	})
	sm := h.StateManager()
	env := testEnvelope("sha-1", "m-0")
	env.Domain.Counter = 1
	require.NoError(t, rt.SaveAtomic(ctx, sm, env))

	_, err := rt.AckOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}, &protocol.AckOutboxReq{MessageID: "m-0", Verdict: protocol.AckAccepted})
	require.NoError(t, err)
	assert.Empty(t, h.ReminderScheduler().Unregistered())
}
