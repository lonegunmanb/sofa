package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/gen/publication/domain"
)

func admittedV1(t *testing.T) domain.State {
	t.Helper()
	state, outcome := domain.NewState().Admit(domain.AdmitRequest{
		Node: "n1", Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
	}, domain.PhaseIDLE, false)
	require.Equal(t, domain.AdmitAccepted, outcome)
	return state
}

func authorizedV1(t *testing.T) domain.State {
	t.Helper()
	state, outcome := admittedV1(t).Authorize(domain.AuthorizeRequest{
		OpID: "o1", Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
		ExpectedVersion: "v0", ExpectedGeneration: 0,
	}, domain.PhaseIDLE, false)
	require.Equal(t, domain.AuthorizeGranted, outcome)
	return state
}

func remoteV1(t *testing.T) domain.State {
	t.Helper()
	state, outcome := authorizedV1(t).ApplyRemoteUpdate(domain.RemoteUpdate{
		OpID: "o1", Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
		ExpectedVersion: "v0", ExpectedGeneration: 0,
	}, domain.PhaseIssued, false)
	require.Equal(t, domain.RemoteUpdateApplied, outcome)
	return state
}

func confirmedV1(t *testing.T) domain.State {
	t.Helper()
	state, outcome := remoteV1(t).Confirm(domain.AckRequest{Epoch: 1}, domain.PhaseRemote, false)
	require.Equal(t, domain.AckConfirmed, outcome)
	return state
}

func TestState_AdmitBindsVersionToEpochWorkerLease(t *testing.T) {
	t.Parallel()

	state, outcome := domain.NewState().Admit(domain.AdmitRequest{
		Node: "n1", Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
	}, domain.PhaseIDLE, false)
	require.Equal(t, domain.AdmitAccepted, outcome)
	assert.Equal(t, "v1", state.CandidateVersion)
	assert.Equal(t, uint64(1), state.Epoch)

	state, outcome = state.Admit(domain.AdmitRequest{
		Node: "n1", Worker: "w2", Lease: "l2", Epoch: 1, Version: "v1",
	}, domain.PhaseIDLE, false)
	assert.Equal(t, domain.AdmitRejected, outcome, "a candidate may not switch worker under the same version")

	_, outcome = domain.NewState().Admit(domain.AdmitRequest{
		Node: "n1", Worker: "w2", Lease: "l2", Epoch: 2, Version: "v1",
	}, domain.PhaseIDLE, false)
	assert.Equal(t, domain.AdmitRejected, outcome, "v1 is bound to epoch 1")
}

func TestState_AdmitRejectsWhileUnknownAndAllowsDuplicate(t *testing.T) {
	t.Parallel()

	state := admittedV1(t)
	_, outcome := state.Admit(domain.AdmitRequest{
		Node: "n1", Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
	}, domain.PhaseIDLE, false)
	assert.Equal(t, domain.AdmitDuplicate, outcome)

	_, outcome = state.Admit(domain.AdmitRequest{
		Node: "n1", Worker: "w2", Lease: "l2", Epoch: 2, Version: "v2",
	}, domain.PhaseUnknown, true)
	assert.Equal(t, domain.AdmitRejected, outcome, "no new candidate may be admitted while reconciliation is owed")
}

func TestState_AuthorizePersistsCASAndRejectsVersionReuse(t *testing.T) {
	t.Parallel()

	state, outcome := admittedV1(t).Authorize(domain.AuthorizeRequest{
		OpID: "o1", Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
		ExpectedVersion: "v0", ExpectedGeneration: 0,
	}, domain.PhaseIDLE, false)
	require.Equal(t, domain.AuthorizeGranted, outcome)
	assert.Equal(t, "o1", state.OpID)
	assert.Equal(t, "v1", state.TargetVersion)
	assert.Equal(t, "v0", state.ExpectedOldVersion)
	assert.Equal(t, uint64(0), state.ExpectedGeneration)

	_, outcome = admittedV1(t).Authorize(domain.AuthorizeRequest{
		OpID: "o1", Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
		ExpectedVersion: "v0", ExpectedGeneration: 1,
	}, domain.PhaseIDLE, false)
	assert.Equal(t, domain.AuthorizeRejected, outcome, "a stale expected generation must not authorize a CAS")

	confirmed := confirmedV1(t)
	_, outcome = confirmed.Authorize(domain.AuthorizeRequest{
		OpID: "o2", Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
		ExpectedVersion: "v1", ExpectedGeneration: 1,
	}, domain.PhaseConfirmed, false)
	assert.Equal(t, domain.AuthorizeRejected, outcome, "reusing an already confirmed version must be rejected")
}

