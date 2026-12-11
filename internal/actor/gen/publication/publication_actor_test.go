package publication_test

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/gen/publication"
	"github.com/lonegunmanb/sofa/internal/actorrt"
	"github.com/lonegunmanb/sofa/internal/protocol"
)

// pushCall records one Git boundary invocation and the durable operation record
// that was already persisted when the boundary ran.
type pushCall struct {
	opID               string
	epoch              uint64
	targetVersion      string
	expectedOldVersion string
	expectedGeneration uint64
	lease              string
	persisted          publication.PublicationCtrl
}

// fakeEffects is a controllable Git push boundary. It captures the coordinates
// and the persisted control state at call time so a test can prove the durable
// operation record precedes every write.
type fakeEffects struct {
	mu      sync.Mutex
	sm      *actorrt.MemStateManager
	outcome publication.PushOutcome
	calls   []pushCall
}

func (f *fakeEffects) IsActorEffects() {}

func (f *fakeEffects) IssuePush(
	opID string,
	epoch uint64,
	targetVersion string,
	expectedOldVersion string,
	expectedGeneration uint64,
	lease string,
) (publication.PushOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := pushCall{
		opID:               opID,
		epoch:              epoch,
		targetVersion:      targetVersion,
		expectedOldVersion: expectedOldVersion,
		expectedGeneration: expectedGeneration,
		lease:              lease,
	}
	if f.sm != nil {
		var env actorrt.PersistedEnvelope[publication.PublicationCtrl, publication.PublicationDomain]
		if err := f.sm.Get(context.Background(), actorrt.KeyActorEnvelope, &env); err == nil {
			call.persisted = env.Control
		}
	}
	f.calls = append(f.calls, call)
	return f.outcome, nil
}

func (f *fakeEffects) setOutcome(outcome publication.PushOutcome) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outcome = outcome
}

func (f *fakeEffects) snapshot() []pushCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pushCall(nil), f.calls...)
}

func newHarnessActor(t *testing.T, h *actorrt.MemHarness, fx publication.PublicationEffects) *publication.PublicationActor {
	t.Helper()
	a := publication.NewPublicationActor(publication.Options{
		Effects:           fx,
		ReminderScheduler: h.ReminderScheduler(),
		Fallback:          h.Fallback(),
	})
	a.SetID("n1")
	a.SetStateManager(h.StateManager())
	return a
}

func mustEnvelope(t *testing.T, h *actorrt.MemHarness) actorrt.PersistedEnvelope[publication.PublicationCtrl, publication.PublicationDomain] {
	t.Helper()
	var env actorrt.PersistedEnvelope[publication.PublicationCtrl, publication.PublicationDomain]
	require.NoError(t, h.StateManager().Get(context.Background(), actorrt.KeyActorEnvelope, &env))
	return env
}

func admitV1(t *testing.T, ctx context.Context, a *publication.PublicationActor) {
	t.Helper()
	ack, err := a.AdmitCandidate(ctx, publication.AdmitCandidateRequest{
		Node: "n1", Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
	})
	require.NoError(t, err)
	require.True(t, ack.Accepted)
}

func authorizeV1(t *testing.T, ctx context.Context, a *publication.PublicationActor, opID string, expectedGeneration uint64) {
	t.Helper()
	ack, err := a.AuthorizePublish(ctx, publication.AuthorizePublishRequest{
		OpID: opID, Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
		ExpectedVersion: "v0", ExpectedGeneration: expectedGeneration,
	})
	require.NoError(t, err)
	require.True(t, ack.Authorized)
}

func remoteUpdateV1(opID string) publication.RemoteUpdateRequest {
	return publication.RemoteUpdateRequest{
		OpID: opID, Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
		ExpectedVersion: "v0", ExpectedGeneration: 0,
	}
}

