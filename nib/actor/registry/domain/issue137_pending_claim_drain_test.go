package domain

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
)

func fillRegistrySlots(t *testing.T, st *State, pol Policy, now time.Time, n int) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		req := testClaim(fmt.Sprintf("warmup-%d|g1|a0|c1", i), "sofa", now)
		req.RunID = fmt.Sprintf("run-warmup-%d", i)
		req.NodeAddr = fmt.Sprintf("node-warmup-%d", i)
		verdict, resp, err := Claim(st, pol, req, now)
		require.NoError(t, err)
		require.Equal(t, ClaimGranted, verdict, "%+v", resp)
		ids = append(ids, resp.LeaseID)
	}
	return ids
}

func issue137Claim(key, runID, nodeAddr, executor string, now time.Time) *regtypes.ClaimSlotReq {
	req := testClaim(key, executor, now)
	req.RunID = runID
	req.NodeAddr = nodeAddr
	return req
}

func releaseByLeaseID(t *testing.T, st *State, pol Policy, leaseID string, now time.Time) {
	t.Helper()
	verdict, resp, err := Release(st, pol, &regtypes.ReleaseSlotReq{LeaseID: leaseID}, now)
	require.NoError(t, err)
	require.Equal(t, ReleaseFreed, verdict, "%+v", resp)
	require.True(t, resp.Released)
}

func releaseByLeaseKey(t *testing.T, st *State, pol Policy, key string, now time.Time) (Verdict, *regtypes.ReleaseSlotResp) {
	t.Helper()
	verdict, resp, err := Release(st, pol, &regtypes.ReleaseSlotReq{LeaseKey: key}, now)
	require.NoError(t, err)
	require.NotNil(t, resp)
	return verdict, resp
}

func assertAllFourSlotsUsable(t *testing.T, st *State, pol Policy, now time.Time, warmupIDs []string) {
	t.Helper()
	for _, id := range warmupIDs {
		releaseByLeaseID(t, st, pol, id, now)
	}
	for _, name := range []string{"s023", "issue_136", "s024"} {
		req := issue137Claim(name+"|g1|a0|c1", "run-"+name, "node."+name, "sofa", now)
		verdict, resp, err := Claim(st, pol, req, now)
		require.NoError(t, err)
		require.Equal(t, ClaimGranted, verdict, "%s must get a free slot: %+v", name, resp)
		require.True(t, resp.Granted)
	}
	assert.Equal(t, 4, st.Processes["w1"].ActiveSlots, "all four worker slots must be usable")
	assert.Nil(t, st.ActiveDrain, "no stale drain reservation may remain")
}

func TestIssue137PausedQueuedClaimReleaseThenResumeGetsSlot(t *testing.T) {
	t.Parallel()
	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 4, "sofa")
	pol := Policy{}.Normalized()
	warmup := fillRegistrySlots(t, &st, pol, now, 4)

	g3 := issue137Claim("s025|g3|a0|c1", "run-137", "node.s025", "sofa", now)
	verdict, resp, err := Claim(&st, pol, g3, now)
	require.NoError(t, err)
	require.Equal(t, ClaimQueued, verdict, "%+v", resp)
	require.True(t, resp.Pending)
	require.NotNil(t, st.ActiveDrain)
	require.Equal(t, g3.LeaseKey, st.ActiveDrain.LeaseKey)

	// Pause releases the queued pending claim while no lease was ever granted.
	releaseVerdict, releaseResp := releaseByLeaseKey(t, &st, pol, g3.LeaseKey, now.Add(time.Second))
	assert.Equal(t, ReleaseReservation, releaseVerdict)
	assert.True(t, releaseResp.Released)
	assert.Nil(t, st.ActiveDrain, "pause must clear the drain reservation owned by the pending claim")
	assert.Contains(t, st.ClosedClaims, g3.LeaseKey)
	assert.False(t, pendingClaimExists(&st, g3.LeaseKey))

	// Resume under a newer generation after one slot frees up.
	releaseByLeaseID(t, &st, pol, warmup[0], now.Add(2*time.Second))
	g4 := issue137Claim("s025|g4|a0|c1", "run-137", "node.s025", "sofa", now.Add(2*time.Second))
	verdict, resp, err = Claim(&st, pol, g4, now.Add(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict, "%+v", resp)
	require.True(t, resp.Granted)
	assert.Nil(t, st.ActiveDrain)
	assert.Empty(t, st.PendingQueue)

	assertAllFourSlotsUsable(t, &st, pol, now.Add(3*time.Second), warmup[1:])
}

