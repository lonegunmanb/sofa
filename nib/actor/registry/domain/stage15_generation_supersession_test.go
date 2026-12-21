package domain

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/model"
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

func stage15TypedOwnerClaim(owner model.OwnerRef, generation uint64, issuedAt time.Time) *regtypes.ClaimSlotReq {
	taskID := model.TaskID(owner, generation)
	req := testClaim(fmt.Sprintf("%s|g%d|a0|c1", taskID, generation), "sofa", issuedAt)
	req.OwnerActorID = taskID
	req.OwnerNamespace = owner.Namespace
	req.OwnerKind = owner.Kind
	req.RunID = owner.ID
	req.NodeAddr = owner.SubID
	return req
}

func TestRegistryDomain_TypedOwnerWithoutSubIDRetainsGenerationFence(t *testing.T) {
	t.Parallel()
	owner := model.OwnerRef{Namespace: "nib", Kind: "demo", ID: "obj-1"}
	require.NoError(t, owner.Validate())

	typedKey := OwnerScopeKeyFor(owner.Namespace, owner.Kind, owner.ID, owner.SubID)
	require.NotEqual(t, "", typedKey,
		"a complete typed owner with optional empty SubID must have an owner control key")
	require.NotEqual(t, typedKey,
		OwnerScopeKeyFor(owner.Namespace, owner.Kind, owner.ID, "node.a"))

	t.Run("released successor rejects delayed first admission", func(t *testing.T) {
		t.Parallel()
		now := testClock()
		st := NewState()
		registerTestWorker(t, &st, now, "w1", 1, "sofa")
		pol := Policy{}.Normalized()

		g6 := stage15TypedOwnerClaim(owner, 6, now)
		verdict, resp, err := Claim(&st, pol, g6, now)
		require.NoError(t, err)
		require.Equal(t, ClaimGranted, verdict, "%+v", resp)
		releaseByLeaseID(t, &st, pol, resp.LeaseID, now.Add(time.Second))
		assert.Empty(t, st.Leases)

		g3 := stage15TypedOwnerClaim(owner, 3, now.Add(2*time.Second))
		verdict, resp, err = Claim(&st, pol, g3, now.Add(2*time.Second))
		require.NoError(t, err)
		assert.Equal(t, ClaimRejected, verdict, "%+v", resp)
		assert.True(t, resp.Superseded,
			"the released successor fence must reject the older generation even without SubID")
		assert.Contains(t, st.ClosedClaims, g3.LeaseKey)
		assert.Empty(t, st.Leases)
		assert.Equal(t, 0, st.Processes["w1"].ActiveSlots)

		other := stage15TypedOwnerClaim(model.OwnerRef{
			Namespace: owner.Namespace, Kind: owner.Kind, ID: "obj-2",
		}, 3, now.Add(3*time.Second))
		verdict, resp, err = Claim(&st, pol, other, now.Add(3*time.Second))
		require.NoError(t, err)
		assert.Equal(t, ClaimGranted, verdict, "%+v", resp)
		assert.True(t, resp.Granted, "unrelated owner without SubID must still be admitted")
	})

	t.Run("active successor rejects lower generation with spare capacity", func(t *testing.T) {
		t.Parallel()
		now := testClock()
		st := NewState()
		registerTestWorker(t, &st, now, "w1", 2, "sofa")
		pol := Policy{}.Normalized()

		g6 := stage15TypedOwnerClaim(owner, 6, now)
		verdict, resp, err := Claim(&st, pol, g6, now)
		require.NoError(t, err)
		require.Equal(t, ClaimGranted, verdict, "%+v", resp)

		g3 := stage15TypedOwnerClaim(owner, 3, now.Add(time.Second))
		verdict, resp, err = Claim(&st, pol, g3, now.Add(time.Second))
		require.NoError(t, err)
		assert.Equal(t, ClaimRejected, verdict, "%+v", resp)
		assert.True(t, resp.Superseded)
		assert.Contains(t, st.ClosedClaims, g3.LeaseKey)
		assert.Len(t, st.Leases, 1)
		assert.Equal(t, 1, st.Processes["w1"].ActiveSlots)
	})

	t.Run("queued older generation is evicted by successor", func(t *testing.T) {
		t.Parallel()
		now := testClock()
		st := NewState()
		registerTestWorker(t, &st, now, "w1", 1, "sofa")
		pol := Policy{}.Normalized()
		warmup := stage15TypedOwnerClaim(model.OwnerRef{
			Namespace: "warmup", Kind: "sofa.node", ID: "warm",
		}, 1, now)
		verdict, resp, err := Claim(&st, pol, warmup, now)
		require.NoError(t, err)
		require.Equal(t, ClaimGranted, verdict, "%+v", resp)

		g3 := stage15TypedOwnerClaim(owner, 3, now.Add(time.Second))
		verdict, resp, err = Claim(&st, pol, g3, now.Add(time.Second))
		require.NoError(t, err)
		require.Equal(t, ClaimQueued, verdict, "%+v", resp)

		g6 := stage15TypedOwnerClaim(owner, 6, now.Add(2*time.Second))
		verdict, resp, err = Claim(&st, pol, g6, now.Add(2*time.Second))
		require.NoError(t, err)
		require.Equal(t, ClaimQueued, verdict, "%+v", resp)
		require.Len(t, st.PendingQueue, 1)
		assert.Equal(t, g6.LeaseKey, st.PendingQueue[0].LeaseKey)
		assert.Contains(t, st.ClosedClaims, g3.LeaseKey,
			"the queued older generation must be tombstoned by supersession")
	})
}