func TestPublicationActor_HappyPathConfirmsAndReleasesConfirmedVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	fx := &fakeEffects{sm: h.StateManager(), outcome: publication.PushIssued}
	a := newHarnessActor(t, h, fx)

	admitV1(t, ctx, a)
	authorizeV1(t, ctx, a, "o1", 0)

	calls := fx.snapshot()
	require.Len(t, calls, 1, "AuthorizePublish must loop back into exactly one IssuePush")
	assert.Equal(t, "o1", calls[0].opID)
	assert.Equal(t, uint64(1), calls[0].epoch)
	assert.Equal(t, "v1", calls[0].targetVersion)
	assert.Equal(t, "v0", calls[0].expectedOldVersion)
	assert.Equal(t, uint64(0), calls[0].expectedGeneration)
	assert.Equal(t, "l1", calls[0].lease)
	assert.Equal(t, "o1", calls[0].persisted.OpID, "the durable op record must exist before the Git write")
	assert.Equal(t, "v1", calls[0].persisted.TargetVersion)
	assert.Equal(t, "v0", calls[0].persisted.ExpectedOldVersion)
	assert.Equal(t, uint64(0), calls[0].persisted.ExpectedGeneration)
	assert.Equal(t, "AUTHORIZED", calls[0].persisted.Phase, "the effect runs between the authorized and issued saves")

	env := mustEnvelope(t, h)
	assert.Equal(t, "ISSUED", env.Control.Phase)
	assert.Empty(t, h.ReminderScheduler().RegisteredFor(publication.ActorType, "n1"),
		"the next durable reminder is armed only when the remote update is observed")

	update, err := a.RemoteUpdate(ctx, remoteUpdateV1("o1"))
	require.NoError(t, err)
	require.True(t, update.Applied)
	env = mustEnvelope(t, h)
	assert.Equal(t, "REMOTE", env.Control.Phase)
	assert.Equal(t, "v1", env.Control.RemoteTip)
	assert.Equal(t, uint64(1), env.Control.RemoteGeneration)
	assert.Equal(t, []string{"publication-ack-watchdog"}, h.ReminderScheduler().RegisteredFor(publication.ActorType, "n1"))

	duplicate, err := a.RemoteUpdate(ctx, remoteUpdateV1("o1"))
	require.NoError(t, err)
	assert.False(t, duplicate.Applied, "a duplicate ref-update callback is stale once the phase advanced")

	blocked, err := a.ReleaseMerge(ctx, publication.ReleaseRequest{Epoch: 1})
	require.NoError(t, err)
	assert.False(t, blocked.Released, "Merge must never release before confirmation")
	assert.Empty(t, h.FallbackDeliveries())

	ack, err := a.ReceiveAck(ctx, publication.ReceiveAckRequest{Epoch: 1})
	require.NoError(t, err)
	require.True(t, ack.Confirmed)
	env = mustEnvelope(t, h)
	assert.Equal(t, "CONFIRMED", env.Control.Phase)
	assert.Equal(t, "v1", env.Control.ConfirmedVersion)
	assert.Equal(t, uint64(1), env.Control.ConfirmedEpoch)
	assert.True(t, env.Control.RemoteStable)
	assert.ElementsMatch(t,
		[]string{"publication-release-downstream", "publication-release-merge"},
		h.ReminderScheduler().RegisteredFor(publication.ActorType, "n1"))

	duplicateAck, err := a.ReceiveAck(ctx, publication.ReceiveAckRequest{Epoch: 1})
	require.NoError(t, err)
	assert.False(t, duplicateAck.Confirmed, "a duplicate ack watchdog is idempotent but not a new confirmation")

	released, err := a.ReleaseMerge(ctx, publication.ReleaseRequest{Epoch: 1})
	require.NoError(t, err)
	require.True(t, released.Released)
	deliveries := h.FallbackDeliveries()
	require.Len(t, deliveries, 1)
	assert.Equal(t, protocol.HandoffBoundary("PUBLICATION_TO_MERGE"), deliveries[0].Boundary)
	assert.Equal(t, "MergeActor", deliveries[0].TargetActorType)
	assert.Equal(t, "r1", deliveries[0].TargetActorID)
	assert.Equal(t, "OnPublicationConfirmed", deliveries[0].TargetMethod)
	assert.Equal(t, "v1", deliveries[0].CorrelationID, "the release must carry the exact confirmed version")

	duplicateRelease, err := a.ReleaseMerge(ctx, publication.ReleaseRequest{Epoch: 1})
	require.NoError(t, err)
	assert.False(t, duplicateRelease.Released)
	assert.Len(t, h.FallbackDeliveries(), 1, "a duplicate release reminder must not emit twice")

	downstream, err := a.ReleaseDownstream(ctx, publication.ReleaseRequest{Epoch: 1})
	require.NoError(t, err)
	require.True(t, downstream.Released)
	deliveries = h.FallbackDeliveries()
	require.Len(t, deliveries, 2)
	assert.Equal(t, protocol.HandoffBoundary("PUBLICATION_TO_DOWNSTREAM"), deliveries[1].Boundary)
	assert.Equal(t, "RunActor", deliveries[1].TargetActorType)
	assert.Equal(t, "OnPublicationReleased", deliveries[1].TargetMethod)
	assert.Equal(t, "v1", deliveries[1].CorrelationID)
	assert.Empty(t, h.ReminderScheduler().RegisteredFor(publication.ActorType, "n1"))

	state, err := a.GetPublicationState(ctx, publication.PublicationGetStateRequest{})
	require.NoError(t, err)
	assert.Equal(t, "v1", state.ConfirmedVersion)
	assert.Equal(t, "v1", state.ReleaseVersion)
	assert.True(t, state.MergeReleased)
	assert.True(t, state.DownstreamReleased)
	assert.Equal(t, uint64(1), state.MergeReleaseCount)
	assert.Equal(t, uint64(1), state.DownstreamReleaseCount)
	assert.False(t, state.NeedReconcile)
}