func TestIssue137NewGenerationSupersedesQueuedPendingClaimAndClearsDrain(t *testing.T) {
	t.Parallel()
	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 4, "sofa")
	pol := Policy{}.Normalized()
	warmup := fillRegistrySlots(t, &st, pol, now, 4)

	g3 := issue137Claim("s025|g3|a0|c1", "run-137", "node.s025", "sofa", now)
	verdict, resp, err := Claim(&st, pol, g3, now)
	require.NoError(t, err)
	require.Equal(t, ClaimQueued, verdict, "%+v", resp)
	require.NotNil(t, st.ActiveDrain)
	require.Equal(t, g3.LeaseKey, st.ActiveDrain.LeaseKey)

	// The paused generation g3 never released its claim; resuming as g4 must
	// evict it even though g3 was the head-of-line drain holder.
	releaseByLeaseID(t, &st, pol, warmup[0], now.Add(time.Second))
	g4 := issue137Claim("s025|g4|a0|c1", "run-137", "node.s025", "sofa", now.Add(time.Second))
	verdict, resp, err = Claim(&st, pol, g4, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict, "%+v", resp)
	require.True(t, resp.Granted)
	assert.Nil(t, st.ActiveDrain, "superseding the drain holder must clear the stale reservation")
	assert.Contains(t, st.ClosedClaims, g3.LeaseKey, "the superseded g3 claim must be tombstoned")
	assert.False(t, pendingClaimExists(&st, g3.LeaseKey))
	assert.Empty(t, st.PendingQueue)

	// A late replay of the superseded generation must stay rejected and must
	// never recreate a pending claim or drain reservation.
	verdict, resp, err = Claim(&st, pol, g3, now.Add(2*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict, "%+v", resp)
	assert.True(t, resp.Superseded, "a late replay of a superseded generation must carry the authoritative owner-level verdict")
	assert.Nil(t, st.ActiveDrain)

	assertAllFourSlotsUsable(t, &st, pol, now.Add(3*time.Second), warmup[1:])
}

