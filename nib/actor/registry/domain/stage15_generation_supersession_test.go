package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegistryDomain_ReleasedG6FenceRejectsG3FirstAdmission(t *testing.T) {
	t.Parallel()
	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "sofa")
	pol := Policy{}.Normalized()

	g6 := issue137Claim("taskA|g6|a0|c1", "run-15", "node.a", "sofa", now)
	verdict, resp, err := Claim(&st, pol, g6, now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict, "%+v", resp)
	releaseByLeaseID(t, &st, pol, resp.LeaseID, now.Add(time.Second))
	assert.Empty(t, st.Leases)
	assert.Empty(t, st.PendingQueue)
	assert.Equal(t, 0, st.Processes["w1"].ActiveSlots)

	g3 := issue137Claim("taskB|g3|a0|c1", "run-15", "node.a", "sofa", now.Add(2*time.Second))
	verdict, resp, err = Claim(&st, pol, g3, now.Add(2*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict, "%+v", resp)
	assert.True(t, resp.Superseded,
		"a released newer-generation issuance fence must still retire an unseen older generation")
	assert.Contains(t, st.ClosedClaims, g3.LeaseKey,
		"the rejected older generation must be tombstoned")
	assert.Empty(t, st.PendingQueue)
	assert.Nil(t, st.ActiveDrain)
	assert.Empty(t, st.Leases)
	assert.Equal(t, 0, st.Processes["w1"].ActiveSlots,
		"the older generation must not occupy the freed worker")

	verdict, resp, err = Claim(&st, pol, g3, now.Add(3*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict, "%+v", resp)
	assert.True(t, resp.Superseded)

	other := issue137Claim("taskC|g1|a0|c1", "run-other", "node.b", "sofa", now.Add(4*time.Second))
	verdict, resp, err = Claim(&st, pol, other, now.Add(4*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimGranted, verdict, "%+v", resp)
	assert.True(t, resp.Granted, "the freed worker must remain usable by unrelated work")
}

func TestRegistryDomain_SameGenerationRetryDoesNotReportSuperseded(t *testing.T) {
	t.Parallel()
	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "sofa")
	pol := Policy{}.Normalized()
	warmup := fillRegistrySlots(t, &st, pol, now, 1)

	g6a1 := issue137Claim("taskA|g6|a1|c1", "run-15", "node.a", "sofa", now)
	verdict, resp, err := Claim(&st, pol, g6a1, now)
	require.NoError(t, err)
	require.Equal(t, ClaimQueued, verdict, "%+v", resp)

	g6a2 := issue137Claim("taskA|g6|a2|c1", "run-15", "node.a", "sofa", now.Add(time.Second))
	verdict, resp, err = Claim(&st, pol, g6a2, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, ClaimQueued, verdict, "%+v", resp)

	releaseByLeaseID(t, &st, pol, warmup[0], now.Add(2*time.Second))
	verdict, resp, err = Claim(&st, pol, g6a2, now.Add(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict, "%+v", resp)

	verdict, resp, err = Claim(&st, pol, g6a1, now.Add(3*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict, "%+v", resp)
	assert.False(t, resp.Superseded,
		"a same-generation attempt retry must not retire the tracked task generation")
}

func TestRegistryDomain_SameGenerationLowerAttemptFirstAdmissionIsNotSuperseded(t *testing.T) {
	t.Parallel()
	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "sofa")
	pol := Policy{}.Normalized()

	active := issue137Claim("taskA|g6|a2|c1", "run-15", "node.a", "sofa", now)
	verdict, resp, err := Claim(&st, pol, active, now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict, "%+v", resp)

	lower := issue137Claim("taskA|g6|a1|c1", "run-15", "node.a", "sofa", now.Add(time.Second))
	verdict, resp, err = Claim(&st, pol, lower, now.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict, "%+v", resp)
	assert.False(t, resp.Superseded,
		"a same-generation lower-attempt retry must be rejected without retiring the tracked task generation")
	assert.Contains(t, st.ClosedClaims, lower.LeaseKey)
	assert.Len(t, st.Leases, 1, "the active same-generation lease must be preserved")
}

func TestRegistryDomain_ReleasedFenceDoesNotSupersedeSiblingOwnerScope(t *testing.T) {
	t.Parallel()
	now := testClock()
	pol := Policy{}.Normalized()

	for _, tc := range []struct {
		name      string
		namespace string
		kind      string
	}{
		{name: "different_namespace", namespace: "team-b", kind: "sofa.node"},
		{name: "different_kind", namespace: "team-a", kind: "custom.node"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := NewState()
			registerTestWorker(t, &st, now, "w1", 1, "sofa")

			ownerA := issue137Claim("taskA|g6|a0|c1", "run-shared", "node.shared", "sofa", now)
			ownerA.OwnerNamespace = "team-a"
			ownerA.OwnerKind = "sofa.node"
			verdict, resp, err := Claim(&st, pol, ownerA, now)
			require.NoError(t, err)
			require.Equal(t, ClaimGranted, verdict, "%+v", resp)
			require.Equal(t, "team-a", resp.OwnerNamespace)
			require.Equal(t, "sofa.node", resp.OwnerKind)
			releaseByLeaseID(t, &st, pol, resp.LeaseID, now.Add(time.Second))
			assert.Empty(t, st.Leases)

			ownerB := issue137Claim("taskB|g3|a0|c1", "run-shared", "node.shared", "sofa", now.Add(2*time.Second))
			ownerB.OwnerNamespace = tc.namespace
			ownerB.OwnerKind = tc.kind
			verdict, resp, err = Claim(&st, pol, ownerB, now.Add(2*time.Second))
			require.NoError(t, err)
			assert.Equal(t, ClaimGranted, verdict, "%+v", resp)
			assert.True(t, resp.Granted,
				"a retained released fence from a different owner identity must not retire this owner")
			assert.False(t, resp.Superseded)
			assert.Equal(t, tc.namespace, resp.OwnerNamespace)
			assert.Equal(t, tc.kind, resp.OwnerKind)
			assert.NotContains(t, st.ClosedClaims, ownerB.LeaseKey)
			assert.Contains(t, st.ClaimIssuances, ownerA.LeaseKey)
		})
	}
}
