package domain

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
)

const (
	testMiB = 1 << 20
	testGiB = 1 << 30
)

func testClock() time.Time {
	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
}

func registerTestWorker(t *testing.T, st *State, now time.Time, processID string, maxConc int, executors ...string) {
	t.Helper()
	verdict, _, err := Register(st, &regtypes.RegisterProcessReq{
		ProcessID:              processID,
		AppID:                  "app",
		MaxConcurrency:         maxConc,
		TotalMilliCPU:          8000,
		AllocatableMilliCPU:    8000,
		TotalMemoryBytes:       16 * testGiB,
		AllocatableMemoryBytes: 16 * testGiB,
		SupportedExecutors:     executors,
	}, now)
	require.NoError(t, err)
	require.Equal(t, RegisterAccepted, verdict)
}

func testClaim(key, executor string, now time.Time) *regtypes.ClaimSlotReq {
	return &regtypes.ClaimSlotReq{
		LeaseKey:       key,
		OwnerActorType: "TaskActor",
		OwnerActorID:   "task-1",
		RunID:          "run-1",
		MilliCPU:       1000,
		MemoryBytes:    64 * testMiB,
		Executor:       executor,
		IssuedAt:       now,
	}
}

func TestReleaseFreedClosesClaimAndRejectsReplay(t *testing.T) {
	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 2, "sofa")
	pol := Policy{}.Normalized()

	verdict, resp, err := Claim(&st, pol, testClaim("claim-1", "sofa", now), now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	require.True(t, resp.Granted)

	verdict, released, err := Release(&st, pol, &regtypes.ReleaseSlotReq{LeaseKey: "claim-1"}, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, ReleaseFreed, verdict)
	require.True(t, released.Released)
	require.Contains(t, st.ClosedClaims, "claim-1")

	verdict, replay, err := Claim(&st, pol, testClaim("claim-1", "sofa", now), now.Add(2*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict)
	assert.False(t, replay.Granted)
	assert.Empty(t, st.Leases, "a closed claim must never allocate a new lease")
}

func TestReleaseByLeaseIDExposesCanonicalKey(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 2, "sofa")
	pol := Policy{}.Normalized()

	verdict, granted, err := Claim(&st, pol, testClaim("canonical-key", "sofa", now), now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	require.True(t, granted.Granted)

	req := &regtypes.ReleaseSlotReq{LeaseID: st.LeaseKeys["canonical-key"]}
	verdict, released, err := Release(&st, pol, req, now.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, ReleaseFreed, verdict)
	assert.True(t, released.Released)
	assert.Equal(t, "canonical-key", req.LeaseKey,
		"the generated control projection must receive the lease's canonical key")
}

func TestReleaseReservationClosesClaimAndRejectsReplay(t *testing.T) {
	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "sofa")
	pol := Policy{}.Normalized()

	big := testClaim("claim-2", "sofa", now)
	big.MilliCPU = 9000
	verdict, _, err := Claim(&st, pol, big, now)
	require.NoError(t, err)
	require.Equal(t, ClaimQueued, verdict)

	verdict, released, err := Release(&st, pol, &regtypes.ReleaseSlotReq{LeaseKey: "claim-2"}, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, ReleaseReservation, verdict)
	require.True(t, released.Released)
	require.Contains(t, st.ClosedClaims, "claim-2")

	verdict, _, err = Claim(&st, pol, big, now.Add(2*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict)
}

func TestReleaseClosedTombstonesUnknownClaim(t *testing.T) {
	now := testClock()
	st := NewState()
	pol := Policy{}.Normalized()

	verdict, released, err := Release(&st, pol, &regtypes.ReleaseSlotReq{LeaseKey: "ghost"}, now)
	require.NoError(t, err)
	assert.Equal(t, ReleaseClosed, verdict)
	assert.False(t, released.Released)
	require.Contains(t, st.ClosedClaims, "ghost")

	verdict, replay, err := Claim(&st, pol, testClaim("ghost", "", now), now.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict)
	assert.False(t, replay.Granted)
}

func TestQueuedClaimWaitsLongerThanClaimDeadline(t *testing.T) {
	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "sofa")
	pol := Policy{}.Normalized()

	verdict, first, err := Claim(&st, pol, testClaim("host-1", "sofa", now), now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	require.True(t, first.Granted)

	queued := testClaim("waiter-1", "sofa", now)
	verdict, _, err = Claim(&st, pol, queued, now)
	require.NoError(t, err)
	require.Equal(t, ClaimQueued, verdict)
	storedIssuedAt := st.PendingQueue[0].IssuedAt
	storedDeadline := st.PendingQueue[0].Deadline

	// Five minutes is far beyond the 2m ClaimDeadline. The queued claim keeps its slot.
	later := now.Add(5 * time.Minute)
	verdict, resp, err := Claim(&st, pol, queued, later)
	require.NoError(t, err)
	require.Equal(t, ClaimQueued, verdict)
	require.True(t, resp.Pending)
	require.Len(t, st.PendingQueue, 1)
	assert.Equal(t, storedIssuedAt, st.PendingQueue[0].IssuedAt, "a retry must never extend the original IssuedAt")

	// Releasing the holder lets the long-waiting claim run: the queue wait is not an
	// RPC-in-flight failure and must not be re-checked against ClaimDeadline.
	_, _, err = Release(&st, pol, &regtypes.ReleaseSlotReq{LeaseKey: "host-1"}, later)
	require.NoError(t, err)
	verdict, granted, err := Claim(&st, pol, queued, later.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimGranted, verdict)
	assert.True(t, granted.Granted)
	lease := st.Leases[st.LeaseKeys["waiter-1"]]
	assert.Equal(t, storedIssuedAt, lease.ClaimIssuedAt, "a grant must keep the original first-admission IssuedAt")
	assert.Equal(t, storedDeadline, lease.ClaimDeadline, "a grant must keep the original ClaimDeadline")
}

func TestReleaseWithStaleLeaseIDCancelsQueuedClaim(t *testing.T) {
	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "sofa")
	pol := Policy{}.Normalized()

	verdict, _, err := Claim(&st, pol, testClaim("holder-stale", "sofa", now), now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)

	queued := testClaim("queued-stale", "sofa", now)
	queued.MilliCPU = 9000
	verdict, _, err = Claim(&st, pol, queued, now)
	require.NoError(t, err)
	require.Equal(t, ClaimQueued, verdict)
	require.Len(t, st.PendingQueue, 1)

	verdict, released, err := Release(&st, pol, &regtypes.ReleaseSlotReq{
		LeaseID:  "stale-lease-id",
		LeaseKey: queued.LeaseKey,
	}, now.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, ReleaseReservation, verdict)
	assert.True(t, released.Released)
	assert.Empty(t, st.PendingQueue, "a stale lease ID must not leave a tombstoned claim stuck in the queue")
	require.Contains(t, st.ClosedClaims, queued.LeaseKey)
}

