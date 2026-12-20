package registry_test

import (
	"context"
	"testing"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func issue137ActorRig(t *testing.T) (*schedulerRig, []string) {
	t.Helper()
	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w1",
		MaxConcurrency:         4,
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
		SupportedExecutors:     []string{"sofa"},
	})
	ids := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		resp := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:    "warm|g1|a0|c" + string(rune('1'+i)),
			RunID:       "run-warm",
			NodeAddr:    "node.warm",
			MilliCPU:    1000,
			MemoryBytes: testGiB,
			Executor:    "sofa",
			IssuedAt:    rig.clock.Now(),
		})
		require.True(t, resp.Granted)
		ids = append(ids, resp.LeaseID)
	}
	return rig, ids
}

func TestIssue137GeneratedActorPauseReleaseClearsDrainProjection(t *testing.T) {
	t.Parallel()
	rig, _ := issue137ActorRig(t)
	g3 := registry.ClaimSlotReq{
		LeaseKey: "s025|g3|a0|c1", RunID: "run-137", NodeAddr: "node.s025",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	}
	queued := rig.claim(t, g3)
	require.True(t, queued.Pending)
	before := controlSnapshot(t, rig.sm)
	require.True(t, before.DrainActive)
	require.Equal(t, g3.LeaseKey, before.DrainHolder)

	released, err := rig.actor.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{LeaseKey: g3.LeaseKey})
	require.NoError(t, err)
	require.True(t, released.Released)
	assert.Nil(t, rig.list(t).ActiveDrain)
	after := controlSnapshot(t, rig.sm)
	assert.False(t, after.DrainActive)
	assert.Equal(t, "IDLE", after.DrainPhase)
	assert.Equal(t, "none", after.DrainHolder)
	assert.False(t, after.ClaimHeld[g3.LeaseKey])
}

func TestIssue137GeneratedActorReleasingNonHolderPendingKeepsDrainProjection(t *testing.T) {
	t.Parallel()
	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID: "w1", MaxConcurrency: 1,
		AllocatableMilliCPU: 4000, AllocatableMemoryBytes: 8 * testGiB,
		SupportedExecutors: []string{"sofa"},
	})
	require.True(t, rig.claim(t, registry.ClaimSlotReq{
		LeaseKey: "warm|g1|a0|c1", RunID: "run-warm", NodeAddr: "node.warm",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	}).Granted)

	head := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey: "s025|g3|a0|c1", RunID: "run-137", NodeAddr: "node.s025",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	})
	require.True(t, head.Pending)
	other := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey: "s026|g1|a0|c1", RunID: "run-other", NodeAddr: "node.other",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	})
	require.True(t, other.Pending)

	released, err := rig.actor.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{LeaseKey: other.LeaseKey})
	require.NoError(t, err)
	require.True(t, released.Released)
	snapshot := controlSnapshot(t, rig.sm)
	assert.True(t, snapshot.DrainActive, "releasing a non-holder must not clear another claim's reservation")
	assert.Equal(t, "s025|g3|a0|c1", snapshot.DrainHolder)
}

func TestIssue137GeneratedActorSupersedingGenerationGrantsAndClearsDrain(t *testing.T) {
	t.Parallel()
	rig, warm := issue137ActorRig(t)
	g3 := registry.ClaimSlotReq{
		LeaseKey: "s025|g3|a0|c1", RunID: "run-137", NodeAddr: "node.s025",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	}
	require.True(t, rig.claim(t, g3).Pending)
	require.NotNil(t, rig.list(t).ActiveDrain)

	rig.release(t, warm[0])
	g4 := registry.ClaimSlotReq{
		LeaseKey: "s025|g4|a0|c1", RunID: "run-137", NodeAddr: "node.s025",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	}
	granted := rig.claim(t, g4)
	require.True(t, granted.Granted, "%+v", granted)
	list := rig.list(t)
	assert.Nil(t, list.ActiveDrain)
	assert.Empty(t, list.PendingQueue)
	assert.NotContains(t, list.PendingQueue, g3.LeaseKey)

	env, err := actorrt.LoadEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain](
		context.Background(), rig.sm)
	require.NoError(t, err)
	assert.Contains(t, env.Domain.ClosedClaims, g3.LeaseKey,
		"the superseded pending claim must be tombstoned in the rich domain")
}

