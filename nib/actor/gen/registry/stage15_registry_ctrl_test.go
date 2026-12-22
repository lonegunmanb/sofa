package registry_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	registrydomain "github.com/lonegunmanb/sofa/nib/actor/registry/domain"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func stage15RegisterWorker(t *testing.T, rig *schedulerRig, processID string, maxConcurrency int) {
	t.Helper()
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              processID,
		MaxConcurrency:         maxConcurrency,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
		SupportedExecutors:     []string{"sofa"},
	})
}

func newStage15CtrlRig(t *testing.T, maxConcurrency int) *schedulerRig {
	t.Helper()
	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	stage15RegisterWorker(t, rig, "w1", maxConcurrency)
	return rig
}

func stage15ClaimReq(key, runID, nodeAddr string) registry.ClaimSlotReq {
	return registry.ClaimSlotReq{
		LeaseKey:       key,
		RunID:          runID,
		NodeAddr:       nodeAddr,
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-test::node.a",
		Executor:       "sofa",
		MilliCPU:       1000,
		MemoryBytes:    testGiB,
	}
}

func stage15Claim(t *testing.T, rig *schedulerRig, key, runID, nodeAddr string) *registry.ClaimSlotResp {
	t.Helper()
	return rig.claim(t, stage15ClaimReq(key, runID, nodeAddr))
}

func stage15FillWarm(t *testing.T, rig *schedulerRig) string {
	t.Helper()
	warm := stage15Claim(t, rig, "warm|g1|a0|c1", "run-warm", "node.warm")
	require.True(t, warm.Granted)
	return warm.LeaseID
}

func loadStage15Envelope(t *testing.T, sm *memoryStateManager) actorrt.PersistedEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain] {
	t.Helper()
	var env actorrt.PersistedEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain]
	require.NoError(t, sm.Get(context.Background(), actorrt.KeyActorEnvelope, &env))
	return env
}

func TestRegistryCtrl_SupersededG3RejectedAfterG6ActiveLease(t *testing.T) {
	t.Parallel()
	rig := newStage15CtrlRig(t, 1)
	g6 := stage15Claim(t, rig, "taskA|g6|a1|c1", "run1", "nodeA")
	require.True(t, g6.Granted)

	g3 := stage15Claim(t, rig, "taskA|g3|a1|c1", "run1", "nodeA")
	assert.False(t, g3.Granted)
	assert.False(t, g3.Pending)
	assert.True(t, g3.Superseded, "the registry must deliver the authoritative owner-level supersession verdict")

	list := rig.list(t)
	assert.Empty(t, list.PendingQueue)
	assert.Nil(t, list.ActiveDrain)

	ctrl := controlSnapshot(t, rig.sm)
	owner := registrydomain.OwnerScopeKey("run1", "nodeA")
	assert.Greater(t, ctrl.OwnerActiveGen[owner], uint64(0))
	_, hasPending := ctrl.OwnerPendingGen[owner]
	assert.False(t, hasPending)
	assert.False(t, ctrl.DrainActive)
}

func TestRegistryCtrl_G6GrantEvictsExistingG3PendingAndDrain(t *testing.T) {
	t.Parallel()
	rig := newStage15CtrlRig(t, 1)
	warmID := stage15FillWarm(t, rig)

	g3 := stage15Claim(t, rig, "taskA|g3|a1|c1", "run1", "nodeA")
	require.True(t, g3.Pending)
	require.True(t, controlSnapshot(t, rig.sm).DrainActive)

	rig.release(t, warmID)
	g6 := stage15Claim(t, rig, "taskA|g6|a1|c1", "run1", "nodeA")
	require.True(t, g6.Granted)

	env := loadStage15Envelope(t, rig.sm)
	_, closed := env.Domain.ClosedClaims["taskA|g3|a1|c1"]
	assert.True(t, closed)
	list := rig.list(t)
	assert.Empty(t, list.PendingQueue)
	assert.Nil(t, list.ActiveDrain)

	owner := registrydomain.OwnerScopeKey("run1", "nodeA")
	_, hasPending := env.Control.OwnerPendingGen[owner]
	assert.False(t, hasPending)
	assert.Equal(t, "none", env.Control.DrainOwner)
	assert.Equal(t, uint64(0), env.Control.DrainGen)
}

func TestRegistryCtrl_QueuedG4SupersedesG3AndRetargetsDrainToB1(t *testing.T) {
	t.Parallel()
	rig := newStage15CtrlRig(t, 1)
	stage15FillWarm(t, rig)

	require.True(t, stage15Claim(t, rig, "taskA|g3|a1|c1", "run1", "nodeA").Pending)
	rig.clock.Advance(time.Second)
	require.True(t, stage15Claim(t, rig, "taskB|g1|a1|c1", "run2", "nodeB").Pending)
	rig.clock.Advance(time.Second)
	g4 := stage15Claim(t, rig, "taskA|g4|a1|c1", "run1", "nodeA")
	require.True(t, g4.Pending)

	env := loadStage15Envelope(t, rig.sm)
	require.NotNil(t, env.Domain.ActiveDrain)
	assert.Equal(t, "taskB|g1|a1|c1", env.Domain.ActiveDrain.LeaseKey)
	assert.Equal(t, "taskB|g1|a1|c1", env.Control.DrainHolder)

	o1 := registrydomain.OwnerScopeKey("run1", "nodeA")
	o2 := registrydomain.OwnerScopeKey("run2", "nodeB")
	assert.Equal(t, o2, env.Control.DrainOwner)
	assert.Greater(t, env.Control.OwnerPendingGen[o1], uint64(0))

	_, closed := env.Domain.ClosedClaims["taskA|g3|a1|c1"]
	assert.True(t, closed)
	for _, pending := range env.Domain.PendingQueue {
		assert.NotEqual(t, "taskA|g3|a1|c1", pending.LeaseKey)
	}
}

