package registry_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	registry "github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
)

func restartRegistryActor(t *testing.T, rig *schedulerRig) *genregistry.ProcessRegistryActor {
	t.Helper()
	actor := genregistry.NewProcessRegistryActor(genregistry.Options{
		Clock:        rig.clock.Now,
		Now:          rig.clock.Now,
		SchedulerAlg: wontonsched.ScoringSpread,
	})
	actor.SetID(registry.GlobalActorID)
	actor.SetStateManager(rig.sm)
	return actor
}

func assertNoEmptyControlLeaseKey(t *testing.T, rig *schedulerRig) {
	t.Helper()
	env, err := actorrt.LoadEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain](
		context.Background(), rig.sm)
	require.NoError(t, err)
	assert.NotContains(t, env.Control.ClaimHeld, "",
		"a release must never persist an empty lease key in control state")
	assert.NotContains(t, env.Control.ClaimWorker, "",
		"a release must never persist an empty lease key in control state")
}

func TestClosedClaimSurvivesRestartAndRejectsReplay(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "node-a",
		MaxConcurrency:         2,
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 8 * testGiB,
		SupportedExecutors:     []string{" sofa ", "sofa"},
	})
	granted := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:    "run-1/worker.a/e1",
		MilliCPU:    1000,
		MemoryBytes: testGiB,
		Executor:    "sofa",
		IssuedAt:    rig.clock.Now(),
	})
	require.True(t, granted.Granted)
	rig.release(t, granted.LeaseID)

	restarted := restartRegistryActor(t, rig)
	replay, err := restarted.ClaimSlot(context.Background(), &registry.ClaimSlotReq{
		LeaseKey:       "run-1/worker.a/e1",
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-test::node.a",
		MilliCPU:       1000,
		MemoryBytes:    testGiB,
		Executor:       "sofa",
		IssuedAt:       rig.clock.Now(),
	})
	require.NoError(t, err)
	require.NotNil(t, replay)
	assert.False(t, replay.Granted, "the persisted ClosedClaims tombstone must reject the replay")

	projection, err := restarted.ListProcesses(context.Background(), &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, projection.Processes, 1)
	assert.Equal(t, []string{"sofa"}, projection.Processes[0].SupportedExecutors)
}

func TestLongQueuedClaimSurvivesRestart(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "node-a",
		MaxConcurrency:         1,
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 * testGiB,
		SupportedExecutors:     []string{"sofa"},
	})
	holder := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:    "run-1/holder/e1",
		MilliCPU:    1000,
		MemoryBytes: testGiB,
		Executor:    "sofa",
		IssuedAt:    rig.clock.Now(),
	})
	require.True(t, holder.Granted)
	waiterReq := registry.ClaimSlotReq{
		LeaseKey:       "run-1/waiter/e1",
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-test::node.a",
		MilliCPU:       1000,
		MemoryBytes:    testGiB,
		Executor:       "sofa",
		IssuedAt:       rig.clock.Now(),
	}
	waiter := rig.claim(t, waiterReq)
	require.True(t, waiter.Pending)

	restarted := restartRegistryActor(t, rig)
	rig.clock.Advance(5 * time.Minute)
	stillQueued, err := restarted.ClaimSlot(context.Background(), &waiterReq)
	require.NoError(t, err)
	require.NotNil(t, stillQueued)
	assert.True(t, stillQueued.Pending, "a queued claim must not expire just because its RPC deadline passed")

	_, err = restarted.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{LeaseID: holder.LeaseID})
	require.NoError(t, err)
	granted, err := restarted.ClaimSlot(context.Background(), &waiterReq)
	require.NoError(t, err)
	require.NotNil(t, granted)
	assert.True(t, granted.Granted, "the long-waiting claim must place once capacity frees")
}