func TestIssue137PendingClaimDrain_Adversarial(t *testing.T) {
	t.Parallel()
	now := testClock()
	pol := Policy{}.Normalized()

	t.Run("stale older generation cannot displace newer queued drain", func(t *testing.T) {
		t.Parallel()
		st := NewState()
		registerTestWorker(t, &st, now, "w1", 1, "sofa")
		require.Equal(t, ClaimGranted, mustClaimVerdict(t, &st, pol, issue137Claim("warm|g1|a0|c1", "warm", "warm", "sofa", now), now))

		g4 := issue137Claim("s025|g4|a0|c1", "run-137", "node.s025", "sofa", now)
		require.Equal(t, ClaimQueued, mustClaimVerdict(t, &st, pol, g4, now))
		require.NotNil(t, st.ActiveDrain)

		g3 := issue137Claim("s025|g3|a0|c1", "run-137", "node.s025", "sofa", now)
		verdict, _, err := Claim(&st, pol, g3, now)
		require.NoError(t, err)
		assert.Equal(t, ClaimRejected, verdict, "the older generation must be rejected by the newer pending claim")
		require.Len(t, st.PendingQueue, 1)
		assert.Equal(t, g4.LeaseKey, st.PendingQueue[0].LeaseKey)
		require.NotNil(t, st.ActiveDrain)
		assert.Equal(t, g4.LeaseKey, st.ActiveDrain.LeaseKey)
	})

	t.Run("releasing a non-holder pending claim keeps the active drain", func(t *testing.T) {
		t.Parallel()
		st := NewState()
		registerTestWorker(t, &st, now, "w1", 1, "sofa")
		require.Equal(t, ClaimGranted, mustClaimVerdict(t, &st, pol, issue137Claim("warm|g1|a0|c1", "warm", "warm", "sofa", now), now))

		head := issue137Claim("s025|g3|a0|c1", "run-137", "node.s025", "sofa", now)
		require.Equal(t, ClaimQueued, mustClaimVerdict(t, &st, pol, head, now))
		other := issue137Claim("s026|g1|a0|c1", "run-other", "node.other", "sofa", now)
		require.Equal(t, ClaimQueued, mustClaimVerdict(t, &st, pol, other, now))
		require.Equal(t, head.LeaseKey, st.ActiveDrain.LeaseKey)

		verdict, resp := releaseByLeaseKey(t, &st, pol, other.LeaseKey, now.Add(time.Second))
		assert.Equal(t, ReleaseReservation, verdict)
		assert.True(t, resp.Released)
		require.NotNil(t, st.ActiveDrain, "releasing a non-holder must not clear the head claim's drain")
		assert.Equal(t, head.LeaseKey, st.ActiveDrain.LeaseKey)
		assert.False(t, pendingClaimExists(&st, other.LeaseKey))
	})

	t.Run("releasing the drain holder hands the reservation to the next eligible claim", func(t *testing.T) {
		t.Parallel()
		st := NewState()
		registerTestWorker(t, &st, now, "w1", 1, "sofa")
		require.Equal(t, ClaimGranted, mustClaimVerdict(t, &st, pol, issue137Claim("warm|g1|a0|c1", "warm", "warm", "sofa", now), now))

		head := issue137Claim("s025|g3|a0|c1", "run-137", "node.s025", "sofa", now)
		require.Equal(t, ClaimQueued, mustClaimVerdict(t, &st, pol, head, now))
		other := issue137Claim("s026|g1|a0|c1", "run-other", "node.other", "sofa", now)
		require.Equal(t, ClaimQueued, mustClaimVerdict(t, &st, pol, other, now))

		verdict, _ := releaseByLeaseKey(t, &st, pol, head.LeaseKey, now.Add(time.Second))
		assert.Equal(t, ReleaseReservation, verdict)
		require.NotNil(t, st.ActiveDrain)
		assert.Equal(t, other.LeaseKey, st.ActiveDrain.LeaseKey, "the next queued claim must receive the reservation")
		assert.False(t, pendingClaimExists(&st, head.LeaseKey))
	})

	t.Run("duplicate and unknown releases cannot clear a live claim or unrelated drain", func(t *testing.T) {
		t.Parallel()
		st := NewState()
		registerTestWorker(t, &st, now, "w1", 1, "sofa")
		granted := issue137Claim("live|g1|a0|c1", "run-live", "node.live", "sofa", now)
		require.Equal(t, ClaimGranted, mustClaimVerdict(t, &st, pol, granted, now))
		liveLeaseID := st.LeaseKeys[granted.LeaseKey]
		require.NotEmpty(t, liveLeaseID)

		holder := issue137Claim("holder|g1|a0|c1", "run-holder", "node.holder", "sofa", now.Add(time.Second))
		require.Equal(t, ClaimQueued, mustClaimVerdict(t, &st, pol, holder, now.Add(time.Second)))
		require.NotNil(t, st.ActiveDrain)
		require.Equal(t, holder.LeaseKey, st.ActiveDrain.LeaseKey)

		// A stale/unknown release by key must not clear the live claim or the drain.
		staleVerdict, staleResp := releaseByLeaseKey(t, &st, pol, "ghost|g1|a0|c1", now.Add(2*time.Second))
		assert.Equal(t, ReleaseClosed, staleVerdict)
		assert.False(t, staleResp.Released)
		require.NotNil(t, st.ActiveDrain)
		assert.Equal(t, holder.LeaseKey, st.ActiveDrain.LeaseKey)
		assert.True(t, pendingClaimExists(&st, holder.LeaseKey))

		// Duplicate release of the unknown key is idempotent and still harmless.
		dupVerdict, _ := releaseByLeaseKey(t, &st, pol, "ghost|g1|a0|c1", now.Add(3*time.Second))
		assert.Equal(t, ReleaseClosed, dupVerdict)
		require.NotNil(t, st.ActiveDrain)
		assert.Equal(t, holder.LeaseKey, st.ActiveDrain.LeaseKey)
		assert.Equal(t, liveLeaseID, st.LeaseKeys[granted.LeaseKey],
			"unknown releases must never disturb the live lease key")

		releaseByLeaseID(t, &st, pol, liveLeaseID, now.Add(4*time.Second))
		require.Equal(t, ClaimGranted,
			mustClaimVerdict(t, &st, pol, holder, now.Add(4*time.Second)),
			"the queued holder must still be grantable after unrelated stale releases")
		assert.Nil(t, st.ActiveDrain)
	})

	t.Run("superseded claim never renews or resurrects its drain", func(t *testing.T) {
		t.Parallel()
		st := NewState()
		registerTestWorker(t, &st, now, "w1", 1, "sofa")
		require.Equal(t, ClaimGranted, mustClaimVerdict(t, &st, pol, issue137Claim("warm|g1|a0|c1", "warm", "warm", "sofa", now), now))

		g3 := issue137Claim("s025|g3|a0|c1", "run-137", "node.s025", "sofa", now)
		require.Equal(t, ClaimQueued, mustClaimVerdict(t, &st, pol, g3, now))
		releaseByLeaseID(t, &st, pol, st.LeaseKeys["warm|g1|a0|c1"], now.Add(time.Second))
		g4 := issue137Claim("s025|g4|a0|c1", "run-137", "node.s025", "sofa", now.Add(time.Second))
		require.Equal(t, ClaimGranted, mustClaimVerdict(t, &st, pol, g4, now.Add(time.Second)))
		assert.Nil(t, st.ActiveDrain)

		// A replay of g3 after g4 is live must remain rejected and keep drain nil.
		verdict, _, err := Claim(&st, pol, g3, now.Add(2*time.Second))
		require.NoError(t, err)
		assert.Equal(t, ClaimRejected, verdict)
		assert.Nil(t, st.ActiveDrain)

		// Releasing g4 must not be confused with its superseded predecessor.
		releaseByLeaseID(t, &st, pol, st.LeaseKeys[g4.LeaseKey], now.Add(3*time.Second))
		assert.Contains(t, st.ClosedClaims, g4.LeaseKey)
	})
}