func TestRegistryCtrl_ReleaseZeroesAndDeletesOwnerMaps(t *testing.T) {
	t.Parallel()
	rig := newStage15CtrlRig(t, 1)
	g6 := stage15Claim(t, rig, "taskA|g6|a1|c1", "run1", "nodeA")
	require.True(t, g6.Granted)

	owner := registrydomain.OwnerScopeKey("run1", "nodeA")
	require.Greater(t, controlSnapshot(t, rig.sm).OwnerActiveGen[owner], uint64(0))

	rig.release(t, g6.LeaseID)
	ctrl := controlSnapshot(t, rig.sm)
	assert.Empty(t, ctrl.OwnerActiveGen)
	assert.Empty(t, ctrl.OwnerPendingGen)
}

func TestRegistryCtrl_RetargetDoesNotMutateCallerRequestLeaseKey(t *testing.T) {
	t.Parallel()

	t.Run("ClaimRejectedDrainRetargeted", func(t *testing.T) {
		t.Parallel()
		rig := newStage15CtrlRig(t, 1)
		stage15FillWarm(t, rig)
		require.True(t, stage15Claim(t, rig, "taskA|g3|a1|c1", "run1", "nodeA").Pending)
		require.True(t, stage15Claim(t, rig, "taskB|g1|a1|c1", "run2", "nodeB").Pending)
		stage15RegisterWorker(t, rig, "w2", 1)

		before := controlSnapshot(t, rig.sm)
		require.True(t, stage15Claim(t, rig, "taskA|g6|a1|c1", "run1", "nodeA").Granted)

		// The superseded head retargeted the domain drain to b1 during the grant:
		// both layers must project b1 immediately, without a later repair turn.
		env := loadStage15Envelope(t, rig.sm)
		require.NotNil(t, env.Domain.ActiveDrain)
		assert.Equal(t, "taskB|g1|a1|c1", env.Domain.ActiveDrain.LeaseKey)
		ctrl := controlSnapshot(t, rig.sm)
		assert.True(t, ctrl.DrainActive)
		assert.Equal(t, "taskB|g1|a1|c1", ctrl.DrainHolder)
		assert.Equal(t, registrydomain.OwnerScopeKey("run2", "nodeB"), ctrl.DrainOwner)
		assert.Greater(t, ctrl.DrainGen, uint64(0))
		assert.Greater(t, ctrl.DrainEpoch, before.DrainEpoch)

		req := stage15ClaimReq("taskA|g3|a1|c1", "run1", "nodeA")
		resp, err := rig.actor.ClaimSlot(context.Background(), &req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.False(t, resp.Granted)
		assert.False(t, resp.Pending)
		assert.Equal(t, "taskA|g3|a1|c1", req.LeaseKey)

		ctrl = controlSnapshot(t, rig.sm)
		assert.Equal(t, "taskB|g1|a1|c1", ctrl.DrainHolder)
	})

	t.Run("ReleaseReservationRetargeted", func(t *testing.T) {
		t.Parallel()
		rig := newStage15CtrlRig(t, 1)
		stage15FillWarm(t, rig)
		require.True(t, stage15Claim(t, rig, "taskA|g3|a1|c1", "run1", "nodeA").Pending)
		require.True(t, stage15Claim(t, rig, "taskB|g1|a1|c1", "run2", "nodeB").Pending)

		req := &registry.ReleaseSlotReq{LeaseKey: "taskA|g3|a1|c1"}
		resp, err := rig.actor.ReleaseSlot(context.Background(), req)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.True(t, resp.Released)
		assert.Equal(t, "taskA|g3|a1|c1", req.LeaseKey)

		ctrl := controlSnapshot(t, rig.sm)
		o1 := registrydomain.OwnerScopeKey("run1", "nodeA")
		assert.Equal(t, "taskB|g1|a1|c1", ctrl.DrainHolder)
		_, hasPending := ctrl.OwnerPendingGen[o1]
		assert.False(t, hasPending)
	})
}

func TestRegistryCtrl_PendingRetryRenewalDoesNotAmplifyWrites(t *testing.T) {
	t.Parallel()
	rig := newStage15CtrlRig(t, 1)
	stage15FillWarm(t, rig)

	req := stage15ClaimReq("taskA|g3|a1|c1", "run1", "nodeA")
	req.IssuedAt = rig.clock.Now()
	require.True(t, rig.claim(t, req).Pending)

	before := controlSnapshot(t, rig.sm)
	owner := registrydomain.OwnerScopeKey("run1", "nodeA")
	require.Equal(t, uint64(1), before.OwnerPendingGen[owner])
	savesBefore := rig.sm.SaveCount()

	rig.clock.Advance(25 * time.Second)
	require.True(t, rig.claim(t, req).Pending)

	after := controlSnapshot(t, rig.sm)
	assert.Equal(t, before.OwnerPendingGen[owner], after.OwnerPendingGen[owner])
	assert.Equal(t, before.DrainGen, after.DrainGen)
	assert.Equal(t, before.DrainEpoch, after.DrainEpoch)
	assert.LessOrEqual(t, rig.sm.SaveCount()-savesBefore, 1)
}

func TestRegistryCtrl_NilAndEmptyRequestsKeepCtrlClean(t *testing.T) {
	t.Parallel()
	rig := newStage15CtrlRig(t, 1)
	ctx := context.Background()

	_, err := rig.actor.ClaimSlot(ctx, nil)
	require.Error(t, err)
	empty := stage15ClaimReq("", "run1", "nodeA")
	_, err = rig.actor.ClaimSlot(ctx, &empty)
	require.Error(t, err)
	_, err = rig.actor.ReleaseSlot(ctx, nil)
	require.Error(t, err)

	released, err := rig.actor.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: "unknown-lease"})
	require.NoError(t, err)
	require.NotNil(t, released)
	assert.False(t, released.Released)

	ctrl := controlSnapshot(t, rig.sm)
	assert.Empty(t, ctrl.OwnerActiveGen)
	assert.Empty(t, ctrl.OwnerPendingGen)
	assert.False(t, ctrl.DrainActive)
	assert.Equal(t, "none", ctrl.DrainHolder)
	assert.Equal(t, "none", ctrl.DrainOwner)
	assert.Equal(t, uint64(0), ctrl.DrainGen)
	_, emptyActive := ctrl.OwnerActiveGen[""]
	_, emptyPending := ctrl.OwnerPendingGen[""]
	assert.False(t, emptyActive)
	assert.False(t, emptyPending)
}