func TestRegistryDomain_DistinctWhitespaceOwnerIdentitiesDoNotCollide(t *testing.T) {
	t.Parallel()
	base := model.OwnerRef{Namespace: "team-a", Kind: "sofa.node", ID: "obj-1", SubID: "node.a"}
	variants := []struct {
		name      string
		successor model.OwnerRef
		delayed   model.OwnerRef
	}{
		{
			name:      "padded successor versus plain delayed owner",
			successor: model.OwnerRef{Namespace: base.Namespace, Kind: base.Kind, ID: " obj-1 ", SubID: base.SubID},
			delayed:   base,
		},
		{
			name:      "plain successor versus padded delayed owner",
			successor: base,
			delayed:   model.OwnerRef{Namespace: base.Namespace, Kind: base.Kind, ID: " obj-1 ", SubID: base.SubID},
		},
	}
	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.NoError(t, tc.successor.Validate())
			require.NoError(t, tc.delayed.Validate())
			require.Equal(t, strings.TrimSpace(tc.successor.ID), strings.TrimSpace(tc.delayed.ID))
			require.NotEqual(t, model.TaskID(tc.successor, 3), model.TaskID(tc.delayed, 3))

			successorKey := OwnerScopeKeyFor(tc.successor.Namespace, tc.successor.Kind, tc.successor.ID, tc.successor.SubID)
			delayedKey := OwnerScopeKeyFor(tc.delayed.Namespace, tc.delayed.Kind, tc.delayed.ID, tc.delayed.SubID)
			require.NotEqual(t, successorKey, delayedKey,
				"exact submitted OwnerRef fields must stay distinct in owner control keys")

			now := testClock()
			st := NewState()
			registerTestWorker(t, &st, now, "w1", 1, "sofa")
			pol := Policy{}.Normalized()

			g6 := stage15TypedOwnerClaim(tc.successor, 6, now)
			verdict, resp, err := Claim(&st, pol, g6, now)
			require.NoError(t, err)
			require.Equal(t, ClaimGranted, verdict, "%+v", resp)
			releaseByLeaseID(t, &st, pol, resp.LeaseID, now.Add(time.Second))

			g3 := stage15TypedOwnerClaim(tc.delayed, 3, now.Add(2*time.Second))
			verdict, resp, err = Claim(&st, pol, g3, now.Add(2*time.Second))
			require.NoError(t, err)
			assert.Equal(t, ClaimGranted, verdict, "%+v", resp)
			assert.True(t, resp.Granted,
				"trimming owner fields must not let one accepted owner supersede a distinct owner")
			assert.False(t, resp.Superseded)
			assert.Equal(t, tc.delayed.Namespace, resp.OwnerNamespace)
			assert.Equal(t, tc.delayed.Kind, resp.OwnerKind)
			assert.NotContains(t, st.ClosedClaims, g3.LeaseKey)
		})
	}
}

func TestRegistryDomain_LegacyPersistedActiveLeaseBlocksScopedLowerGeneration(t *testing.T) {
	t.Parallel()
	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 2, "sofa")
	pol := Policy{}.Normalized()

	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-legacy", SubID: "node.a"}
	legacyG6 := stage15TypedOwnerClaim(owner, 6, now)
	legacyG6.OwnerNamespace = ""
	legacyG6.OwnerKind = ""
	verdict, resp, err := Claim(&st, pol, legacyG6, now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict, "%+v", resp)
	require.Len(t, st.Leases, 1)
	for _, lease := range st.Leases {
		require.Empty(t, lease.OwnerNamespace, "fixture must persist a pre-upgrade legacy active lease")
		require.Empty(t, lease.OwnerKind, "fixture must persist a pre-upgrade legacy active lease")
	}

	scopedG3 := stage15TypedOwnerClaim(owner, 3, now.Add(2*time.Second))
	verdict, resp, err = Claim(&st, pol, scopedG3, now.Add(2*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict, "%+v", resp)
	assert.True(t, resp.Superseded,
		"the legacy active lease must still supersede the scoped lower generation via its authoritative task identity")
	assert.Contains(t, st.ClosedClaims, scopedG3.LeaseKey)
	assert.Len(t, st.Leases, 1, "the legacy active lease must stay intact")
	assert.Equal(t, 1, st.Processes["w1"].ActiveSlots,
		"the lower generation must not take the spare slot")

	sibling := model.OwnerRef{Namespace: "tenant-b", Kind: "sofa.node", ID: owner.ID, SubID: owner.SubID}
	siblingG3 := stage15TypedOwnerClaim(sibling, 3, now.Add(3*time.Second))
	verdict, resp, err = Claim(&st, pol, siblingG3, now.Add(3*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimGranted, verdict, "%+v", resp)
	assert.True(t, resp.Granted,
		"a differently typed owner sharing RunID/NodeAddr must not be blocked by legacy recovery")
}
