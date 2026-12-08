package actorrt_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actorrt"
	"github.com/lonegunmanb/sofa/internal/protocol"
)

// TestRuntimeResolvesActorIDLazily proves a runtime built by the Dapr actor
// factory (before SetID has bound the instance) still acts on the real instance:
// outbox flush, ack settlement and reminder registration all use the lazily
// resolved id instead of rejecting the turn.
func TestRuntimeResolvesActorIDLazily(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("", actorrt.Config[testCtrl, testDom]{
		ActorType:         "MergeActor",
		Boundary:          protocol.BoundaryMergeToRun,
		AckReminderName:   "merge-ack-retry",
		ReminderScheduler: h.ReminderScheduler(),
		ActorIDFunc:       func() string { return "merge-live" },
		Fallback:          h.Fallback(protocol.AckRetryableError),
	})
	sm := h.StateManager()
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0", "m-1")))

	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "merge-live", testCtrl{}, testDom{}))
	require.Len(t, h.FallbackDeliveries(), 1, "the resolved instance must really dispatch its queue head")
	_, armed := h.ReminderScheduler().ReminderFor("MergeActor", "merge-live", "merge-ack-retry")
	assert.True(t, armed, "the ack timer must be armed on the resolved instance")

	resp, err := rt.AckOutbox(ctx, newLock(), sm, "merge-live", testCtrl{}, testDom{}, &protocol.AckOutboxReq{
		MessageID: "m-1",
		Verdict:   protocol.AckAccepted,
	})
	require.NoError(t, err)
	require.True(t, resp.Cleared)
	assert.False(t, resp.Empty)

	env, err := rt.LoadEnvelope(ctx, sm)
	require.NoError(t, err)
	require.Len(t, env.Outbox, 1)
	assert.Equal(t, "m-0", env.Outbox[0].MessageID)
	assert.Empty(t, h.ReminderScheduler().Unregistered(),
		"the queue is still non-empty, so the timer stays armed")
}

// TestRuntimeResolveActorIDRejectsStaticMismatch proves a statically bound
// runtime keeps its id authoritative and never consults ActorIDFunc.
func TestRuntimeResolveActorIDRejectsStaticMismatch(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType:   "MergeActor",
		Boundary:    protocol.BoundaryMergeToRun,
		ActorIDFunc: func() string { return "merge-other" },
	})
	sm := h.StateManager()
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "m-0")))

	err := rt.FlushHeadOutbox(ctx, newLock(), sm, "merge-2", testCtrl{}, testDom{})
	require.ErrorIs(t, err, actorrt.ErrActorIDMismatch,
		"a statically bound runtime must reject a foreign instance id")

	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}))
	require.NoError(t, rt.FlushHeadOutbox(ctx, newLock(), sm, "", testCtrl{}, testDom{}),
		"an empty argument still means the bound actor")
}

// TestAckOutboxRemovesOnlyTheNamedRow proves the ack settles exactly one durable
// row. A duplicated MessageID must never erase a row that was never delivered.
func TestAckOutboxRemovesOnlyTheNamedRow(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	rt := actorrt.NewRuntime[testCtrl, testDom]("merge-1", actorrt.Config[testCtrl, testDom]{
		ActorType: "MergeActor",
		Boundary:  protocol.BoundaryMergeToRun,
	})
	sm := h.StateManager()
	require.NoError(t, rt.SaveAtomic(ctx, sm, testEnvelope("sha-1", "dup", "dup", "tail")))

	resp, err := rt.AckOutbox(ctx, newLock(), sm, "merge-1", testCtrl{}, testDom{}, &protocol.AckOutboxReq{
		MessageID: "dup",
		Verdict:   protocol.AckAccepted,
	})
	require.NoError(t, err)
	require.True(t, resp.Cleared)

	env, err := rt.LoadEnvelope(ctx, sm)
	require.NoError(t, err)
	require.Len(t, env.Outbox, 2, "only the first matching row may be settled")
	assert.Equal(t, "dup", env.Outbox[0].MessageID)
	assert.Equal(t, "tail", env.Outbox[1].MessageID)
}

// TestFlushHeadOutboxPrefersFallbackOverDaprClient proves an explicitly injected
// loopback is a stronger statement than "a Dapr client exists": a cross-package
// Dapr integration test that injects the direct-dispatch function must really
// drain its queue instead of returning early and stranding the head.
func TestFlushHeadOutboxPrefersFallbackOverDaprClient(t *testing.T) {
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

	assert.Len(t, h.FallbackDeliveries(), 1, "an injected loopback wins over HasDaprClient")
	env, err := rt.LoadEnvelope(ctx, sm)
	require.NoError(t, err)
	assert.Empty(t, env.Outbox, "the delivered head must leave the durable queue")
}