func TestRegistryCtrl_LegacyNonCanonicalKeyIsolatesOwnerGen(t *testing.T) {
	t.Parallel()
	rig := newStage15CtrlRig(t, 1)
	stage15FillWarm(t, rig)

	legacy := stage15Claim(t, rig, "legacy-key-1", "run1", "nodeA")
	require.True(t, legacy.Pending)

	ctrl := controlSnapshot(t, rig.sm)
	assert.True(t, ctrl.DrainActive)
	assert.Equal(t, "legacy-key-1", ctrl.DrainHolder)
	assert.Equal(t, "none", ctrl.DrainOwner)
	assert.Equal(t, uint64(0), ctrl.DrainGen)
	assert.Empty(t, ctrl.OwnerPendingGen)
}

func TestRegistryCtrl_NoQueueMissNeverMutatesOwnerMapsOrDrain(t *testing.T) {
	t.Parallel()
	rig := newStage15CtrlRig(t, 1)
	stage15FillWarm(t, rig)
	before := controlSnapshot(t, rig.sm)

	req := stage15ClaimReq("taskA|g6|a1|c1", "run1", "nodeA")
	req.NoQueue = true
	resp := rig.claim(t, req)
	require.False(t, resp.Granted)
	require.False(t, resp.Pending)

	after := controlSnapshot(t, rig.sm)
	assert.Equal(t, before.OwnerActiveGen, after.OwnerActiveGen)
	assert.Equal(t, before.OwnerPendingGen, after.OwnerPendingGen)
	assert.Equal(t, before.DrainActive, after.DrainActive)
	assert.Equal(t, before.DrainHolder, after.DrainHolder)
	assert.Equal(t, before.DrainOwner, after.DrainOwner)
	assert.Equal(t, before.DrainGen, after.DrainGen)
	assert.Equal(t, before.DrainEpoch, after.DrainEpoch)
}

func TestRegistryCtrl_Uint64HashGenerationAndSameGenHigherAttempt(t *testing.T) {
	t.Parallel()

	t.Run("MaxUint64GenerationQueuesAndGrants", func(t *testing.T) {
		t.Parallel()
		rig := newStage15CtrlRig(t, 1)
		warmID := stage15FillWarm(t, rig)
		key := "taskA|g12161815182140675737|a1|c1"
		require.True(t, registrydomain.IsCanonicalLeaseKey(key))

		queued := stage15Claim(t, rig, key, "run1", "nodeA")
		require.True(t, queued.Pending)

		rig.release(t, warmID)
		granted := stage15Claim(t, rig, key, "run1", "nodeA")
		require.True(t, granted.Granted)

		ctrl := controlSnapshot(t, rig.sm)
		owner := registrydomain.OwnerScopeKey("run1", "nodeA")
		assert.Greater(t, ctrl.OwnerActiveGen[owner], uint64(0))
		_, hasPending := ctrl.OwnerPendingGen[owner]
		assert.False(t, hasPending)
		assert.False(t, ctrl.DrainActive)
	})

	t.Run("SameGenerationHigherAttemptSupersedesQueued", func(t *testing.T) {
		t.Parallel()
		rig := newStage15CtrlRig(t, 1)
		stage15FillWarm(t, rig)

		require.True(t, stage15Claim(t, rig, "t|g6|a1|c1", "run1", "nodeA").Pending)
		require.True(t, stage15Claim(t, rig, "t|g6|a2|c1", "run1", "nodeA").Pending)

		env := loadStage15Envelope(t, rig.sm)
		require.NotNil(t, env.Domain.ActiveDrain)
		assert.Equal(t, "t|g6|a2|c1", env.Domain.ActiveDrain.LeaseKey)
		assert.Equal(t, "t|g6|a2|c1", env.Control.DrainHolder)
		_, closed := env.Domain.ClosedClaims["t|g6|a1|c1"]
		assert.True(t, closed)
		for _, pending := range env.Domain.PendingQueue {
			assert.NotEqual(t, "t|g6|a1|c1", pending.LeaseKey)
		}
		owner := registrydomain.OwnerScopeKey("run1", "nodeA")
		assert.Greater(t, env.Control.OwnerPendingGen[owner], uint64(0))
	})

	t.Run("LowerAttemptRejectedAfterHigherAttemptLease", func(t *testing.T) {
		t.Parallel()
		rig := newStage15CtrlRig(t, 1)
		require.True(t, stage15Claim(t, rig, "t|g6|a2|c1", "run1", "nodeA").Granted)
		before := controlSnapshot(t, rig.sm)

		replay := stage15Claim(t, rig, "t|g6|a1|c1", "run1", "nodeA")
		require.False(t, replay.Granted)
		assert.False(t, replay.Pending)
		assert.False(t, replay.Superseded,
			"a same-generation lower-attempt retry must not carry the owner-level supersession verdict")

		after := controlSnapshot(t, rig.sm)
		assert.Equal(t, before.OwnerActiveGen, after.OwnerActiveGen)
		assert.Equal(t, before.OwnerPendingGen, after.OwnerPendingGen)
		assert.Equal(t, before.DrainActive, after.DrainActive)
		assert.Equal(t, before.DrainHolder, after.DrainHolder)
		assert.Equal(t, before.DrainOwner, after.DrainOwner)
		assert.Equal(t, before.DrainGen, after.DrainGen)
		assert.Equal(t, before.DrainEpoch, after.DrainEpoch)
	})
}