func TestState_RemoteUpdateCASAndStaleIdentity(t *testing.T) {
	t.Parallel()

	state := authorizedV1(t)
	next, outcome := state.ApplyRemoteUpdate(domain.RemoteUpdate{
		OpID: "o1", Worker: "w2", Lease: "l2", Epoch: 1, Version: "v1",
		ExpectedVersion: "v0", ExpectedGeneration: 0,
	}, domain.PhaseIssued, false)
	assert.Equal(t, domain.RemoteUpdateStale, outcome, "a different worker/lease is a stale identity")
	assert.Equal(t, state, next)

	next, outcome = state.ApplyRemoteUpdate(domain.RemoteUpdate{
		OpID: "o1", Worker: "w1", Lease: "l1", Epoch: 2, Version: "v1",
		ExpectedVersion: "v0", ExpectedGeneration: 0,
	}, domain.PhaseIssued, false)
	assert.Equal(t, domain.RemoteUpdateStale, outcome, "a late old-epoch identity is stale")
	assert.Equal(t, state, next)

	next, outcome = state.ApplyRemoteUpdate(domain.RemoteUpdate{
		OpID: "o1", Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
		ExpectedVersion: "v0", ExpectedGeneration: 0,
	}, domain.PhaseIssued, false)
	require.Equal(t, domain.RemoteUpdateApplied, outcome)
	assert.Equal(t, "v1", next.RemoteTip)
	assert.Equal(t, uint64(1), next.RemoteGeneration)
}

func TestState_RemoteUpdateRejectsABAVersionReuse(t *testing.T) {
	t.Parallel()

	state := confirmedV1(t)
	repointed, repointOutcome := state.Repoint(domain.RepointRequest{Version: "v0"}, domain.PhaseConfirmed)
	require.Equal(t, domain.RepointApplied, repointOutcome)
	assert.Equal(t, "v0", repointed.RemoteTip, "the branch is re-pointed back to an older version")
	assert.Equal(t, uint64(2), repointed.RemoteGeneration)
	assert.False(t, repointed.RemoteStable)

	// The stale v1 write expects the old generation (0). The tip is already v0
	// again, so a tip-only CAS would wrongly accept it; the generation fence must
	// reject it.
	stale, staleOutcome := repointed.ApplyRemoteUpdate(domain.RemoteUpdate{
		OpID: "o1", Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
		ExpectedVersion: "v0", ExpectedGeneration: 0,
	}, domain.PhaseUnknown, true)
	assert.Equal(t, domain.RemoteUpdateStale, staleOutcome)
	assert.Equal(t, repointed, stale)
}