func TestPublicationActor_TimeoutRequiresReconcileBeforeRemoteUpdate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	fx := &fakeEffects{sm: h.StateManager(), outcome: publication.PushTimedOut}
	a := newHarnessActor(t, h, fx)

	admitV1(t, ctx, a)
	authorizeV1(t, ctx, a, "o1", 0)
	require.Len(t, fx.snapshot(), 1)

	env := mustEnvelope(t, h)
	assert.Equal(t, "UNKNOWN", env.Control.Phase)
	assert.True(t, env.Control.NeedReconcile)
	assert.Equal(t, "o1", env.Control.OpID, "a timeout must not lose the durable operation")
	assert.Equal(t, []string{"publication-reconcile-retry"}, h.ReminderScheduler().RegisteredFor(publication.ActorType, "n1"))

	update, err := a.RemoteUpdate(ctx, remoteUpdateV1("o1"))
	require.NoError(t, err)
	assert.False(t, update.Applied, "a remote update must not advance while the outcome is unknown")
	env = mustEnvelope(t, h)
	assert.Equal(t, "UNKNOWN", env.Control.Phase)
	assert.True(t, env.Control.NeedReconcile)

	observed, err := a.ObserveRemote(ctx, publication.ObserveRemoteRequest{
		Epoch: 1, Tip: "v1", Generation: 1, Readable: true,
	})
	require.NoError(t, err)
	require.True(t, observed.Observed)
	reconciled, err := a.Reconcile(ctx, publication.ReconcileRequest{Epoch: 1})
	require.NoError(t, err)
	require.True(t, reconciled.Reconciled)
	env = mustEnvelope(t, h)
	assert.Equal(t, "REMOTE", env.Control.Phase)
	assert.False(t, env.Control.NeedReconcile)
	assert.Equal(t, "v1", env.Control.RemoteTip)
	assert.Equal(t, uint64(1), env.Control.RemoteGeneration)
	assert.Equal(t, []string{"publication-ack-watchdog"}, h.ReminderScheduler().RegisteredFor(publication.ActorType, "n1"))

	ack, err := a.ReceiveAck(ctx, publication.ReceiveAckRequest{Epoch: 1})
	require.NoError(t, err)
	require.True(t, ack.Confirmed)
	state, err := a.GetPublicationState(ctx, publication.PublicationGetStateRequest{})
	require.NoError(t, err)
	assert.Equal(t, "v1", state.ConfirmedVersion)
	assert.Equal(t, uint64(1), state.ConfirmedEpoch)
}