func TestRegistryCtrl_UpgradeIdempotentG3DoesNotEvictQueuedG4(t *testing.T) {
	t.Parallel()
	rig := newStage15CtrlRig(t, 1)
	g3 := stage15Claim(t, rig, "taskA|g3|a1|c1", "run1", "nodeA")
	require.True(t, g3.Granted)

	env := loadStage15Envelope(t, rig.sm)
	owner := registrydomain.OwnerScopeKey("run1", "nodeA")
	delete(env.Control.OwnerActiveGen, owner)
	require.NoError(t, rig.sm.Set(context.Background(), actorrt.KeyActorEnvelope, env))
	require.NoError(t, rig.sm.Save(context.Background()))

	g4 := stage15Claim(t, rig, "taskA|g4|a1|c1", "run1", "nodeA")
	require.True(t, g4.Pending)
	before := controlSnapshot(t, rig.sm)
	// The load-time legacy upgrade repairs g3's missing active generation to 1,
	// so g4's pending generation must be strictly newer (2).
	require.Equal(t, uint64(1), before.OwnerActiveGen[owner])
	require.Equal(t, uint64(2), before.OwnerPendingGen[owner])
	require.Equal(t, "taskA|g4|a1|c1", before.DrainHolder)

	retry := stage15Claim(t, rig, "taskA|g3|a1|c1", "run1", "nodeA")
	require.True(t, retry.Granted)
	assert.False(t, retry.Superseded)

	after := controlSnapshot(t, rig.sm)
	assert.Equal(t, before.OwnerPendingGen[owner], after.OwnerPendingGen[owner])
	assert.Equal(t, "taskA|g4|a1|c1", after.DrainHolder)
	assert.True(t, after.DrainActive)
}

func TestRegistryCtrl_MultipleActiveLeasesPartialReleasePreservesActiveGen(t *testing.T) {
	t.Parallel()
	rig := newStage15CtrlRig(t, 2)
	first := stage15Claim(t, rig, "taskA|g5|a1|c1", "run1", "nodeA")
	require.True(t, first.Granted)
	second := stage15Claim(t, rig, "taskA|g6|a1|c1", "run1", "nodeA")
	require.True(t, second.Granted)

	owner := registrydomain.OwnerScopeKey("run1", "nodeA")
	require.Equal(t, uint64(2), controlSnapshot(t, rig.sm).OwnerActiveGen[owner])

	rig.release(t, first.LeaseID)
	assert.Greater(t, controlSnapshot(t, rig.sm).OwnerActiveGen[owner], uint64(0))

	rig.release(t, second.LeaseID)
	final := controlSnapshot(t, rig.sm)
	_, hasActive := final.OwnerActiveGen[owner]
	assert.False(t, hasActive)
}

func TestRegistryCtrl_DeadWorkerProbeFailedAndReleaseClosedCleansOwnerActiveGen(t *testing.T) {
	t.Parallel()
	rig := newSchedulerRigWith(t, func(o *genregistry.Options) { o.DeadThreshold = 1 })
	stage15RegisterWorker(t, rig, "w1", 1)
	ctx := context.Background()

	g6 := stage15Claim(t, rig, "taskA|g6|a1|c1", "run1", "nodeA")
	require.True(t, g6.Granted)
	owner := registrydomain.OwnerScopeKey("run1", "nodeA")
	require.Greater(t, controlSnapshot(t, rig.sm).OwnerActiveGen[owner], uint64(0))

	_, err := rig.actor.ReportSuspect(ctx, &registry.ReportSuspectReq{ProcessID: "w1", Reason: "probe test"})
	require.NoError(t, err)
	_, err = rig.actor.LivenessSweep(ctx, genregistry.LivenessSweepRequest{})
	require.NoError(t, err)

	env := loadStage15Envelope(t, rig.sm)
	require.Len(t, env.Domain.ProbeTargets, 1)
	target := env.Domain.ProbeTargets[0]
	probeResp, err := rig.actor.ReportProbeResults(ctx, &registry.ReportProbeResultsReq{
		Results: []registry.ProbeResultItem{{
			ProcessID:           target.ProcessID,
			ProbeNonce:          target.ProbeNonce,
			SnapshotHeartbeated: target.SnapshotHeartbeated,
			Healthy:             false,
			ErrorMessage:        "worker dead",
		}},
	})
	require.NoError(t, err)
	require.NotNil(t, probeResp)
	require.Equal(t, 1, probeResp.DeadProcesses)

	dead := controlSnapshot(t, rig.sm)
	assert.Equal(t, "none", dead.DrainOwner)
	assert.Equal(t, uint64(0), dead.DrainGen)

	released, err := rig.actor.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseKey: "taskA|g6|a1|c1"})
	require.NoError(t, err)
	require.NotNil(t, released)
	assert.False(t, released.Released)

	after := controlSnapshot(t, rig.sm)
	assert.Empty(t, after.OwnerActiveGen)
	assert.Empty(t, after.OwnerPendingGen)
}

