package actorrt_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actorrt"
)

func TestMemStateManager_FailedSaveKeepsStagedVisibleUntilFlush(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()

	committed := map[string]string{"v": "1"}
	require.NoError(t, sm.Set(ctx, "cfg", committed))
	require.NoError(t, sm.Save(ctx))

	staged := map[string]string{"v": "2"}
	require.NoError(t, sm.Set(ctx, "cfg", staged))
	sm.FailNextSave = true
	require.Error(t, sm.Save(ctx))

	var got map[string]string
	require.NoError(t, sm.Get(ctx, "cfg", &got))
	assert.Equal(t, map[string]string{"v": "2"}, got,
		"a failed Save must keep staged-first visibility until Flush")
	present, err := sm.Contains(ctx, "cfg")
	require.NoError(t, err)
	assert.True(t, present)

	sm.Flush(ctx)

	require.NoError(t, sm.Get(ctx, "cfg", &got))
	assert.Equal(t, map[string]string{"v": "1"}, got,
		"Flush must restore the last committed value")
}

func TestMemStateManager_FlushDiscardsStagedOnlyKey(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	require.NoError(t, sm.Set(ctx, "scratch", map[string]string{"a": "b"}))

	present, err := sm.Contains(ctx, "scratch")
	require.NoError(t, err)
	require.True(t, present, "staged writes are visible before a Save")

	sm.Flush(ctx)

	present, err = sm.Contains(ctx, "scratch")
	require.NoError(t, err)
	assert.False(t, present, "Flush drops staged-only keys")
}

func TestMemStateManager_KeysReportStagedAndCommitted(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	require.NoError(t, sm.Set(ctx, "b", map[string]int{"n": 1}))
	require.NoError(t, sm.Save(ctx))
	require.NoError(t, sm.Set(ctx, "a", map[string]int{"n": 2}))

	assert.Equal(t, []string{"a", "b"}, sm.Keys(), "staged keys are visible to Keys before a Save")
}

func TestMemReminderScheduler_UnregisterIsActorScoped(t *testing.T) {
	ctx := context.Background()
	s := actorrt.NewMemReminderScheduler()

	require.NoError(t, s.RegisterReminder(ctx, "MergeActor", "merge-1", "merge-ack-retry", time.Second, time.Second))
	require.NoError(t, s.RegisterReminder(ctx, "MergeActor", "merge-2", "merge-ack-retry", time.Second, time.Second))
	require.Equal(t, []string{
		"MergeActor/merge-1/merge-ack-retry",
		"MergeActor/merge-2/merge-ack-retry",
	}, s.Registered(), "same-name reminders for different actors must coexist")

	require.NoError(t, s.UnregisterReminder(ctx, "MergeActor", "merge-1", "merge-ack-retry"))

	assert.Equal(t, []string{"merge-ack-retry"}, s.RegisteredFor("MergeActor", "merge-2"),
		"cancelling one actor's reminder must leave the other armed")
	assert.Empty(t, s.RegisteredFor("MergeActor", "merge-1"))

	assert.False(t, s.TriggerReminderFor("MergeActor", "merge-1", "merge-ack-retry"),
		"the cancelled reminder must not fire")
	assert.True(t, s.TriggerReminderFor("MergeActor", "merge-2", "merge-ack-retry"),
		"the surviving reminder must still fire")
	assert.Equal(t, []string{"MergeActor/merge-2/merge-ack-retry"}, s.Triggered())
}

func TestSimulateDeactivate_PreservesCommittedState(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{ActorType: "TestActor"})
	require.NoError(t, rt.SaveAtomic(ctx, h.StateManager(), testEnvelope("sha-1", "m-0")))

	// A dirty, unsaved stage must vanish on deactivate while committed state survives.
	require.NoError(t, h.StateManager().Set(ctx, "scratch", map[string]string{"x": "y"}))
	revived := h.StateManager().SimulateDeactivate()

	got, err := actorrt.LoadEnvelope[testCtrl, testDom](ctx, revived)
	require.NoError(t, err)
	assert.Equal(t, "sha-1", got.Control.LatestSHA)
	require.Len(t, got.Outbox, 1)

	var scratch map[string]string
	require.Error(t, revived.Get(ctx, "scratch", &scratch), "staged-only data must not survive a deactivate")

	ok, err := revived.Contains(ctx, "scratch")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestMemHarness_OutOfOrderDeliveriesReversesPublishedOrder(t *testing.T) {
	h := actorrt.NewMemHarness()
	env := testEnvelope("sha-1", "m-0", "m-1")
	for _, item := range env.Outbox {
		require.NoError(t, h.Publisher().PublishOutbox(context.Background(), item))
	}
	reordered := h.OutOfOrderDeliveries()
	require.Len(t, reordered, 2)
	assert.Equal(t, "m-1", reordered[0].MessageID)
	assert.Equal(t, "m-0", reordered[1].MessageID)
}

func TestMemHarness_TriggerReminderRecordsRegistration(t *testing.T) {
	h := actorrt.NewMemHarness()
	require.NoError(t, h.ReminderScheduler().RegisterReminder(
		context.Background(), "MergeActor", "merge-1", "merge-ack-retry", time.Millisecond, time.Millisecond,
	))
	assert.True(t, h.TriggerReminder("merge-ack-retry"))
	assert.False(t, h.TriggerReminder("missing"))
}