func TestStrangerClaimPastDeadlineIsRejected(t *testing.T) {
	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 2, "sofa")
	pol := Policy{}.Normalized()

	late := testClaim("late-1", "sofa", now.Add(-3*time.Minute))
	verdict, resp, err := Claim(&st, pol, late, now)
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict)
	assert.False(t, resp.Granted)
	assert.Empty(t, st.Leases)
	assert.Empty(t, st.PendingQueue)

	future := testClaim("future-1", "sofa", now)
	future.IssuedAt = now.Add(2 * time.Minute)
	verdict, _, err = Claim(&st, pol, future, now)
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict, "an IssuedAt beyond the clock-skew window must be refused")
}

func TestClosedClaimGCNeverReacquiresLateClaim(t *testing.T) {
	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 2, "sofa")
	pol := Policy{}.Normalized()

	verdict, _, err := Claim(&st, pol, testClaim("claim-gc", "sofa", now), now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	_, _, err = Release(&st, pol, &regtypes.ReleaseSlotReq{LeaseKey: "claim-gc"}, now.Add(time.Second))
	require.NoError(t, err)
	require.Contains(t, st.ClosedClaims, "claim-gc")

	// Exactly at the TTL the tombstone is still present.
	atTTL := now.Add(regtypes.ClosedClaimTTL)
	require.False(t, pruneClosedClaims(&st, atTTL, pol.ClosedClaimTTL))
	require.Contains(t, st.ClosedClaims, "claim-gc")

	// Past the TTL the tombstone is collected, but the original ClaimDeadline has long
	// passed, so a late retransmission is rejected by the first-admission gate.
	collectedAt := now.Add(regtypes.ClosedClaimTTL + 2*time.Second)
	require.True(t, pruneClosedClaims(&st, collectedAt, pol.ClosedClaimTTL))
	require.NotContains(t, st.ClosedClaims, "claim-gc")

	late := testClaim("claim-gc", "sofa", now)
	verdict, resp, err := Claim(&st, pol, late, collectedAt)
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict)
	assert.False(t, resp.Granted)
	assert.Empty(t, st.Leases, "GC must never make a collected claim grantable again")
}