func TestRegistryCtrl_TimestampedLongLeaseFenceExpirySweepDeadProbeReleaseCleansOwner(t *testing.T) {
	t.Parallel()
	rig := newSchedulerRigWith(t, func(o *genregistry.Options) { o.DeadThreshold = 1 })
	stage15RegisterWorker(t, rig, "w1", 1)
	ctx := context.Background()

	req := stage15ClaimReq("taskA|g6|a1|c1", "run1", "nodeA")
	req.IssuedAt = rig.clock.Now()
	issuedAt := req.IssuedAt
	resp, err := rig.actor.ClaimSlot(ctx, &req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Granted)
	owner := registrydomain.OwnerScopeKey("run1", "nodeA")
	require.Greater(t, controlSnapshot(t, rig.sm).OwnerActiveGen[owner], uint64(0))

	// Advance past the first-admission deadline + skew + safety margin, then run a
	// normal sweep while the lease is still live. Expired first-admission evidence is
	// collectible independently of live/queued rows; the lease row itself holds the owner.
	rig.clock.Advance(4 * time.Minute)
	_, err = rig.actor.LivenessSweep(ctx, genregistry.LivenessSweepRequest{})
	require.NoError(t, err)

	env := loadStage15Envelope(t, rig.sm)
	_, leaseLive := env.Domain.Leases[resp.LeaseID]
	require.True(t, leaseLive, "the sweep must keep the live lease")
	_, fenceAlive := env.Domain.ClaimIssuances[req.LeaseKey]
	assert.False(t, fenceAlive, "expired first-admission evidence must be collected despite the live lease")
	require.Len(t, env.Domain.ProbeTargets, 1)
	target := env.Domain.ProbeTargets[0]

	probeResp, err := rig.actor.ReportProbeResults(ctx, &registry.ReportProbeResultsReq{
		Results: []registry.ProbeResultItem{{
			ProcessID:           target.ProcessID,
			ProbeNonce:          target.ProbeNonce,
			SnapshotHeartbeated: target.SnapshotHeartbeated,
			Healthy:             false,
			ErrorMessage:        "worker died after a long lease",
		}},
	})
	require.NoError(t, err)
	require.NotNil(t, probeResp)
	require.Equal(t, 1, probeResp.DeadProcesses)

	// The dead-worker purge records the retired owner witness; another normal sweep must
	// retain it long enough for the delayed release to recover the owner identity.
	retired := loadStage15Envelope(t, rig.sm).Domain.ClaimIssuances[req.LeaseKey]
	require.NotNil(t, retired)
	assert.Equal(t, "run1", retired.RunID)
	assert.Equal(t, "nodeA", retired.NodeAddr)
	assert.False(t, retired.RetiredAt.IsZero())
	_, err = rig.actor.LivenessSweep(ctx, genregistry.LivenessSweepRequest{})
	require.NoError(t, err)
	_, fenceRetained := loadStage15Envelope(t, rig.sm).Domain.ClaimIssuances[req.LeaseKey]
	assert.True(t, fenceRetained, "the retired fence must survive until the delayed release")

	// A healthy worker is available before the unchanged expired request arrives between
	// the failed probe and the delayed release: the retirement witness must preserve the
	// original deadline and reject it instead of laundering its zero timing into a grant.
	stage15RegisterWorker(t, rig, "w2", 1)
	replayReq := stage15ClaimReq(req.LeaseKey, req.RunID, req.NodeAddr)
	replayReq.IssuedAt = issuedAt
	replayResp, err := rig.actor.ClaimSlot(ctx, &replayReq)
	require.NoError(t, err)
	require.NotNil(t, replayResp)
	assert.False(t, replayResp.Granted, "an unchanged expired timestamped retry must not be granted")
	assert.Contains(t, replayResp.Reason, "deadline")
	beforeRelease := loadStage15Envelope(t, rig.sm)
	assert.Empty(t, beforeRelease.Domain.Leases, "the rejected retry must not allocate a slot")
	assert.Greater(t, beforeRelease.Control.OwnerActiveGen[owner], uint64(0),
		"the rejected retry must leave the retired owner projection for the delayed release")

	released, err := rig.actor.ReleaseSlot(ctx, &registry.ReleaseSlotReq{
		LeaseID:  resp.LeaseID,
		LeaseKey: req.LeaseKey,
	})
	require.NoError(t, err)
	require.NotNil(t, released)

	after := loadStage15Envelope(t, rig.sm)
	assert.Empty(t, after.Domain.Leases)
	assert.Empty(t, after.Control.OwnerActiveGen)
	assert.Empty(t, after.Control.OwnerPendingGen)
}

func TestRegistryCtrl_SequentialRequestReuseDoesNotLeakProjection(t *testing.T) {
	t.Parallel()
	rig := newStage15CtrlRig(t, 1)
	stage15FillWarm(t, rig)
	ctx := context.Background()
	owner1 := registrydomain.OwnerScopeKey("run1", "nodeA")
	owner2 := registrydomain.OwnerScopeKey("run2", "nodeB")
	owner3 := registrydomain.OwnerScopeKey("run-warm", "node.warm")

	req := stage15ClaimReq("taskA|g3|a1|c1", "run1", "nodeA")
	req.IssuedAt = rig.clock.Now()
	first, err := rig.actor.ClaimSlot(ctx, &req)
	require.NoError(t, err)
	require.True(t, first.Pending)
	assert.Equal(t, "taskA|g3|a1|c1", req.LeaseKey)
	assert.Equal(t, "run1", req.RunID)
	assert.Equal(t, "nodeA", req.NodeAddr)
	ctrl := controlSnapshot(t, rig.sm)
	require.Greater(t, ctrl.OwnerPendingGen[owner1], uint64(0))
	assert.Equal(t, "taskA|g3|a1|c1", ctrl.DrainHolder)

	req.LeaseKey = "taskB|g9|a1|c1"
	req.RunID = "run2"
	req.NodeAddr = "nodeB"
	req.NoQueue = true
	req.IssuedAt = rig.clock.Now()
	noFit, err := rig.actor.ClaimSlot(ctx, &req)
	require.NoError(t, err)
	require.False(t, noFit.Granted)
	assert.Empty(t, controlSnapshot(t, rig.sm).OwnerPendingGen[owner2])
	assert.Equal(t, "taskB|g9|a1|c1", req.LeaseKey)

	req.NoQueue = false
	req.LeaseKey = "warm|g0|a1|c1"
	req.RunID = "run-warm"
	req.NodeAddr = "node.warm"
	req.IssuedAt = rig.clock.Now()
	rejected, err := rig.actor.ClaimSlot(ctx, &req)
	require.NoError(t, err)
	require.False(t, rejected.Granted)
	require.False(t, rejected.Pending)
	reused := controlSnapshot(t, rig.sm)
	_, leakedActive := reused.OwnerActiveGen[owner3]
	if leakedActive {
		// A rejected claim must not advance owner3's generation beyond the
		// existing baseline; a leaked projection would show a fresh entry.
		assert.LessOrEqual(t, reused.OwnerActiveGen[owner3], uint64(1))
	}
	_, leakedPending := reused.OwnerPendingGen[owner3]
	assert.False(t, leakedPending)
	assert.Equal(t, "warm|g0|a1|c1", req.LeaseKey)
	assert.Equal(t, "run-warm", req.RunID)
	assert.Equal(t, "node.warm", req.NodeAddr)
}