func TestIssue137ZombieDrainIsNotRenewedByUnrelatedTrafficAndExpires(t *testing.T) {
	t.Parallel()
	now := testClock()
	pol := Policy{}.Normalized()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "sofa")
	require.Equal(t, ClaimGranted, mustClaimVerdict(t, &st, pol, issue137Claim("warm|g1|a0|c1", "warm", "warm", "sofa", now), now))

	head := issue137Claim("s025|g3|a0|c1", "run-137", "node.s025", "sofa", now)
	require.Equal(t, ClaimQueued, mustClaimVerdict(t, &st, pol, head, now))
	require.NotNil(t, st.ActiveDrain)
	reservedAt := st.ActiveDrain.ReservedAt

	// A blocked newcomer must queue behind the head without extending its drain TTL.
	newcomer := issue137Claim("s026|g1|a0|c1", "run-other", "node.other", "sofa", now)
	require.Equal(t, ClaimQueued, mustClaimVerdict(t, &st, pol, newcomer, now.Add(5*time.Second)))
	require.NotNil(t, st.ActiveDrain)
	assert.Equal(t, reservedAt, st.ActiveDrain.ReservedAt,
		"unrelated queued traffic must not renew the zombie reservation")

	// The head's own retry cadence legitimately renews the reservation.
	require.Equal(t, ClaimQueued, mustClaimVerdict(t, &st, pol, head, now.Add(10*time.Second)))
	require.NotNil(t, st.ActiveDrain)
	assert.Equal(t, now.Add(10*time.Second), st.ActiveDrain.ReservedAt)

	// Once the zombie stops retrying, its reservation expires even under traffic
	// and a newcomer can claim the freed slot.
	released := st.LeaseKeys["warm|g1|a0|c1"]
	releaseByLeaseID(t, &st, pol, released, now.Add(45*time.Second))
	taker := issue137Claim("s023|g1|a0|c1", "run-s023", "node.s023", "sofa", now.Add(45*time.Second))
	verdict, resp, err := Claim(&st, pol, taker, now.Add(45*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimGranted, verdict, "expired zombie drain must not starve free capacity: %+v", resp)
	assert.Nil(t, st.ActiveDrain)
	assert.True(t, resp.Granted)
}