func TestSupportedExecutorsAreNormalized(t *testing.T) {
	now := testClock()
	st := NewState()
	_, _, err := Register(&st, &regtypes.RegisterProcessReq{
		ProcessID:              "w1",
		AppID:                  "app",
		MaxConcurrency:         1,
		AllocatableMilliCPU:    1000,
		AllocatableMemoryBytes: testGiB,
		SupportedExecutors:     []string{" r42 ", "sofa", "r42", ""},
	}, now)
	require.NoError(t, err)
	assert.Equal(t, []string{"r42", "sofa"}, st.Processes["w1"].SupportedExecutors)
}

func TestUnsupportedExecutorIsAHardPlacementDimension(t *testing.T) {
	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "sofa-node", 1, "sofa")
	registerTestWorker(t, &st, now, "r42-node", 1, "r42")
	pol := Policy{}.Normalized()

	verdict, resp, err := Claim(&st, pol, testClaim("r42-claim", "r42", now), now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	assert.Equal(t, "r42-node", resp.ProcessID)
	_, _, err = Release(&st, pol, &regtypes.ReleaseSlotReq{LeaseKey: "r42-claim"}, now)
	require.NoError(t, err)

	unknown := testClaim("unknown-claim", "ghost", now)
	unknown.NoQueue = true
	verdict, resp, err = Claim(&st, pol, unknown, now)
	require.NoError(t, err)
	assert.Equal(t, ClaimNoFit, verdict)
	assert.Equal(t, 2, resp.Rejections.UnsupportedExecutor)
	assert.Contains(t, resp.Rejections.Summary(), "unsupported_executor=2")
}

func TestPolicyNormalizedEnforcesFullClosedClaimMargin(t *testing.T) {
	t.Parallel()

	pol := Policy{MaxClaimLifetime: 2 * time.Minute, MaxClockSkew: 30 * time.Second}
	bound := 2*time.Minute + 2*30*time.Second + time.Minute

	below := pol
	below.ClosedClaimTTL = bound - time.Nanosecond
	assert.GreaterOrEqual(t, below.Normalized().ClosedClaimTTL, bound+time.Nanosecond,
		"a TTL below the full margin bound must be clamped to a safe value")

	reported := pol
	reported.ClosedClaimTTL = 3*time.Minute + time.Second
	assert.Greater(t, reported.Normalized().ClosedClaimTTL, bound,
		"the 3m1s TTL accepted by the old comparison must be clamped past the full 4m bound")

	equal := pol
	equal.ClosedClaimTTL = bound
	assert.Greater(t, equal.Normalized().ClosedClaimTTL, bound,
		"the closed-claim bound is strict, so equality is rejected")

	above := pol
	above.ClosedClaimTTL = bound + time.Minute
	assert.Equal(t, bound+time.Minute, above.Normalized().ClosedClaimTTL)

	large := Policy{
		MaxClaimLifetime: 20 * time.Minute,
		MaxClockSkew:     30 * time.Second,
		ClosedClaimTTL:   time.Minute,
	}.Normalized()
	largeBound := 20*time.Minute + 2*30*time.Second + regtypes.ClosedClaimSafetyMargin
	assert.Greater(t, large.ClosedClaimTTL, largeBound,
		"the fallback must be derived from the configured lifetime, not the default 10m")
}

func TestZeroIssuedAtReplayAfterTombstoneCollectionIsRejected(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 2, "sofa")
	pol := Policy{}.Normalized()

	req := testClaim("legacy-zero-issued", "sofa", now)
	req.IssuedAt = time.Time{}
	verdict, granted, err := Claim(&st, pol, req, now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	require.True(t, granted.Granted)

	verdict, _, err = Release(&st, pol, &regtypes.ReleaseSlotReq{LeaseKey: req.LeaseKey}, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, ReleaseFreed, verdict)

	collectedAt := now.Add(regtypes.ClosedClaimTTL + 2*time.Second)
	require.True(t, pruneClosedClaims(&st, collectedAt, pol.ClosedClaimTTL))
	require.NotContains(t, st.ClosedClaims, req.LeaseKey)

	verdict, replay, err := Claim(&st, pol, req, collectedAt)
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict,
		"the immutable issuance fence must outlive the collected tombstone")
	assert.False(t, replay.Granted)
	assert.Empty(t, st.Leases)
}