func TestRegistryCtrl_CrossTenantDelimiterInjectionCannotCollideOwners(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		aRun, aNode string
		bRun, bNode string
	}{
		{name: "PipeDelimiter", aRun: "run|1", aNode: "nodeA", bRun: "run", bNode: "1|nodeA"},
		{name: "NulDelimiter", aRun: "run\x001", aNode: "nodeA", bRun: "run", bNode: "1\x00nodeA"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ownerA := registrydomain.OwnerScopeKey(tc.aRun, tc.aNode)
			ownerB := registrydomain.OwnerScopeKey(tc.bRun, tc.bNode)
			require.NotEqual(t, ownerA, ownerB)

			rig := newStage15CtrlRig(t, 1)
			a := stage15Claim(t, rig, "taskA|g6|a1|c1", tc.aRun, tc.aNode)
			require.True(t, a.Granted)

			b := stage15Claim(t, rig, "taskB|g3|a1|c1", tc.bRun, tc.bNode)
			require.False(t, b.Granted)
			require.True(t, b.Pending)

			ctrl := controlSnapshot(t, rig.sm)
			assert.Greater(t, ctrl.OwnerActiveGen[ownerA], uint64(0))
			assert.Greater(t, ctrl.OwnerPendingGen[ownerB], uint64(0))
			_, aPending := ctrl.OwnerPendingGen[ownerA]
			assert.False(t, aPending)

			leases := rig.list(t).Leases
			require.Len(t, leases, 1)
			assert.Equal(t, "taskA|g6|a1|c1", leases[0].LeaseKey)
		})
	}
}

func TestRegistryCtrl_SpoofedWireJSONAndMalformedLeaseKeyCannotForgeSupersession(t *testing.T) {
	t.Parallel()

	t.Run("WireJSONCannotForgeProjection", func(t *testing.T) {
		t.Parallel()
		var claim registry.ClaimSlotReq
		wire := `{"lease_key":"taskA|g3|a1|c1","owner_actor_type":"` + registry.ActorType +
			`","owner_actor_id":"run-test::node.a","run_id":"run1","node_addr":"nodeA",` +
			`"milli_cpu":1000,"memory_bytes":1073741824,"executor":"sofa",` +
			`"issued_at":"2026-01-01T00:00:00Z","OwnerKey":"o1","LeaseGen":999,` +
			`"DrainHolderKey":"victim","DrainHolderOwner":"victim-owner","DrainHolderGen":999}`
		require.NoError(t, json.Unmarshal([]byte(wire), &claim))
		assert.Equal(t, "taskA|g3|a1|c1", claim.LeaseKey)
		assert.Equal(t, "run1", claim.RunID)
		assert.Equal(t, "nodeA", claim.NodeAddr)

		var release registry.ReleaseSlotReq
		wireRelease := `{"lease_key":"victim","OwnerKey":"o1","RemainingActiveGen":5,` +
			`"RemainingPendingGen":5,"DrainHolderKey":"victim","DrainHolderOwner":"o1","DrainHolderGen":999}`
		require.NoError(t, json.Unmarshal([]byte(wireRelease), &release))
		assert.Equal(t, "victim", release.LeaseKey)

		rig := newStage15CtrlRig(t, 1)
		stage15FillWarm(t, rig)
		require.True(t, stage15Claim(t, rig, "victim|g1|a1|c1", "run-victim", "node-victim").Pending)
		rig.clock.Advance(time.Second)
		claim.IssuedAt = rig.clock.Now()

		resp, err := rig.actor.ClaimSlot(context.Background(), &claim)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.False(t, resp.Granted)

		ctrl := controlSnapshot(t, rig.sm)
		assert.Equal(t, "victim|g1|a1|c1", ctrl.DrainHolder)
		forgedOwner := registrydomain.OwnerScopeKey("run1", "nodeA")
		assert.LessOrEqual(t, ctrl.OwnerPendingGen[forgedOwner], uint64(2))
		assert.Equal(t, "taskA|g3|a1|c1", claim.LeaseKey)
	})

	t.Run("MalformedLeaseKeyCannotForgeSupersession", func(t *testing.T) {
		t.Parallel()
		malformed := []string{
			"t|g99999999999999999999999|a1|c1",
			"t|g-1|a1|c1",
			"t|g9|a1|c1|extra",
			"|g9|a1|c1",
		}
		for _, key := range malformed {
			require.False(t, registrydomain.IsCanonicalLeaseKey(key))
		}

		rig := newStage15CtrlRig(t, 1)
		stage15FillWarm(t, rig)
		require.True(t, stage15Claim(t, rig, "victim|g1|a1|c1", "run-victim", "node-victim").Pending)
		owner := registrydomain.OwnerScopeKey("run1", "nodeA")

		for _, key := range malformed {
			rig.clock.Advance(time.Second)
			req := stage15ClaimReq(key, "run1", "nodeA")
			req.IssuedAt = rig.clock.Now()
			resp, err := rig.actor.ClaimSlot(context.Background(), &req)
			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.False(t, resp.Granted)

			env := loadStage15Envelope(t, rig.sm)
			require.NotNil(t, env.Domain.ActiveDrain)
			assert.Equal(t, "victim|g1|a1|c1", env.Domain.ActiveDrain.LeaseKey)
			require.NotEmpty(t, env.Domain.PendingQueue)
			assert.Equal(t, "victim|g1|a1|c1", env.Domain.PendingQueue[0].LeaseKey)
			assert.Equal(t, "victim|g1|a1|c1", env.Control.DrainHolder)
			_, hasPending := env.Control.OwnerPendingGen[owner]
			assert.False(t, hasPending)
		}
	})
}

