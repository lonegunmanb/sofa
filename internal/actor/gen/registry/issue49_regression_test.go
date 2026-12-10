package registry_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	genregistry "github.com/lonegunmanb/sofa/internal/actor/gen/registry"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/actorrt"
	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// controlSnapshot reads the persisted control projection directly, so a
// regression can assert on bookkeeping no RPC projects back to its caller.
func controlSnapshot(t *testing.T, sm *memoryStateManager) genregistry.RegistryCtrl {
	t.Helper()
	var env actorrt.PersistedEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain]
	require.NoError(t, sm.Get(context.Background(), actorrt.KeyActorEnvelope, &env))
	return env.Control
}

// TestClaimSlot_ConcurrentCallersEveryGetAVerdict pins issue #49's second
// root cause. ClaimSlot is an external synchronous RPC with no effects cut point
// and no WakeSelf source, so wrapping it in a SingleFlight loop made a concurrent
// second caller coalesce onto the running frame and receive (nil, nil): its
// LeaseKey was silently dropped and no placement verdict ever came back. Every
// caller must now be serialised onto its own turn and answered.
func TestClaimSlot_ConcurrentCallersEveryGetAVerdict(t *testing.T) {
	t.Parallel()
	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "p-one",
		MaxConcurrency:         1,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    1000,
		AllocatableMemoryBytes: testGiB,
	})

	const callers = 8
	reqs := make([]registry.ClaimSlotReq, callers)
	for i := range reqs {
		reqs[i] = registry.ClaimSlotReq{
			LeaseKey:       fmt.Sprintf("lease-%d", i),
			OwnerActorType: registry.ActorType,
			OwnerActorID:   "run-test::node.a",
			MilliCPU:       1000,
			MemoryBytes:    testGiB,
		}
	}
	resps := make([]*registry.ClaimSlotResp, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range reqs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := reqs[i]
			resps[i], errs[i] = rig.actor.ClaimSlot(context.Background(), &req)
		}(i)
	}
	wg.Wait()

	granted := 0
	for i := range resps {
		require.NoError(t, errs[i], "caller %d failed outright", i)
		require.NotNilf(t, resps[i], "caller %d was coalesced onto another turn and never got a verdict", i)
		if resps[i].Granted {
			granted++
		}
	}
	assert.Equal(t, 1, granted, "a single-slot worker must grant exactly one of the concurrent leases")
}

// TestLivenessSweep_SkippedSweepKeepsTheDrainReservation pins the liveness
// violation issue #49 reported. A skipped sweep only means this tick found
// nothing to age, probe or expire; rewriting the drain phase to IDLE there used
// to leave DrainActive set against DrainPhase == "IDLE", which is both a broken
// invariant and the reason Live_ClaimSlotProgress could not be satisfied.
func TestLivenessSweep_SkippedSweepKeepsTheDrainReservation(t *testing.T) {
	t.Parallel()
	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "p-one",
		MaxConcurrency:         1,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    1000,
		AllocatableMemoryBytes: testGiB,
	})

	held := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "lease-a", MilliCPU: 1000, MemoryBytes: testGiB})
	require.True(t, held.Granted)

	queued := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "lease-b", MilliCPU: 1000, MemoryBytes: testGiB})
	require.False(t, queued.Granted)
	require.True(t, queued.Pending, "the claim must queue and reserve the drain")

	before := controlSnapshot(t, rig.sm)
	require.Equal(t, "RESERVED", before.DrainPhase, "queueing a claim must reserve the drain")
	require.True(t, before.DrainActive)
	require.Equal(t, "lease-b", before.DrainHolder)

	ack, err := rig.actor.LivenessSweep(context.Background(), genregistry.LivenessSweepRequest{})
	require.NoError(t, err)
	require.NotNil(t, ack)
	require.False(t, ack.Swept, "this tick has no ageing worker and nothing expired, so it is skipped")

	after := controlSnapshot(t, rig.sm)
	assert.Equal(t, "RESERVED", after.DrainPhase, "a skipped sweep must not unwind the reservation")
	assert.True(t, after.DrainActive)
	assert.Equal(t, "lease-b", after.DrainHolder)
	assert.Equal(t, before.DrainEpoch, after.DrainEpoch, "a skipped sweep must not advance the drain generation")
}