func TestZeroIssuedAtLegacyFenceSurvivesRetentionAndRejectsReplay(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 2, "sofa")
	pol := Policy{}.Normalized()

	req := testClaim("legacy-retained", "sofa", now)
	req.IssuedAt = time.Time{}
	verdict, granted, err := Claim(&st, pol, req, now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	require.True(t, granted.Granted)
	require.True(t, st.ClaimIssuances[req.LeaseKey].LegacyIssuedAt)

	verdict, _, err = Release(&st, pol, &regtypes.ReleaseSlotReq{LeaseKey: req.LeaseKey}, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, ReleaseFreed, verdict)

	// Advance beyond both the tombstone TTL and the ordinary issuance-retention window.
	// The legacy witness has no caller timestamp to revalidate, so it must never be pruned.
	later := now.Add(regtypes.ClaimIssuanceRetention + regtypes.ClosedClaimTTL + time.Hour)
	require.True(t, pruneClosedClaims(&st, later, pol.ClosedClaimTTL))
	require.False(t, pruneClaimIssuances(&st, later))
	require.Contains(t, st.ClaimIssuances, req.LeaseKey,
		"a zero-IssuedAt compatibility witness must outlive every bounded TTL")

	verdict, replay, err := Claim(&st, pol, req, later)
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict,
		"a zero-IssuedAt replay must never become a fresh admission after retention")
	assert.False(t, replay.Granted)
	assert.Empty(t, st.Leases)
}

func TestLegacyFenceSaturationDoesNotBlockExplicitIssuedAt(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 2, "sofa")
	pol := Policy{}.Normalized()
	ensureMaps(&st)
	for i := 0; i < regtypes.MaxLegacyIssuanceFences; i++ {
		key := fmt.Sprintf("legacy-filler-%d", i)
		st.ClaimIssuances[key] = regtypes.ClaimIssuanceFence{
			IssuedAt: now, Deadline: now.Add(pol.MaxClaimLifetime),
			LegacyIssuedAt: true, ReleasedAt: now,
		}
		st.ClaimIssuanceOrder = append(st.ClaimIssuanceOrder, key)
	}

	legacy := testClaim("legacy-overflow", "sofa", now)
	legacy.IssuedAt = time.Time{}
	verdict, resp, err := Claim(&st, pol, legacy, now)
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict)
	assert.Contains(t, resp.Reason, "saturated")

	explicit := testClaim("explicit-still-works", "sofa", now)
	verdict, granted, err := Claim(&st, pol, explicit, now)
	require.NoError(t, err)
	assert.Equal(t, ClaimGranted, verdict)
	assert.True(t, granted.Granted)
}