func TestIssue137ExpiredDrainIsNotRecreatedByUnrelatedTraffic(t *testing.T) {
	t.Parallel()
	now := testClock()
	pol := Policy{}.Normalized()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "sofa")
	require.Equal(t, ClaimGranted, mustClaimVerdict(t, &st, pol, issue137Claim("warm|g1|a0|c1", "warm", "warm", "sofa", now), now))

	// The abandoned head queues once and never retries again.
	head := issue137Claim("s025|g3|a0|c1", "run-137", "node.s025", "sofa", now)
	require.Equal(t, ClaimQueued, mustClaimVerdict(t, &st, pol, head, now))
	require.NotNil(t, st.ActiveDrain)

	// The only worker's lease is freed so an empty worker has free capacity.
	releaseByLeaseID(t, &st, pol, st.LeaseKeys["warm|g1|a0|c1"], now.Add(35*time.Second))

	// An unrelated task (for a different executor) retries at the advertised
	// cadence. Its own queue traffic must not recreate a reservation for the
	// abandoned head, and an eligible task on the now-free worker must win.
	unrelated := issue137Claim("s026|g1|a0|c1", "run-other", "node.other", "other", now.Add(35*time.Second))
	verdict, resp, err := Claim(&st, pol, unrelated, now.Add(35*time.Second))
	require.NoError(t, err)
	require.Equal(t, ClaimQueued, verdict, "%+v", resp)
	assert.Nil(t, st.ActiveDrain, "unrelated queued traffic must not revive the expired head drain")

	for i, at := range []time.Duration{35 * time.Second, 60 * time.Second, 85 * time.Second, 110 * time.Second} {
		if i > 0 {
			unrelatedRetry := issue137Claim("s026|g1|a0|c1", "run-other", "node.other", "other", now.Add(at))
			verdict, resp, err = Claim(&st, pol, unrelatedRetry, now.Add(at))
			require.NoError(t, err)
			require.Equal(t, ClaimQueued, verdict, "attempt %d: %+v", i+1, resp)
			assert.Nil(t, st.ActiveDrain, "attempt %d: unrelated retry revived the abandoned head drain", i+1)
		}

		eligibleKey := fmt.Sprintf("s%03d|g1|a0|c1", 23+[]int{0, 1, 2, 3}[i])
		if eligibleKey == "s025|g1|a0|c1" {
			eligibleKey = "s029|g1|a0|c1"
		}
		eligible := issue137Claim(eligibleKey, "run-"+eligibleKey, "node."+eligibleKey, "sofa", now.Add(at))
		verdict, resp, err = Claim(&st, pol, eligible, now.Add(at))
		require.NoError(t, err)
		require.Equal(t, ClaimGranted, verdict,
			"attempt %d: zero-lease empty worker must grant an eligible task: %+v", i+1, resp)
		assert.True(t, resp.Granted)
		assert.Nil(t, st.ActiveDrain)
		releaseByLeaseID(t, &st, pol, resp.LeaseID, now.Add(at))
	}
}