func TestPublicationActor_AbsentOutcomeClearsOpForFreshCAS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	fx := &fakeEffects{sm: h.StateManager(), outcome: publication.PushTimedOut}
	a := newHarnessActor(t, h, fx)

	admitV1(t, ctx, a)
	authorizeV1(t, ctx, a, "o1", 0)

	observed, err := a.ObserveRemote(ctx, publication.ObserveRemoteRequest{
		Epoch: 1, Tip: "v0", Generation: 0, Readable: true,
	})
	require.NoError(t, err)
	require.True(t, observed.Observed)
	reconciled, err := a.Reconcile(ctx, publication.ReconcileRequest{Epoch: 1})
	require.NoError(t, err)
	require.True(t, reconciled.Reconciled)
	env := mustEnvelope(t, h)
	assert.Equal(t, "IDLE", env.Control.Phase)
	assert.False(t, env.Control.NeedReconcile)
	assert.Equal(t, "none", env.Control.OpID, "an absent write clears the op so a fresh CAS can be authorized")
	assert.Equal(t, "v0", env.Control.RemoteTip)
	assert.Equal(t, uint64(0), env.Control.RemoteGeneration)

	fx.setOutcome(publication.PushIssued)
	authorizeV1(t, ctx, a, "o2", 0)
	calls := fx.snapshot()
	require.Len(t, calls, 2)
	assert.Equal(t, "o2", calls[1].opID)
	assert.Equal(t, "AUTHORIZED", calls[1].persisted.Phase)
	env = mustEnvelope(t, h)
	assert.Equal(t, "ISSUED", env.Control.Phase)
	assert.Equal(t, "o2", env.Control.OpID)
}