func TestStaleLeaseIDCannotCloseLiveLease(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 2, "sofa")
	pol := Policy{}.Normalized()

	verdict, granted, err := Claim(&st, pol, testClaim("live-stale-id", "sofa", now), now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	require.True(t, granted.Granted)
	leaseID := st.LeaseKeys["live-stale-id"]

	verdict, released, err := Release(&st, pol, &regtypes.ReleaseSlotReq{
		LeaseID:  "stale-lease-id",
		LeaseKey: "live-stale-id",
	}, now.Add(time.Second))
	require.ErrorIs(t, err, regtypes.ErrLeaseIDMismatch)
	assert.Equal(t, ReleaseAlreadyEmpty, verdict)
	assert.Nil(t, released)
	assert.NotContains(t, st.ClosedClaims, "live-stale-id", "a fenced mismatch must not tombstone the key")
	require.Contains(t, st.Leases, leaseID, "the live lease and its charges must remain allocated")

	verdict, replay, err := Claim(&st, pol, testClaim("live-stale-id", "sofa", now), now.Add(2*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimIdempotent, verdict)
	assert.Equal(t, leaseID, replay.LeaseID)
}

func TestReleasedClaimRequiresFreshClaimSequence(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "sofa")
	registerTestWorker(t, &st, now, "w2", 1, "sofa")
	pol := Policy{}.Normalized()

	firstReq := testClaim("retry-key/e1/c1", "sofa", now)
	verdict, granted, err := Claim(&st, pol, firstReq, now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	require.True(t, granted.Granted)

	verdict, released, err := Release(&st, pol, &regtypes.ReleaseSlotReq{
		LeaseID:  granted.LeaseID,
		LeaseKey: granted.LeaseKey,
	}, now.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, ReleaseFreed, verdict)
	assert.True(t, released.Released)
	assert.Contains(t, st.ClosedClaims, granted.LeaseKey,
		"every released acquisition must be tombstoned")

	verdict, replay, err := Claim(&st, pol, firstReq, now.Add(2*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict)
	assert.False(t, replay.Granted, "replaying the retired acquisition must be refused")

	verdict, retried, err := Claim(&st, pol, testClaim("retry-key/e1/c2", "sofa", now), now.Add(2*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimGranted, verdict)
	assert.True(t, retried.Granted, "a fresh claim sequence may acquire the second worker")
}

func TestExpiredStrangerClaimDoesNotMutateState(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 2, "sofa")
	pol := Policy{}.Normalized()
	before := st.Clone()

	late := testClaim("stranger-pure", "sofa", now.Add(-3*time.Minute))
	verdict, resp, err := Claim(&st, pol, late, now)
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict)
	assert.False(t, resp.Granted)
	assert.Equal(t, before.Processes, st.Processes)
	assert.Equal(t, before.Leases, st.Leases)
	assert.Equal(t, before.PendingQueue, st.PendingQueue)
	assert.Equal(t, before.ClosedClaims, st.ClosedClaims)
	assert.Equal(t, before.ClaimIssuances, st.ClaimIssuances)
}

// TestLegacyQueuedKeyConsumesOwnReservation pins the registry half of the
// upgrade path: a pre-Slice-202 queued key owns the head-of-line reservation,
// so a renamed /c1 key is drain-blocked while the original key still places.
func TestLegacyQueuedKeyConsumesOwnReservation(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "sofa")
	pol := Policy{}.Normalized()

	holder := testClaim("holder", "sofa", now)
	verdict, _, err := Claim(&st, pol, holder, now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)

	legacyKey := "run-legacy/node/e1"
	legacy := testClaim(legacyKey, "sofa", now)
	verdict, resp, err := Claim(&st, pol, legacy, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, ClaimQueued, verdict)
	require.True(t, resp.Pending)
	require.NotNil(t, st.ActiveDrain)
	require.Equal(t, legacyKey, st.ActiveDrain.LeaseKey)

	// Free the only worker while the legacy claim keeps its reservation.
	_, _, err = Release(&st, pol, &regtypes.ReleaseSlotReq{LeaseKey: "holder"}, now.Add(2*time.Second))
	require.NoError(t, err)
	require.NotNil(t, st.ActiveDrain)
	require.Equal(t, legacyKey, st.ActiveDrain.LeaseKey)

	// A renamed key cannot consume the legacy reservation.
	renamed := testClaim("run-legacy/node/e1/c1", "sofa", now.Add(3*time.Second))
	verdict, resp, err = Claim(&st, pol, renamed, now.Add(3*time.Second))
	require.NoError(t, err)
	require.Equal(t, ClaimQueued, verdict)
	require.True(t, resp.Pending)
	require.Greater(t, resp.Rejections.ActiveDrain, 0)

	// The original key places and owns no pending entry afterwards.
	verdict, resp, err = Claim(&st, pol, legacy, now.Add(4*time.Second))
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	require.True(t, resp.Granted)
	require.Nil(t, st.ActiveDrain)
	require.False(t, pendingClaimExists(&st, legacyKey))
}

func TestProjectedSupportedExecutorsDoNotAliasSource(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "sofa")
	pol := Policy{}.Normalized()

	projection := Project(&st, pol, now)
	require.Len(t, projection.Processes, 1)
	projection.Processes[0].SupportedExecutors[0] = "r42"

	assert.Equal(t, []string{"sofa"}, st.Processes["w1"].SupportedExecutors,
		"a projection consumer must not mutate registered placement capability")

	cloned := st.Clone()
	cloned.Processes["w1"].SupportedExecutors[0] = "r42"
	assert.Equal(t, []string{"sofa"}, st.Processes["w1"].SupportedExecutors,
		"State.Clone must deep-copy the executor slice")
}