func TestRegistryCtrl_ReleasedG6FenceRejectsG3FirstAdmission(t *testing.T) {
	t.Parallel()
	rig := newStage15CtrlRig(t, 1)
	g6 := stage15Claim(t, rig, "taskA|g6|a0|c1", "run1", "nodeA")
	require.True(t, g6.Granted)
	rig.release(t, g6.LeaseID)

	list := rig.list(t)
	require.Empty(t, list.Leases)
	require.Equal(t, 0, rig.process(t, "w1").ActiveSlots)

	rig.clock.Advance(time.Second)
	g3 := stage15Claim(t, rig, "taskB|g3|a0|c1", "run1", "nodeA")
	assert.False(t, g3.Granted)
	assert.False(t, g3.Pending)
	assert.True(t, g3.Superseded,
		"the retained g6 issuance fence must reject an unseen g3 first admission after g6 released")

	list = rig.list(t)
	assert.Empty(t, list.Leases)
	assert.Empty(t, list.PendingQueue)
	assert.Nil(t, list.ActiveDrain)
	assert.Equal(t, 0, rig.process(t, "w1").ActiveSlots)

	env := loadStage15Envelope(t, rig.sm)
	assert.Contains(t, env.Domain.ClosedClaims, g3.LeaseKey)
	assert.Contains(t, env.Domain.ClaimIssuances, g6.LeaseKey)
	assert.Empty(t, env.Domain.PendingQueue)

	rig.clock.Advance(time.Second)
	replay := stage15Claim(t, rig, "taskB|g3|a0|c1", "run1", "nodeA")
	assert.False(t, replay.Granted)
	assert.True(t, replay.Superseded)

	other := stage15Claim(t, rig, "taskC|g1|a0|c1", "run-other", "nodeB")
	assert.True(t, other.Granted, "the freed worker must remain usable by unrelated work")
}

func TestRegistryCtrl_ReleasedFenceDoesNotSupersedeSiblingOwnerScope(t *testing.T) {
	t.Parallel()
	rig := newStage15CtrlRig(t, 1)

	ownerA := stage15ClaimReq("taskA|g6|a1|c1", "run-shared", "node.shared")
	ownerA.OwnerNamespace = "team-a"
	ownerA.OwnerKind = "sofa.node"
	g6 := rig.claim(t, ownerA)
	require.True(t, g6.Granted)
	require.Equal(t, "team-a", g6.OwnerNamespace)
	require.Equal(t, "sofa.node", g6.OwnerKind)
	rig.release(t, g6.LeaseID)

	ownerB := stage15ClaimReq("taskB|g3|a1|c1", "run-shared", "node.shared")
	ownerB.OwnerNamespace = "team-b"
	ownerB.OwnerKind = "sofa.node"
	g3 := rig.claim(t, ownerB)
	assert.True(t, g3.Granted, "a sibling owner's shared run/node must still be granted")
	assert.False(t, g3.Superseded)
	assert.Equal(t, "team-b", g3.OwnerNamespace)
	assert.Equal(t, "sofa.node", g3.OwnerKind)

	env := loadStage15Envelope(t, rig.sm)
	assert.Contains(t, env.Domain.ClaimIssuances, ownerA.LeaseKey)
	assert.NotContains(t, env.Domain.ClosedClaims, ownerB.LeaseKey)
	otherKey := registrydomain.OwnerScopeKeyFor("team-b", "sofa.node", "run-shared", "node.shared")
	assert.Greater(t, env.Control.OwnerActiveGen[otherKey], uint64(0))
}

func stage15TypedOwnerReq(owner model.OwnerRef, generation uint64) registry.ClaimSlotReq {
	taskID := model.TaskID(owner, generation)
	req := stage15ClaimReq(fmt.Sprintf("%s|g%d|a1|c1", taskID, generation), owner.ID, owner.SubID)
	req.OwnerNamespace = owner.Namespace
	req.OwnerKind = owner.Kind
	req.OwnerActorID = taskID
	return req
}