func TestPublicationActor_ABAAndLateOldEpochPushesStayStale(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	fx := &fakeEffects{sm: h.StateManager(), outcome: publication.PushIssued}
	a := newHarnessActor(t, h, fx)

	admitV1(t, ctx, a)
	authorizeV1(t, ctx, a, "o1", 0)
	update, err := a.RemoteUpdate(ctx, remoteUpdateV1("o1"))
	require.NoError(t, err)
	require.True(t, update.Applied)
	ack, err := a.ReceiveAck(ctx, publication.ReceiveAckRequest{Epoch: 1})
	require.NoError(t, err)
	require.True(t, ack.Confirmed)

	repoint, err := a.RemoteRepoint(ctx, publication.RemoteRepointRequest{Version: "v0"})
	require.NoError(t, err)
	require.True(t, repoint.Repointed)
	env := mustEnvelope(t, h)
	assert.Equal(t, "v0", env.Control.RemoteTip, "the shared branch is re-pointed back to an older version")
	assert.Equal(t, uint64(2), env.Control.RemoteGeneration)
	assert.False(t, env.Control.RemoteStable)
	assert.Equal(t, "UNKNOWN", env.Control.Phase)
	assert.True(t, env.Control.NeedReconcile)

	// A stale v1 update expects generation 0. The tip is v0 again, so a tip-only
	// CAS would wrongly accept it; the generation/op fence must reject it.
	stale, err := a.RemoteUpdate(ctx, remoteUpdateV1("o1"))
	require.NoError(t, err)
	assert.False(t, stale.Applied, "ABA must be rejected by the generation fence")
	env = mustEnvelope(t, h)
	assert.Equal(t, "v0", env.Control.RemoteTip)
	assert.Equal(t, uint64(2), env.Control.RemoteGeneration)

	lateAck, err := a.ReceiveAck(ctx, publication.ReceiveAckRequest{Epoch: 1})
	require.NoError(t, err)
	assert.False(t, lateAck.Confirmed, "an out-of-order ack cannot confirm while reconciliation is owed")

	_, err = a.ObserveRemote(ctx, publication.ObserveRemoteRequest{Epoch: 1, Tip: "v0", Generation: 2, Readable: true})
	require.NoError(t, err)
	reconciled, err := a.Reconcile(ctx, publication.ReconcileRequest{Epoch: 1})
	require.NoError(t, err)
	require.True(t, reconciled.Reconciled)

	admitted, err := a.AdmitCandidate(ctx, publication.AdmitCandidateRequest{
		Node: "n1", Worker: "w2", Lease: "l2", Epoch: 2, Version: "v2",
	})
	require.NoError(t, err)
	require.True(t, admitted.Accepted)
	authorized, err := a.AuthorizePublish(ctx, publication.AuthorizePublishRequest{
		OpID: "o2", Worker: "w2", Lease: "l2", Epoch: 2, Version: "v2",
		ExpectedVersion: "v0", ExpectedGeneration: 2,
	})
	require.NoError(t, err)
	require.True(t, authorized.Authorized)

	lateV1, err := a.RemoteUpdate(ctx, remoteUpdateV1("o1"))
	require.NoError(t, err)
	assert.False(t, lateV1.Applied, "a late v1 push after v2 was authorized must stay stale")

	v2Update, err := a.RemoteUpdate(ctx, publication.RemoteUpdateRequest{
		OpID: "o2", Worker: "w2", Lease: "l2", Epoch: 2, Version: "v2",
		ExpectedVersion: "v0", ExpectedGeneration: 2,
	})
	require.NoError(t, err)
	require.True(t, v2Update.Applied)
	env = mustEnvelope(t, h)
	assert.Equal(t, "v2", env.Control.RemoteTip)
	assert.Equal(t, uint64(3), env.Control.RemoteGeneration)

	lateAfterV2, err := a.RemoteUpdate(ctx, remoteUpdateV1("o1"))
	require.NoError(t, err)
	assert.False(t, lateAfterV2.Applied, "a late v1 push must never rewind v2")
	env = mustEnvelope(t, h)
	assert.Equal(t, "v2", env.Control.RemoteTip)

	oldEpochAck, err := a.ReceiveAck(ctx, publication.ReceiveAckRequest{Epoch: 1})
	require.NoError(t, err)
	assert.False(t, oldEpochAck.Confirmed)
	v2Ack, err := a.ReceiveAck(ctx, publication.ReceiveAckRequest{Epoch: 2})
	require.NoError(t, err)
	require.True(t, v2Ack.Confirmed)

	oldRelease, err := a.ReleaseMerge(ctx, publication.ReleaseRequest{Epoch: 1})
	require.NoError(t, err)
	assert.False(t, oldRelease.Released, "an old epoch may not release the new confirmation")
	release, err := a.ReleaseMerge(ctx, publication.ReleaseRequest{Epoch: 2})
	require.NoError(t, err)
	require.True(t, release.Released)
	deliveries := h.FallbackDeliveries()
	require.Len(t, deliveries, 1)
	assert.Equal(t, "v2", deliveries[0].CorrelationID)

	state, err := a.GetPublicationState(ctx, publication.PublicationGetStateRequest{})
	require.NoError(t, err)
	assert.Equal(t, "v2", state.ConfirmedVersion)
	assert.Equal(t, "v2", state.RemoteTip)
	assert.Equal(t, uint64(3), state.RemoteGeneration)
}