func TestIssue137StaleClaimRejectedWhenNewerGenerationAlreadyActive(t *testing.T) {
	t.Parallel()
	now := testClock()
	pol := Policy{}.Normalized()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 2, "sofa")

	// Newer generation g6 for (run-137, node.s025) is already granted and active.
	g6 := issue137Claim("taskB|g6|a0|c1", "run-137", "node.s025", "sofa", now)
	verdict, resp, err := Claim(&st, pol, g6, now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict, "%+v", resp)

	// Fill the remaining slot so a naive stale g3 retry would otherwise queue
	// and grab ActiveDrain.
	warm := issue137Claim("warm|g1|a0|c1", "run-warm", "node.warm", "sofa", now)
	verdict, warmResp, err := Claim(&st, pol, warm, now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict, "%+v", warmResp)

	// Delayed retry of older generation g3 for the same (RunID, NodeAddr) must
	// be rejected as stale, tombstoned, never queued, and never granted ActiveDrain.
	g3 := issue137Claim("taskA|g3|a0|c1", "run-137", "node.s025", "sofa", now.Add(time.Second))
	verdict, resp, err = Claim(&st, pol, g3, now.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict, "%+v", resp)
	assert.False(t, resp.Granted)
	assert.False(t, resp.Pending)
	assert.Empty(t, st.PendingQueue)
	assert.Nil(t, st.ActiveDrain)
	assert.Contains(t, st.ClosedClaims, g3.LeaseKey)

	// Releasing the warmup slot frees capacity; an unrelated task (#138) must
	// immediately receive the free slot without any drain starvation.
	releaseByLeaseID(t, &st, pol, warmResp.LeaseID, now.Add(2*time.Second))
	issue138 := issue137Claim("issue138|g1|a0|c1", "run-138", "node.138", "sofa", now.Add(2*time.Second))
	verdict, resp, err = Claim(&st, pol, issue138, now.Add(2*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimGranted, verdict, "%+v", resp)
	assert.True(t, resp.Granted)
	assert.Nil(t, st.ActiveDrain)
	assert.Equal(t, 2, st.Processes["w1"].ActiveSlots)
}

func TestIssue137PersistedZombiePendingClaimSelfHealedOnUnrelatedClaim(t *testing.T) {
	t.Parallel()
	now := testClock()
	pol := Policy{}.Normalized()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 2, "sofa")

	// Newer generation g6 for (run-137, node.s025) holds 1 of 2 worker slots.
	g6 := issue137Claim("taskB|g6|a0|c1", "run-137", "node.s025", "sofa", now)
	verdict, resp, err := Claim(&st, pol, g6, now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict, "%+v", resp)

	// Simulate pre-fix persisted state containing both active g6 AND a fresh
	// zombie g3 in PendingQueue owning ActiveDrain on w1.
	zombieKey := "taskA|g3|a0|c1"
	st.PendingQueue = append(st.PendingQueue, regtypes.PendingClaim{
		LeaseKey:      zombieKey,
		RunID:         "run-137",
		NodeAddr:      "node.s025",
		Executor:      "sofa",
		MilliCPU:      1000,
		MemoryBytes:   512 * 1024 * 1024,
		RequestedAt:   now,
		IssuedAt:      now,
		Deadline:      now.Add(pol.MaxClaimLifetime),
		LastAttemptAt: now,
		Attempts:      1,
	})
	st.ActiveDrain = &regtypes.DrainReservation{
		LeaseKey:        zombieKey,
		RunID:           "run-137",
		NodeAddr:        "node.s025",
		TargetProcessID: "w1",
		MilliCPU:        1000,
		MemoryBytes:     512 * 1024 * 1024,
		ReservedAt:      now,
	}

	// An unrelated task calling ClaimSlot must self-heal the zombie g3, clear
	// its ActiveDrain, tombstone g3, and take the free slot on w1.
	issue138 := issue137Claim("issue138|g1|a0|c1", "run-138", "node.138", "sofa", now.Add(time.Second))
	verdict, resp, err = Claim(&st, pol, issue138, now.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimGranted, verdict, "unrelated task must get the free slot after self-healing zombie g3: %+v", resp)
	assert.True(t, resp.Granted)
	assert.Empty(t, st.PendingQueue)
	assert.Nil(t, st.ActiveDrain)
	assert.Contains(t, st.ClosedClaims, zombieKey)
	assert.Equal(t, 2, st.Processes["w1"].ActiveSlots)
}

func mustClaimVerdict(t *testing.T, st *State, pol Policy, req *regtypes.ClaimSlotReq, now time.Time) Verdict {
	t.Helper()
	verdict, resp, err := Claim(st, pol, req, now)
	require.NoError(t, err, "%+v", resp)
	return verdict
}