func TestEarlyClosedClaimAfterTombstoneCollectionIsRejected(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 2, "sofa")
	pol := Policy{}.Normalized()

	// ReleaseClosed is the early-closure path: the key was never admitted, so without a
	// durable release witness the post-collection replay would look like a first arrival.
	verdict, _, err := Release(&st, pol, &regtypes.ReleaseSlotReq{LeaseKey: "early-closed"}, now)
	require.NoError(t, err)
	require.Equal(t, ReleaseClosed, verdict)
	require.Contains(t, st.ClosedClaims, "early-closed")

	collectedAt := now.Add(regtypes.ClosedClaimTTL + 2*time.Second)
	require.True(t, pruneClosedClaims(&st, collectedAt, pol.ClosedClaimTTL))
	require.NotContains(t, st.ClosedClaims, "early-closed")

	replay := testClaim("early-closed", "sofa", collectedAt)
	replay.IssuedAt = time.Time{}
	verdict, resp, err := Claim(&st, pol, replay, collectedAt)
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict,
		"the durable release witness must outlive the collected tombstone")
	assert.False(t, resp.Granted)
	assert.Empty(t, st.Leases)
}

func TestReleasedFenceSurvivesCachePressureAndNeverEvicts(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "sofa")
	pol := Policy{}.Normalized()

	verdict, granted, err := Claim(&st, pol, testClaim("granted-once", "sofa", now), now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	require.True(t, granted.Granted)
	verdict, _, err = Release(&st, pol, &regtypes.ReleaseSlotReq{LeaseKey: "granted-once"}, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, ReleaseFreed, verdict)

	// Fill the bounded evidence cache with newer, still-relevant first admissions. The
	// released fence must never be selected for eviction.
	ensureMaps(&st)
	for i := 0; i < regtypes.MaxClaimIssuanceFences; i++ {
		key := fmt.Sprintf("filler-%d", i)
		st.ClaimIssuances[key] = regtypes.ClaimIssuanceFence{
			IssuedAt: now,
			Deadline: now.Add(pol.MaxClaimLifetime),
		}
		st.ClaimIssuanceOrder = append(st.ClaimIssuanceOrder, key)
	}

	verdict, resp, err := Claim(&st, pol, testClaim("post-pressure", "sofa", now), now.Add(2*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict, "a full live cache must refuse new first admissions")
	assert.Contains(t, resp.Reason, "saturated")
	_, stillFenced := st.ClaimIssuances["granted-once"]
	assert.True(t, stillFenced, "cache pressure must never evict a released fence")

	// Even after the tombstone is collected, the surviving fence keeps the retired key out.
	collectedAt := now.Add(regtypes.ClosedClaimTTL + 2*time.Second)
	require.True(t, pruneClosedClaims(&st, collectedAt, pol.ClosedClaimTTL))
	replay := testClaim("granted-once", "sofa", collectedAt)
	replay.IssuedAt = time.Time{}
	verdict, replayResp, err := Claim(&st, pol, replay, collectedAt)
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict)
	assert.False(t, replayResp.Granted)
	assert.Empty(t, st.Leases)
}

func TestPruneClaimIssuancesReclaimsOnlyExpiredEvidence(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	pol := Policy{}.Normalized()
	ensureMaps(&st)
	st.ClaimIssuances["live"] = regtypes.ClaimIssuanceFence{
		IssuedAt:   now,
		Deadline:   now.Add(pol.MaxClaimLifetime),
		ReleasedAt: now,
	}
	st.ClaimIssuanceOrder = append(st.ClaimIssuanceOrder, "live")

	assert.False(t, pruneClaimIssuances(&st, now.Add(time.Minute)))
	assert.Contains(t, st.ClaimIssuances, "live")

	assert.True(t, pruneClaimIssuances(&st, now.Add(regtypes.ClaimIssuanceRetention+time.Second)))
	assert.NotContains(t, st.ClaimIssuances, "live")
	assert.Empty(t, st.ClaimIssuanceOrder)
}