func TestRegistryCtrl_TypedOwnerWithoutSubIDRetainsGenerationFence(t *testing.T) {
	t.Parallel()
	owner := model.OwnerRef{Namespace: "nib", Kind: "demo", ID: "obj-1"}
	require.NoError(t, owner.Validate())
	ownerKey := registrydomain.OwnerScopeKeyFor(owner.Namespace, owner.Kind, owner.ID, owner.SubID)
	require.NotEqual(t, "", ownerKey)
	require.NotEqual(t, ownerKey,
		registrydomain.OwnerScopeKeyFor(owner.Namespace, owner.Kind, owner.ID, "node.a"))

	t.Run("released successor rejects delayed first admission", func(t *testing.T) {
		t.Parallel()
		rig := newStage15CtrlRig(t, 1)

		g6Req := stage15TypedOwnerReq(owner, 6)
		g6 := rig.claim(t, g6Req)
		require.True(t, g6.Granted, "%+v", g6)
		require.Greater(t, controlSnapshot(t, rig.sm).OwnerActiveGen[ownerKey], uint64(0))
		rig.release(t, g6.LeaseID)
		require.Empty(t, controlSnapshot(t, rig.sm).OwnerActiveGen)

		g3Req := stage15TypedOwnerReq(owner, 3)
		g3 := rig.claim(t, g3Req)
		assert.False(t, g3.Granted)
		assert.False(t, g3.Pending)
		assert.True(t, g3.Superseded,
			"the generated registry must preserve the retired fence for an owner without SubID")

		env := loadStage15Envelope(t, rig.sm)
		_, closed := env.Domain.ClosedClaims[g3Req.LeaseKey]
		assert.True(t, closed)
		assert.Empty(t, env.Domain.Leases)
		assert.Empty(t, env.Domain.PendingQueue)
		ctrl := controlSnapshot(t, rig.sm)
		assert.Empty(t, ctrl.OwnerActiveGen)
		assert.Empty(t, ctrl.OwnerPendingGen)
		assert.False(t, ctrl.DrainActive)

		other := model.OwnerRef{Namespace: owner.Namespace, Kind: owner.Kind, ID: "obj-2"}
		otherResp := rig.claim(t, stage15TypedOwnerReq(other, 3))
		assert.True(t, otherResp.Granted, "%+v", otherResp)
	})

	t.Run("active successor rejects lower generation with spare capacity", func(t *testing.T) {
		t.Parallel()
		rig := newStage15CtrlRig(t, 2)
		g6 := rig.claim(t, stage15TypedOwnerReq(owner, 6))
		require.True(t, g6.Granted, "%+v", g6)

		g3Req := stage15TypedOwnerReq(owner, 3)
		g3 := rig.claim(t, g3Req)
		assert.False(t, g3.Granted)
		assert.True(t, g3.Superseded)

		env := loadStage15Envelope(t, rig.sm)
		_, closed := env.Domain.ClosedClaims[g3Req.LeaseKey]
		assert.True(t, closed)
		assert.Len(t, env.Domain.Leases, 1)
		assert.Equal(t, 1, rig.process(t, "w1").ActiveSlots)
		assert.Greater(t, controlSnapshot(t, rig.sm).OwnerActiveGen[ownerKey], uint64(0))
	})
}

func TestRegistryCtrl_DistinctWhitespaceOwnerIdentitiesDoNotCollide(t *testing.T) {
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
			successorKey := registrydomain.OwnerScopeKeyFor(tc.successor.Namespace, tc.successor.Kind, tc.successor.ID, tc.successor.SubID)
			delayedKey := registrydomain.OwnerScopeKeyFor(tc.delayed.Namespace, tc.delayed.Kind, tc.delayed.ID, tc.delayed.SubID)
			require.NotEqual(t, successorKey, delayedKey)

			rig := newStage15CtrlRig(t, 1)
			g6 := rig.claim(t, stage15TypedOwnerReq(tc.successor, 6))
			require.True(t, g6.Granted, "%+v", g6)
			rig.release(t, g6.LeaseID)

			g3Req := stage15TypedOwnerReq(tc.delayed, 3)
			g3 := rig.claim(t, g3Req)
			assert.True(t, g3.Granted,
				"the registry must not trim distinct accepted OwnerRefs into one supersession scope")
			assert.False(t, g3.Superseded)

			env := loadStage15Envelope(t, rig.sm)
			_, closed := env.Domain.ClosedClaims[g3Req.LeaseKey]
			assert.False(t, closed)
			assert.Len(t, env.Domain.Leases, 1)
			ctrl := controlSnapshot(t, rig.sm)
			assert.Greater(t, ctrl.OwnerActiveGen[delayedKey], uint64(0))
			assert.Equal(t, uint64(0), ctrl.OwnerActiveGen[successorKey])
		})
	}
}

func TestRegistryCtrl_LegacyPersistedActiveLeaseBlocksScopedLowerGeneration(t *testing.T) {
	t.Parallel()
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-legacy", SubID: "node.a"}

	t.Run("legacy lease with NodeAddr", func(t *testing.T) {
		t.Parallel()
		rig := newStage15CtrlRig(t, 2)
		legacyG6 := stage15TypedOwnerReq(owner, 6)
		legacyG6.OwnerNamespace = ""
		legacyG6.OwnerKind = ""
		require.True(t, rig.claim(t, legacyG6).Granted)

		env := loadStage15Envelope(t, rig.sm)
		require.Len(t, env.Domain.Leases, 1)
		for _, lease := range env.Domain.Leases {
			require.Empty(t, lease.OwnerNamespace)
			require.Empty(t, lease.OwnerKind)
		}

		scopedG3Req := stage15TypedOwnerReq(owner, 3)
		scopedG3 := rig.claim(t, scopedG3Req)
		assert.False(t, scopedG3.Granted)
		assert.True(t, scopedG3.Superseded,
			"a pre-upgrade active lease must still supersede the scoped lower generation")

		env = loadStage15Envelope(t, rig.sm)
		_, closed := env.Domain.ClosedClaims[scopedG3Req.LeaseKey]
		assert.True(t, closed)
		assert.Len(t, env.Domain.Leases, 1)
		assert.Equal(t, 1, rig.process(t, "w1").ActiveSlots)

		sibling := model.OwnerRef{Namespace: "tenant-b", Kind: "sofa.node", ID: owner.ID, SubID: owner.SubID}
		siblingResp := rig.claim(t, stage15TypedOwnerReq(sibling, 3))
		assert.True(t, siblingResp.Granted, "%+v", siblingResp)
	})

	t.Run("legacy lease without SubID", func(t *testing.T) {
		t.Parallel()
		rig := newStage15CtrlRig(t, 2)
		noSub := model.OwnerRef{Namespace: "nib", Kind: "demo", ID: "obj-1"}
		legacyG6 := stage15TypedOwnerReq(noSub, 6)
		legacyG6.OwnerNamespace = ""
		legacyG6.OwnerKind = ""
		require.Empty(t, legacyG6.NodeAddr)
		require.True(t, rig.claim(t, legacyG6).Granted)

		scopedG3 := stage15TypedOwnerReq(noSub, 3)
		resp := rig.claim(t, scopedG3)
		assert.False(t, resp.Granted)
		assert.True(t, resp.Superseded,
			"legacy recovery must still bind when the optional SubID is empty")
		assert.Equal(t, 1, rig.process(t, "w1").ActiveSlots)
	})
}