func TestExplicitStartRejectionRetriesFreshClaimOnAnotherWorker(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w1",
		MaxConcurrency:         1,
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 * testGiB,
		SupportedExecutors:     []string{"sofa"},
	})
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w2",
		MaxConcurrency:         1,
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 * testGiB,
		SupportedExecutors:     []string{"sofa"},
	})

	req := registry.ClaimSlotReq{
		LeaseKey:    "run-reject/node.a/e1/c1",
		RunID:       "run-reject",
		NodeAddr:    "node.a",
		MilliCPU:    1000,
		MemoryBytes: testGiB,
		Executor:    "sofa",
	}
	first := rig.claim(t, req)
	require.True(t, first.Granted, "%+v", first)
	require.Equal(t, "w1", first.ProcessID)

	// This is the node flow's explicit StartNode rejection: report the worker
	// suspect and close the retired acquisition. The retry must use a fresh key.
	_, err := rig.actor.ReportSuspect(context.Background(), &registry.ReportSuspectReq{
		ProcessID: first.ProcessID,
		Reason:    "worker rejected start_node",
	})
	require.NoError(t, err)
	released, err := rig.actor.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{
		LeaseID:  first.LeaseID,
		LeaseKey: first.LeaseKey,
	})
	require.NoError(t, err)
	require.True(t, released.Released)

	replay := rig.claim(t, req)
	require.False(t, replay.Granted, "the retired acquisition must remain closed")

	fresh := req
	fresh.LeaseKey = "run-reject/node.a/e1/c2"
	retry := rig.claim(t, fresh)
	require.True(t, retry.Granted, "the same legitimate retry must be granted: %+v", retry)
	assert.Equal(t, "w2", retry.ProcessID)
	assert.NotEqual(t, first.LeaseID, retry.LeaseID)
}

func TestExpiredStrangerClaimDoesNotPersistThroughGeneratedActor(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w1",
		MaxConcurrency:         1,
		AllocatableMilliCPU:    1000,
		AllocatableMemoryBytes: testGiB,
	})
	before := rig.sm.SaveCount()

	late := rig.clock.Now().Add(-3 * time.Minute)
	resp, err := rig.actor.ClaimSlot(context.Background(), &registry.ClaimSlotReq{
		LeaseKey:       "never-seen/stranger/e1",
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-test::node.a",
		MilliCPU:       1000,
		MemoryBytes:    testGiB,
		IssuedAt:       late,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.False(t, resp.Granted)
	assert.Equal(t, before, rig.sm.SaveCount(),
		"a stale first admission must be a pure rejection with no durable write")
}

func TestClosedClaimCollectionAcrossRestartAndReleaseForms(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		release func(t *testing.T, actor *genregistry.ProcessRegistryActor, granted *registry.ClaimSlotResp)
	}{
		{
			name: "release_by_lease_id",
			release: func(t *testing.T, actor *genregistry.ProcessRegistryActor, granted *registry.ClaimSlotResp) {
				t.Helper()
				_, err := actor.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{LeaseID: granted.LeaseID})
				require.NoError(t, err)
			},
		},
		{
			name: "release_by_lease_key",
			release: func(t *testing.T, actor *genregistry.ProcessRegistryActor, granted *registry.ClaimSlotResp) {
				t.Helper()
				_, err := actor.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{LeaseKey: granted.LeaseKey})
				require.NoError(t, err)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rig := newSchedulerRig(t, wontonsched.ScoringSpread)
			rig.register(t, registry.RegisterProcessReq{
				ProcessID:              "w1",
				MaxConcurrency:         1,
				AllocatableMilliCPU:    2000,
				AllocatableMemoryBytes: 2 * testGiB,
				SupportedExecutors:     []string{"sofa"},
			})
			req := registry.ClaimSlotReq{
				LeaseKey:       "run-gc/node.a/e1",
				OwnerActorType: registry.ActorType,
				OwnerActorID:   "run-test::node.a",
				MilliCPU:       1000,
				MemoryBytes:    testGiB,
				Executor:       "sofa",
			}
			granted := rig.claim(t, req)
			require.True(t, granted.Granted, "%+v", granted)
			tc.release(t, rig.actor, granted)
			assertNoEmptyControlLeaseKey(t, rig)

			rig.clock.Advance(registry.ClosedClaimTTL + 2*time.Second)
			restarted := restartRegistryActor(t, rig)
			_, err := restarted.LivenessSweep(context.Background(), genregistry.LivenessSweepRequest{})
			require.NoError(t, err)
			env, err := actorrt.LoadEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain](
				context.Background(), rig.sm)
			require.NoError(t, err)
			assert.NotContains(t, env.Domain.ClosedClaims, granted.LeaseKey,
				"the sweep must collect the tombstone from the canonical domain ledger")
			assertNoEmptyControlLeaseKey(t, rig)

			replayReq := req
			replayReq.IssuedAt = time.Time{}
			replay, err := restarted.ClaimSlot(context.Background(), &replayReq)
			require.NoError(t, err, "the collected tombstone must never trip a control-state firewall")
			require.NotNil(t, replay)
			assert.False(t, replay.Granted, "the issuance fence must reject the collected claim replay")
		})
	}
}