func TestState_ReconcileLandedAndAbsent(t *testing.T) {
	t.Parallel()

	unknown := authorizedV1(t)
	unknown, staleOutcome := unknown.ApplyRemoteUpdate(domain.RemoteUpdate{
		OpID: "o1", Worker: "w1", Lease: "l1", Epoch: 1, Version: "v1",
		ExpectedVersion: "v0", ExpectedGeneration: 0,
	}, domain.PhaseIssued, true)
	assert.Equal(t, domain.RemoteUpdateStale, staleOutcome)

	observed, observeOutcome := unknown.ObserveRemote(domain.ObserveRequest{
		Epoch: 1, Tip: "v1", Generation: 1, Readable: true,
	}, domain.PhaseUnknown, true)
	require.Equal(t, domain.ObserveAccepted, observeOutcome)
	landed, landedOutcome := observed.Reconcile(domain.ReconcileRequest{Epoch: 1}, domain.PhaseUnknown, true)
	require.Equal(t, domain.ReconcileLanded, landedOutcome)
	assert.Equal(t, "v1", landed.RemoteTip)
	assert.Equal(t, uint64(1), landed.RemoteGeneration)

	observed, observeOutcome = unknown.ObserveRemote(domain.ObserveRequest{
		Epoch: 1, Tip: "v0", Generation: 0, Readable: true,
	}, domain.PhaseUnknown, true)
	require.Equal(t, domain.ObserveAccepted, observeOutcome)
	absent, absentOutcome := observed.Reconcile(domain.ReconcileRequest{Epoch: 1}, domain.PhaseUnknown, true)
	require.Equal(t, domain.ReconcileAbsent, absentOutcome)
	assert.Equal(t, "v0", absent.RemoteTip)
	assert.Equal(t, "none", absent.OpID, "an absent write clears the operation so a fresh CAS can be authorized")
}

func TestState_ConfirmAndReleaseGates(t *testing.T) {
	t.Parallel()

	remote := remoteV1(t)
	_, rejectedAck := remote.Confirm(domain.AckRequest{Epoch: 1}, domain.PhaseIssued, false)
	assert.Equal(t, domain.AckRejected, rejectedAck, "confirmation requires the remote phase")

	confirmed, ackOutcome := remote.Confirm(domain.AckRequest{Epoch: 1}, domain.PhaseRemote, false)
	require.Equal(t, domain.AckConfirmed, ackOutcome)
	_, duplicateAck := confirmed.Confirm(domain.AckRequest{Epoch: 1}, domain.PhaseConfirmed, false)
	assert.Equal(t, domain.AckDuplicate, duplicateAck)

	_, blockedRelease := remote.ReleaseMerge(domain.ReleaseRequest{Epoch: 1}, domain.PhaseRemote)
	assert.Equal(t, domain.ReleaseBlocked, blockedRelease, "no Merge release before confirmation")

	released, mergeOutcome := confirmed.ReleaseMerge(domain.ReleaseRequest{Epoch: 1}, domain.PhaseConfirmed)
	require.Equal(t, domain.ReleaseReady, mergeOutcome)
	assert.True(t, released.MergeReleased)
	assert.Equal(t, "v1", released.ReleaseVersion)
	_, duplicateMerge := released.ReleaseMerge(domain.ReleaseRequest{Epoch: 1}, domain.PhaseConfirmed)
	assert.Equal(t, domain.ReleaseDuplicate, duplicateMerge)

	released, downstreamOutcome := released.ReleaseDownstream(domain.ReleaseRequest{Epoch: 1}, domain.PhaseConfirmed)
	require.Equal(t, domain.ReleaseReady, downstreamOutcome)
	assert.True(t, released.DownstreamReleased)
	assert.Equal(t, uint64(1), released.MergeReleaseCount)
	assert.Equal(t, uint64(1), released.DownstreamReleaseCount)
}

func TestState_ConfirmRestoresRemoteStability(t *testing.T) {
	t.Parallel()

	state := domain.State{
		Node: "n1", Worker: "w2", Lease: "l2", Epoch: 2, CandidateVersion: "v2",
		OpID: "o2", OpEpoch: 2, TargetVersion: "v2", ExpectedOldVersion: "v0", ExpectedGeneration: 1,
		RemoteTip: "v2", RemoteGeneration: 2, RemoteStable: false,
		ConfirmedVersion: "v1", ConfirmedEpoch: 1,
	}
	next, outcome := state.Confirm(domain.AckRequest{Epoch: 2}, domain.PhaseRemote, false)
	require.Equal(t, domain.AckConfirmed, outcome)
	assert.True(t, next.RemoteStable, "a fresh confirmation must clear the ABA instability flag")
}