func TestPublicationActor_ReconfirmAfterRepointRestoresStableProjection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	fx := &fakeEffects{sm: h.StateManager(), outcome: publication.PushIssued}
	a := newHarnessActor(t, h, fx)

	admitV1(t, ctx, a)
	authorizeV1(t, ctx, a, "o1", 0)
	_, err := a.RemoteUpdate(ctx, remoteUpdateV1("o1"))
	require.NoError(t, err)
	_, err = a.ReceiveAck(ctx, publication.ReceiveAckRequest{Epoch: 1})
	require.NoError(t, err)

	_, err = a.RemoteRepoint(ctx, publication.RemoteRepointRequest{Version: "v0"})
	require.NoError(t, err)
	_, err = a.ObserveRemote(ctx, publication.ObserveRemoteRequest{Epoch: 1, Tip: "v0", Generation: 2, Readable: true})
	require.NoError(t, err)
	_, err = a.Reconcile(ctx, publication.ReconcileRequest{Epoch: 1})
	require.NoError(t, err)

	admitted, err := a.AdmitCandidate(ctx, publication.AdmitCandidateRequest{
		Node: "n1", Worker: "w2", Lease: "l2", Epoch: 2, Version: "v2",
	})
	require.NoError(t, err)
	require.True(t, admitted.Accepted)
	authorized, err := a.AuthorizePublish(ctx, publication.AuthorizePublishRequest{
		OpID: "o2", Worker: "w2", Lease: "l2", Epoch: 2, Version: "v2",
		ExpectedVersion: "v0", ExpectedGeneration: 2,
	})
	require.NoError(t, err)
	require.True(t, authorized.Authorized)
	_, err = a.RemoteUpdate(ctx, publication.RemoteUpdateRequest{
		OpID: "o2", Worker: "w2", Lease: "l2", Epoch: 2, Version: "v2",
		ExpectedVersion: "v0", ExpectedGeneration: 2,
	})
	require.NoError(t, err)
	_, err = a.ReceiveAck(ctx, publication.ReceiveAckRequest{Epoch: 2})
	require.NoError(t, err)

	state, err := a.GetPublicationState(ctx, publication.PublicationGetStateRequest{})
	require.NoError(t, err)
	assert.Equal(t, "v2", state.ConfirmedVersion)
	assert.True(t, state.RemoteStable, "a fresh confirmation proves the branch is stable again")
}

func TestPublicationActor_RestartDuringIssuedForcesReconcile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	fx := &fakeEffects{sm: h.StateManager(), outcome: publication.PushIssued}
	a := newHarnessActor(t, h, fx)

	admitV1(t, ctx, a)
	authorizeV1(t, ctx, a, "o1", 0)
	require.Len(t, fx.snapshot(), 1)
	env := mustEnvelope(t, h)
	require.Equal(t, "ISSUED", env.Control.Phase)

	_, err := a.Restart(ctx, publication.RestartRequest{})
	require.NoError(t, err)
	env = mustEnvelope(t, h)
	assert.Equal(t, "UNKNOWN", env.Control.Phase)
	assert.True(t, env.Control.NeedReconcile)
	assert.Equal(t, "o1", env.Control.OpID, "the durable operation survives the restart")
	assert.Equal(t, "v1", env.Control.TargetVersion)
	assert.Equal(t, "v0", env.Control.ExpectedOldVersion)
	registered := h.ReminderScheduler().RegisteredFor(publication.ActorType, "n1")
	assert.Contains(t, registered, "publication-reconcile-retry", "restart must arm reconciliation")
	assert.NotContains(t, registered, "publication-ack-watchdog", "an unconfirmed update must not arm the ack watchdog")

	_, err = a.IssuePush(ctx, publication.IssuePushRequest{})
	require.Error(t, err, "a restarted unknown outcome must not re-issue the push")
	assert.Len(t, fx.snapshot(), 1, "no second Git write may be issued before reconciliation")

	// A new actor instance shares only the durable store, modelling a control-plane
	// restart that dropped every in-memory field.
	restarted := newHarnessActor(t, h, fx)
	state, err := restarted.GetPublicationState(ctx, publication.PublicationGetStateRequest{})
	require.NoError(t, err)
	assert.Equal(t, "o1", state.OpID)
	assert.Equal(t, "v1", state.TargetVersion)
	assert.Equal(t, "v0", state.ExpectedOldVersion)
	assert.True(t, state.NeedReconcile)

	observed, err := restarted.ObserveRemote(ctx, publication.ObserveRemoteRequest{Epoch: 1, Tip: "v1", Generation: 1, Readable: true})
	require.NoError(t, err)
	require.True(t, observed.Observed)
	reconciled, err := restarted.Reconcile(ctx, publication.ReconcileRequest{Epoch: 1})
	require.NoError(t, err)
	require.True(t, reconciled.Reconciled)
	ack, err := restarted.ReceiveAck(ctx, publication.ReceiveAckRequest{Epoch: 1})
	require.NoError(t, err)
	require.True(t, ack.Confirmed)
	assert.Len(t, fx.snapshot(), 1)
}