func TestExpiredStrangerAfterRestartDoesNotSave(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w1",
		MaxConcurrency:         1,
		AllocatableMilliCPU:    1000,
		AllocatableMemoryBytes: testGiB,
	})

	// A fresh instance has no in-memory save baseline. A stale first admission must still
	// be a pure rejection: the loaded envelope becomes the baseline so no StateStore write
	// happens on the very first request after a restart.
	restarted := restartRegistryActor(t, rig)
	before := rig.sm.SaveCount()
	resp, err := restarted.ClaimSlot(context.Background(), &registry.ClaimSlotReq{
		LeaseKey:       "never-seen/stranger/e2",
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-test::node.a",
		MilliCPU:       1000,
		MemoryBytes:    testGiB,
		IssuedAt:       rig.clock.Now().Add(-3 * time.Minute),
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.False(t, resp.Granted)
	assert.Equal(t, before, rig.sm.SaveCount(),
		"the first rejected request after restart must not trigger a StateStore write")
}

func TestLegacyZeroIssuedAtReplayAfterRetentionIsRejected(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w1",
		MaxConcurrency:         1,
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 * testGiB,
	})
	req := registry.ClaimSlotReq{
		LeaseKey:       "run-legacy-retained/node.a/e1/c1",
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-test::node.a",
		MilliCPU:       1000,
		MemoryBytes:    testGiB,
	}
	granted, err := rig.actor.ClaimSlot(context.Background(), &req)
	require.NoError(t, err)
	require.NotNil(t, granted)
	require.True(t, granted.Granted, "%+v", granted)
	_, err = rig.actor.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{LeaseID: granted.LeaseID})
	require.NoError(t, err)

	rig.clock.Advance(registry.ClaimIssuanceRetention + registry.ClosedClaimTTL + time.Hour)
	restarted := restartRegistryActor(t, rig)
	_, err = restarted.LivenessSweep(context.Background(), genregistry.LivenessSweepRequest{})
	require.NoError(t, err)

	replay, err := restarted.ClaimSlot(context.Background(), &req)
	require.NoError(t, err)
	require.NotNil(t, replay)
	assert.False(t, replay.Granted,
		"a zero-IssuedAt legacy witness must survive every bounded retention window")
	env, err := actorrt.LoadEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain](context.Background(), rig.sm)
	require.NoError(t, err)
	assert.Contains(t, env.Domain.ClaimIssuances, req.LeaseKey)
	assert.Empty(t, env.Domain.Leases)
}

func TestReleaseRemovesControlLeaseRows(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w1",
		MaxConcurrency:         1,
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 * testGiB,
	})
	granted := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:    "run-control/worker.a/e1/c1",
		MilliCPU:    1000,
		MemoryBytes: testGiB,
	})
	require.True(t, granted.Granted)
	rig.release(t, granted.LeaseID)

	env, err := actorrt.LoadEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain](
		context.Background(), rig.sm)
	require.NoError(t, err)
	assert.NotContains(t, env.Control.ClaimHeld, granted.LeaseKey,
		"a released key must not survive as a permanent control row")
	assert.NotContains(t, env.Control.ClaimWorker, granted.LeaseKey,
		"a released key must not survive as a permanent control row")
}