func TestIssue137GeneratedActorSupersedeWhilePoolFullSyncsControlDrain(t *testing.T) {
	t.Parallel()
	rig, _ := issue137ActorRig(t)
	g3 := registry.ClaimSlotReq{
		LeaseKey: "s025|g3|a0|c1", RunID: "run-137", NodeAddr: "node.s025",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	}
	require.True(t, rig.claim(t, g3).Pending)
	g4 := registry.ClaimSlotReq{
		LeaseKey: "s025|g4|a0|c1", RunID: "run-137", NodeAddr: "node.s025",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	}
	queued := rig.claim(t, g4)
	require.True(t, queued.Pending)

	env, err := actorrt.LoadEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain](
		context.Background(), rig.sm)
	require.NoError(t, err)
	require.NotNil(t, env.Domain.ActiveDrain)
	assert.Equal(t, g4.LeaseKey, env.Domain.ActiveDrain.LeaseKey)
	assert.True(t, env.Control.DrainActive, "control must follow the live g4 drain holder")
	assert.Equal(t, g4.LeaseKey, env.Control.DrainHolder)
	assert.Equal(t, "RESERVED", env.Control.DrainPhase)
	assert.NotContains(t, env.Domain.PendingQueue, g3.LeaseKey)
	assert.Contains(t, env.Domain.ClosedClaims, g3.LeaseKey)
}

func TestIssue137GeneratedActorIndependentGrantKeepsDrainProjection(t *testing.T) {
	t.Parallel()
	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID: "w1", MaxConcurrency: 1,
		AllocatableMilliCPU: 4000, AllocatableMemoryBytes: 8 * testGiB,
		SupportedExecutors: []string{"sofa"},
	})
	require.True(t, rig.claim(t, registry.ClaimSlotReq{
		LeaseKey: "warm|g1|a0|c1", RunID: "run-warm", NodeAddr: "node.warm",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	}).Granted)
	head := registry.ClaimSlotReq{
		LeaseKey: "s025|g3|a0|c1", RunID: "run-137", NodeAddr: "node.s025",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	}
	queued := rig.claim(t, head)
	require.True(t, queued.Pending)
	env0, err := actorrt.LoadEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain](
		context.Background(), rig.sm)
	require.NoError(t, err)
	require.NotNil(t, env0.Domain.ActiveDrain)
	require.Equal(t, head.LeaseKey, env0.Domain.ActiveDrain.LeaseKey)

	// Register a second worker after g3 queued so the drain target stays w1 while
	// an unrelated claim can still be granted on w2.
	rig.register(t, registry.RegisterProcessReq{
		ProcessID: "w2", MaxConcurrency: 1,
		AllocatableMilliCPU: 4000, AllocatableMemoryBytes: 8 * testGiB,
		SupportedExecutors: []string{"sofa"},
	})
	other := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey: "other|g1|a0|c1", RunID: "run-other", NodeAddr: "node.other",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	})
	require.True(t, other.Granted, "%+v", other)

	env, err := actorrt.LoadEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain](
		context.Background(), rig.sm)
	require.NoError(t, err)
	require.NotNil(t, env.Domain.ActiveDrain, "domain must keep the independent drain")
	assert.Equal(t, head.LeaseKey, env.Domain.ActiveDrain.LeaseKey)
	assert.True(t, env.Control.DrainActive, "control must not clear another claim's live drain")
	assert.Equal(t, head.LeaseKey, env.Control.DrainHolder)
}

func TestIssue137GeneratedActorReleaseRetargetSyncsControlDrain(t *testing.T) {
	t.Parallel()
	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID: "w1", MaxConcurrency: 1,
		AllocatableMilliCPU: 4000, AllocatableMemoryBytes: 8 * testGiB,
		SupportedExecutors: []string{"sofa"},
	})
	require.True(t, rig.claim(t, registry.ClaimSlotReq{
		LeaseKey: "warm|g1|a0|c1", RunID: "run-warm", NodeAddr: "node.warm",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	}).Granted)
	g3 := registry.ClaimSlotReq{
		LeaseKey: "s025|g3|a0|c1", RunID: "run-137", NodeAddr: "node.s025",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	}
	require.True(t, rig.claim(t, g3).Pending)
	next := registry.ClaimSlotReq{
		LeaseKey: "s026|g4|a0|c1", RunID: "run-next", NodeAddr: "node.next",
		MilliCPU: 1000, MemoryBytes: testGiB, Executor: "sofa", IssuedAt: rig.clock.Now(),
	}
	require.True(t, rig.claim(t, next).Pending)

	released, err := rig.actor.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{LeaseKey: g3.LeaseKey})
	require.NoError(t, err)
	require.True(t, released.Released)

	env, err := actorrt.LoadEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain](
		context.Background(), rig.sm)
	require.NoError(t, err)
	require.NotNil(t, env.Domain.ActiveDrain, "domain hands the reservation to the next eligible claim")
	assert.Equal(t, next.LeaseKey, env.Domain.ActiveDrain.LeaseKey)
	assert.True(t, env.Control.DrainActive)
	assert.Equal(t, next.LeaseKey, env.Control.DrainHolder)
	assert.False(t, env.Control.ClaimHeld[g3.LeaseKey])
}