func TestDisjointQueuedBacklogDoesNotStarveIndependentPoolAfterEvidenceWindow(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "amd64")
	pol := Policy{}.Normalized()
	for i := 0; i < regtypes.MaxClaimIssuanceFences; i++ {
		req := testClaim(fmt.Sprintf("arm64-backlog-%d", i), "arm64", now)
		req.RunID = fmt.Sprintf("run-arm64-%d", i)
		verdict, resp, err := Claim(&st, pol, req, now)
		require.NoError(t, err)
		require.Equal(t, ClaimQueued, verdict)
		require.NotNil(t, resp)
		require.True(t, resp.Pending)
	}
	require.Len(t, st.ClaimIssuances, regtypes.MaxClaimIssuanceFences)
	require.Len(t, st.PendingQueue, regtypes.MaxClaimIssuanceFences)

	aged := now.Add(pol.MaxClaimLifetime + pol.MaxClockSkew + regtypes.ClosedClaimSafetyMargin + time.Minute)
	require.True(t, pruneClaimIssuances(&st, aged))
	assert.Empty(t, st.ClaimIssuances,
		"expired first-admission evidence for queued claims must be collectible")
	assert.Len(t, st.PendingQueue, regtypes.MaxClaimIssuanceFences,
		"the disjoint backlog itself must remain queued")

	verdict, granted, err := Claim(&st, pol, testClaim("amd64-independent", "amd64", aged), aged)
	require.NoError(t, err)
	assert.Equal(t, ClaimGranted, verdict)
	require.NotNil(t, granted)
	assert.True(t, granted.Granted)
}

func TestDeadLeaseRetirementWitnessPreservesExpiredTimestampedRetryRejection(t *testing.T) {
	t.Parallel()

	now := testClock()
	st := NewState()
	registerTestWorker(t, &st, now, "w1", 1, "sofa")
	registerTestWorker(t, &st, now, "w2", 1, "sofa")
	pol := Policy{DeadThreshold: 1}.Normalized()

	req := testClaim("expired-retry", "sofa", now)
	req.NodeAddr = "nodeA"
	verdict, granted, err := Claim(&st, pol, req, now)
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	require.True(t, granted.Granted)
	lease := st.Leases[granted.LeaseID]
	require.Equal(t, now, lease.ClaimIssuedAt)
	require.Equal(t, now.Add(pol.MaxClaimLifetime), lease.ClaimDeadline)

	// Age the original first-admission evidence out of the bounded cache while the
	// lease is still live, keeping w2 healthy so a refreshed retry would be granted.
	aged := now.Add(4 * time.Minute)
	_, _, err = Heartbeat(&st, &regtypes.HeartbeatReq{ProcessID: "w2"}, aged)
	require.NoError(t, err)
	_, _ = Sweep(&st, pol, 0, aged)
	require.Len(t, st.ProbeTargets, 1)
	target := st.ProbeTargets[0]
	require.Equal(t, "w1", target.ProcessID)
	_, fenceAlive := st.ClaimIssuances[req.LeaseKey]
	assert.False(t, fenceAlive, "the live lease's expired timing evidence must be collectible")
	_, leaseStillLive := st.Leases[granted.LeaseID]
	require.True(t, leaseStillLive)

	verdict, probeResp, err := AdjudicateProbe(&st, pol, &regtypes.ReportProbeResultsReq{
		Results: []regtypes.ProbeResultItem{{
			ProcessID:           target.ProcessID,
			ProbeNonce:          target.ProbeNonce,
			SnapshotHeartbeated: target.SnapshotHeartbeated,
			Healthy:             false,
			ErrorMessage:        "worker died after a long lease",
		}},
	}, aged)
	require.NoError(t, err)
	require.Equal(t, ProbeFailed, verdict)
	require.Equal(t, 1, probeResp.DeadProcesses)
	witness, witnessed := st.ClaimIssuances[req.LeaseKey]
	require.True(t, witnessed)
	assert.Equal(t, now, witness.IssuedAt, "retirement must preserve the purged lease IssuedAt")
	assert.Equal(t, lease.ClaimDeadline, witness.Deadline, "retirement must preserve the purged lease deadline")
	assert.False(t, witness.LegacyIssuedAt)

	// The unchanged expired timestamped request arrives between the failed probe and
	// the delayed release. It must be rejected; the retirement witness must not
	// launder its zero timing into a fresh admission deadline.
	verdict, replay, err := Claim(&st, pol, req, aged)
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict)
	require.NotNil(t, replay)
	assert.False(t, replay.Granted)
	assert.Contains(t, replay.Reason, "deadline")
	assert.Empty(t, st.Leases, "an expired retry must not allocate a slot on the healthy worker")
}
