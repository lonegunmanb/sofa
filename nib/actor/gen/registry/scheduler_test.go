package registry_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testGiB = uint64(1) << 30
)

// fakeClock is a deterministic, goroutine-safe wall clock for scheduler tests.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type schedulerRig struct {
	actor  *genregistry.ProcessRegistryActor
	sm     *memoryStateManager
	clock  *fakeClock
	probe  *fakeProber
	events *recordingEventPublisher
}

// newSchedulerRig builds an actor with a deterministic clock and an explicit strategy. An empty
// strategy exercises the documented zero-value fallback.
func newSchedulerRig(t *testing.T, alg wontonsched.ScoringStrategy) *schedulerRig {
	t.Helper()
	return newSchedulerRigWith(t, func(opts *genregistry.Options) { opts.SchedulerAlg = alg })
}

// newSchedulerRigWith builds the same deterministic rig with extra Options overrides.
func newSchedulerRigWith(t *testing.T, mutate func(*genregistry.Options)) *schedulerRig {
	t.Helper()
	clock := newFakeClock()
	probe := &fakeProber{}
	events := &recordingEventPublisher{}
	opts := genregistry.Options{
		Prober:         probe,
		DeadNotifier:   &fakeDeadNotifier{},
		Clock:          clock.Now,
		Now:            clock.Now,
		SchedulerAlg:   wontonsched.ScoringSpread,
		SuspectTimeout: 15 * time.Second,
		ProbeInterval:  3 * time.Second,
		DeadThreshold:  3,
		EventPublisher: events,
	}
	if mutate != nil {
		mutate(&opts)
	}
	sm := newMemoryStateManager()
	a := genregistry.NewProcessRegistryActor(opts)
	a.SetID(registry.GlobalActorID)
	a.SetStateManager(sm)
	return &schedulerRig{actor: a, sm: sm, clock: clock, probe: probe, events: events}
}

func (r *schedulerRig) register(t *testing.T, req registry.RegisterProcessReq) {
	t.Helper()
	if req.MaxConcurrency == 0 {
		req.MaxConcurrency = 4
	}
	req.ProcessID = defaultString(req.ProcessID, "proc-1")
	req.AppID = defaultString(req.AppID, "app-"+req.ProcessID)
	_, err := r.actor.RegisterProcess(context.Background(), &req)
	require.NoError(t, err)
}

func (r *schedulerRig) claim(t *testing.T, req registry.ClaimSlotReq) *registry.ClaimSlotResp {
	t.Helper()
	req.OwnerActorType = defaultString(req.OwnerActorType, registry.ActorType)
	req.OwnerActorID = defaultString(req.OwnerActorID, "run-test::node.a")
	if req.IssuedAt.IsZero() {
		req.IssuedAt = r.clock.Now()
	}
	resp, err := r.actor.ClaimSlot(context.Background(), &req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	return resp
}

func (r *schedulerRig) release(t *testing.T, leaseID string) {
	t.Helper()
	_, err := r.actor.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{LeaseID: leaseID})
	require.NoError(t, err)
}

func (r *schedulerRig) list(t *testing.T) *registry.ListProcessesResp {
	t.Helper()
	resp, err := r.actor.ListProcesses(context.Background(), &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.NotNil(t, resp)
	return resp
}

func (r *schedulerRig) updateTaints(t *testing.T, req registry.UpdateTaintsReq) *registry.UpdateTaintsResp {
	t.Helper()
	resp, err := r.actor.UpdateTaints(context.Background(), &req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	return resp
}

func (r *schedulerRig) process(t *testing.T, processID string) registry.ProcessRecord {
	t.Helper()
	for _, proc := range r.list(t).Processes {
		if proc.ProcessID == processID {
			return proc
		}
	}
	t.Fatalf("process %q not found", processID)
	return registry.ProcessRecord{}
}

func defaultString(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

func testGPUGroup(count int) []wontonsched.NodeDeviceGroup {
	instances := make([]wontonsched.DeviceInstance, 0, count)
	for i := 1; i <= count; i++ {
		instances = append(instances, wontonsched.DeviceInstance{ID: fmt.Sprintf("GPU-%d", i), Healthy: true})
	}
	return []wontonsched.NodeDeviceGroup{{
		Vendor:    "nvidia",
		Type:      "gpu",
		Model:     "A100",
		Instances: instances,
	}}
}

func gpuRequest(count int) []wontonsched.RequestedDevice {
	return []wontonsched.RequestedDevice{{Name: "gpu", Count: count}}
}

func findLeaseByKey(t *testing.T, resp *registry.ListProcessesResp, leaseKey string) registry.SlotLease {
	t.Helper()
	for _, lease := range resp.Leases {
		if lease.LeaseKey == leaseKey {
			return lease
		}
	}
	t.Fatalf("lease %q not found in %+v", leaseKey, resp.Leases)
	return registry.SlotLease{}
}

func TestSchedulerBinPackSaturates8Core16GiB(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringBinPack)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "worker-8c16g",
		MaxConcurrency:         8,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
	})

	granted := 0
	for i := 0; i < 4; i++ {
		resp := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:    fmt.Sprintf("run-1/node.a/e%d", i),
			RunID:       "run-1",
			NodeAddr:    "node.a",
			MilliCPU:    2000,
			MemoryBytes: 4 * testGiB,
		})
		require.True(t, resp.Granted, "claim %d must fit the 8c/16GiB worker: %+v", i, resp)
		require.Equal(t, "worker-8c16g", resp.ProcessID)
		require.Equal(t, int64(2000), resp.MilliCPU)
		granted++
	}
	require.Equal(t, 4, granted)

	fifth := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:    "run-1/node.a/e4",
		RunID:       "run-1",
		NodeAddr:    "node.a",
		MilliCPU:    2000,
		MemoryBytes: 4 * testGiB,
	})
	assert.False(t, fifth.Granted)
	assert.True(t, fifth.Pending)
	assert.Greater(t, fifth.Rejections.CPUMemory, 0, "the fifth 2c/4GiB claim must be rejected on cpu_memory: %+v", fifth)
	assert.Contains(t, fifth.Reason, "cpu_memory=")
	// The advertised retry stays strictly inside the 30s pending TTL: a retry fired on this
	// interval renews the reservation before expiry instead of racing it (blueprint §3.2).
	assert.Equal(t, registry.DefaultClaimRetryInterval, fifth.RetryAfter)
	assert.Less(t, fifth.RetryAfter, registry.DefaultPendingClaimTTL)
	assert.Equal(t, 1, fifth.PendingQueueLen)
}

func TestSchedulerAppliesFloorAndNestingDemand(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "worker-3.5c4g",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    3500,
		AllocatableMemoryBytes: 4 * testGiB,
	})

	// No explicit demand: the wontonsched floor (500m / 1GiB) is charged to the lease.
	floored := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/node.a/e1"})
	require.True(t, floored.Granted, "%+v", floored)
	floorLease := findLeaseByKey(t, rig.list(t), "run-1/node.a/e1")
	assert.Equal(t, wontonsched.DefaultFloorMilliCPU, floorLease.MilliCPU)
	assert.Equal(t, uint64(wontonsched.DefaultFloorMemoryBytes), floorLease.MemoryBytes)

	// sandbox.resources(cpus=1,memory=1Gi) + container_nesting.resources(cpus=2,memory=2Gi)
	// aggregates to 3 cores / 3GiB, which exactly fills the remaining capacity. The registry
	// never imports sandboxspec, so it is handed the already-aggregated demand here; the
	// per-dimension floor-plus-nesting aggregation itself is pinned by
	// internal/sandbox/spec.TestSchedulerDemandForNestingOnlyAddsToFloor and by the node/merge
	// caller tests (TestStartOrResumeChargesNestingOnlyDemandOnTopOfFloor,
	// TestMergeClaimChargesNestingOnlyDemandOnTopOfFloor).
	nested := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:    "run-1/node.a/e2",
		MilliCPU:    3000,
		MemoryBytes: 3 * testGiB,
	})
	require.True(t, nested.Granted, "aggregated nesting demand must fit exactly: %+v", nested)
	nestedLease := findLeaseByKey(t, rig.list(t), "run-1/node.a/e2")
	assert.Equal(t, int64(3000), nestedLease.MilliCPU)
	assert.Equal(t, 3*testGiB, nestedLease.MemoryBytes)

	overflow := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:    "run-1/node.a/e3",
		MilliCPU:    3000,
		MemoryBytes: 3 * testGiB,
	})
	assert.True(t, overflow.Pending, "%+v", overflow)
	assert.Greater(t, overflow.Rejections.CPUMemory, 0, "%+v", overflow)
}

func TestSchedulerGPUPlacementBinPackVsSpread(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, alg wontonsched.ScoringStrategy) string {
		rig := newSchedulerRig(t, alg)
		rig.register(t, registry.RegisterProcessReq{
			ProcessID:              "gpu-node",
			MaxConcurrency:         4,
			Arch:                   "linux/amd64",
			AllocatableMilliCPU:    4000,
			AllocatableMemoryBytes: 4 * testGiB,
			Devices:                testGPUGroup(4),
		})
		rig.register(t, registry.RegisterProcessReq{
			ProcessID:              "cpu-node",
			MaxConcurrency:         4,
			Arch:                   "linux/amd64",
			AllocatableMilliCPU:    4000,
			AllocatableMemoryBytes: 4 * testGiB,
		})
		for i := 0; i < 3; i++ {
			resp := rig.claim(t, registry.ClaimSlotReq{
				LeaseKey:         fmt.Sprintf("run-1/gpu/e%d", i),
				MilliCPU:         1000,
				MemoryBytes:      testGiB,
				RequestedDevices: gpuRequest(1),
			})
			require.True(t, resp.Granted, "GPU claim %d: %+v", i, resp)
			require.Equal(t, "gpu-node", resp.ProcessID)
		}

		// A small CPU-only claim must avoid the GPU node under spread and prefer it under binpack
		// (the GPU node is 75% full and ScoreCandidate applies the GPU soft penalty).
		cpuOnly := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:    "run-1/cpu/e1",
			MilliCPU:    1000,
			MemoryBytes: testGiB,
		})
		require.True(t, cpuOnly.Granted, "%+v", cpuOnly)
		return cpuOnly.ProcessID
	}

	t.Run("binpack prefers the busy GPU node", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "gpu-node", run(t, wontonsched.ScoringBinPack))
	})
	t.Run("spread avoids the GPU node", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "cpu-node", run(t, wontonsched.ScoringSpread))
	})
	t.Run("zero value falls back to spread", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "cpu-node", run(t, ""))
	})
}

func TestSchedulerAntiStarvationDrainEndToEnd(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "gpu-node",
		MaxConcurrency:         8,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
		Devices:                testGPUGroup(4),
	})

	var activeLeaseIDs []string
	for i := 0; i < 2; i++ {
		resp := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:         fmt.Sprintf("run-1/active/e%d", i),
			MilliCPU:         1000,
			MemoryBytes:      testGiB,
			RequestedDevices: gpuRequest(1),
		})
		require.True(t, resp.Granted, "%+v", resp)
		require.Len(t, resp.DeviceIDs, 1)
		activeLeaseIDs = append(activeLeaseIDs, resp.LeaseID)
	}

	head := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         "run-1/head/e1",
		RunID:            "run-1",
		NodeAddr:         "node.head",
		MilliCPU:         4000,
		MemoryBytes:      4 * testGiB,
		RequestedDevices: gpuRequest(4),
	})
	require.False(t, head.Granted)
	require.True(t, head.Pending)
	assert.Greater(t, head.Rejections.Device, 0, "%+v", head)

	drain := rig.list(t).ActiveDrain
	require.NotNil(t, drain, "a satisfiable head must create a drain reservation")
	assert.Equal(t, "run-1/head/e1", drain.LeaseKey)
	assert.Equal(t, "gpu-node", drain.TargetProcessID)

	newcomers := []string{"run-1/n1/e1", "run-1/n2/e1", "run-1/n3/e1"}
	for _, key := range newcomers {
		rig.clock.Advance(time.Second)
		resp := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:         key,
			MilliCPU:         500,
			MemoryBytes:      testGiB,
			RequestedDevices: gpuRequest(1),
		})
		assert.False(t, resp.Granted, "newcomer %s must be blocked by the active drain: %+v", key, resp)
		assert.True(t, resp.Pending)
		assert.Equal(t, 1, resp.Rejections.ActiveDrain, "newcomer %s must be rejected by active_drain: %+v", key, resp)
	}

	// Release the two 1-GPU leases; the head must then win all four GPUs on its retry.
	for _, leaseID := range activeLeaseIDs {
		rig.release(t, leaseID)
	}
	rig.clock.Advance(time.Second)
	grantedHead := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         "run-1/head/e1",
		RunID:            "run-1",
		NodeAddr:         "node.head",
		MilliCPU:         4000,
		MemoryBytes:      4 * testGiB,
		RequestedDevices: gpuRequest(4),
	})
	require.True(t, grantedHead.Granted, "head must be granted after capacity frees: %+v", grantedHead)
	require.Len(t, grantedHead.DeviceIDs, 4)
	assert.ElementsMatch(t, []string{"GPU-1", "GPU-2", "GPU-3", "GPU-4"}, grantedHead.DeviceIDs)
	assert.Nil(t, rig.list(t).ActiveDrain, "a granted head must clear the reservation")

	// The head now holds every GPU; release it and the queued newcomers place on the freed capacity.
	rig.release(t, grantedHead.LeaseID)
	for _, key := range newcomers {
		rig.clock.Advance(time.Second)
		resp := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:         key,
			MilliCPU:         500,
			MemoryBytes:      testGiB,
			RequestedDevices: gpuRequest(1),
		})
		require.True(t, resp.Granted, "newcomer %s must place after the head releases: %+v", key, resp)
	}
}

func TestSchedulerUnsatisfiableRequestNeverDrains(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "gpu-node",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
		Devices:                testGPUGroup(4),
	})

	huge := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         "run-1/huge/e1",
		MilliCPU:         2000,
		MemoryBytes:      4 * testGiB,
		RequestedDevices: gpuRequest(8),
	})
	require.True(t, huge.Pending, "%+v", huge)
	assert.Greater(t, huge.Rejections.Device, 0, "%+v", huge)
	assert.Contains(t, huge.Reason, "insufficient cluster capacity")
	assert.Nil(t, rig.list(t).ActiveDrain, "an impossible request must never reserve a worker")

	small := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/small/e1", MilliCPU: 500, MemoryBytes: testGiB})
	assert.True(t, small.Granted, "an impossible head must not block other claims: %+v", small)
}

func TestSchedulerQueueCancelClearsDrainReservation(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringBinPack)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "worker-4gpu",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    16000,
		AllocatableMemoryBytes: 16 * testGiB,
		Devices:                testGPUGroup(4),
	})
	for i := 0; i < 2; i++ {
		resp := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:         fmt.Sprintf("run-1/node.a/e%d", i),
			RunID:            "run-1",
			NodeAddr:         "node.a",
			MilliCPU:         1000,
			MemoryBytes:      testGiB,
			RequestedDevices: gpuRequest(1),
		})
		require.True(t, resp.Granted, "%+v", resp)
	}

	const headKey = "run-1/node.a/head"
	head := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         headKey,
		RunID:            "run-1",
		NodeAddr:         "node.a",
		MilliCPU:         1000,
		MemoryBytes:      testGiB,
		RequestedDevices: gpuRequest(4),
	})
	require.True(t, head.Pending, "%+v", head)
	snapshot := rig.list(t)
	require.NotNil(t, snapshot.ActiveDrain)
	require.Len(t, snapshot.PendingQueue, 1)

	cancelled, err := rig.actor.ReleaseSlot(context.Background(), &registry.ReleaseSlotReq{LeaseKey: headKey})
	require.NoError(t, err)
	assert.True(t, cancelled.Released, "cancelling a queued claim must be reported as released")

	snapshot = rig.list(t)
	assert.Empty(t, snapshot.PendingQueue, "the cancelled claim must leave the pending queue")
	assert.Nil(t, snapshot.ActiveDrain, "the cancelled head must not keep a drain reservation")
}

func TestSchedulerDrainClearedOnSuspectOrExpiry(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (*schedulerRig, string) {
		t.Helper()
		rig := newSchedulerRig(t, wontonsched.ScoringSpread)
		rig.register(t, registry.RegisterProcessReq{
			ProcessID:              "gpu-node",
			MaxConcurrency:         8,
			Arch:                   "linux/amd64",
			AllocatableMilliCPU:    8000,
			AllocatableMemoryBytes: 16 * testGiB,
			Devices:                testGPUGroup(4),
		})
		for i := 0; i < 2; i++ {
			resp := rig.claim(t, registry.ClaimSlotReq{
				LeaseKey:         fmt.Sprintf("run-1/active/e%d", i),
				MilliCPU:         1000,
				MemoryBytes:      testGiB,
				RequestedDevices: gpuRequest(1),
			})
			require.True(t, resp.Granted, "%+v", resp)
		}
		head := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:         "run-1/head/e1",
			MilliCPU:         3000,
			MemoryBytes:      3 * testGiB,
			RequestedDevices: gpuRequest(3),
		})
		require.True(t, head.Pending, "%+v", head)
		require.NotNil(t, rig.list(t).ActiveDrain)
		return rig, "run-1/head/e1"
	}

	t.Run("target becomes suspect", func(t *testing.T) {
		t.Parallel()
		rig, _ := setup(t)
		_, err := rig.actor.ReportSuspect(context.Background(), &registry.ReportSuspectReq{ProcessID: "gpu-node", Reason: "dispatch failed"})
		require.NoError(t, err)
		assert.Nil(t, rig.list(t).ActiveDrain, "SUSPECT target must clear the reservation")

		hb, err := rig.actor.Heartbeat(context.Background(), &registry.HeartbeatReq{ProcessID: "gpu-node"})
		require.NoError(t, err)
		require.Equal(t, registry.StatusHealthy, hb.Status)

		resp := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:         "run-1/newcomer/e1",
			MilliCPU:         500,
			MemoryBytes:      testGiB,
			RequestedDevices: gpuRequest(1),
		})
		assert.True(t, resp.Granted, "a recovered worker must accept new leases again: %+v", resp)
	})

	t.Run("reservation expires", func(t *testing.T) {
		t.Parallel()
		rig, _ := setup(t)
		rig.clock.Advance(registry.DefaultDrainReservationTTL + time.Second)

		resp := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:         "run-1/newcomer/e1",
			MilliCPU:         500,
			MemoryBytes:      testGiB,
			RequestedDevices: gpuRequest(1),
		})
		assert.True(t, resp.Granted, "an expired reservation must not wedge the worker: %+v", resp)
		assert.Nil(t, rig.list(t).ActiveDrain)
	})
}

func TestSchedulerConstraintAndArchRejectionsAreCounted(t *testing.T) {
	t.Parallel()

	t.Run("required arch mismatch", func(t *testing.T) {
		t.Parallel()
		rig := newSchedulerRig(t, wontonsched.ScoringSpread)
		rig.register(t, registry.RegisterProcessReq{ProcessID: "amd64-node", MaxConcurrency: 4, Arch: "linux/amd64"})
		resp := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/arm/e1", RequiredArch: "linux/arm64"})
		assert.True(t, resp.Pending, "%+v", resp)
		assert.Equal(t, 1, resp.Rejections.Constraint, "%+v", resp)
		assert.Equal(t, 0, resp.Rejections.CPUMemory)
	})

	t.Run("label constraint mismatch", func(t *testing.T) {
		t.Parallel()
		rig := newSchedulerRig(t, wontonsched.ScoringSpread)
		rig.register(t, registry.RegisterProcessReq{
			ProcessID:      "pool-node",
			MaxConcurrency: 4,
			Arch:           "linux/amd64",
			Attributes:     map[string]string{"meta.pool": "gpu-ci"},
		})
		mismatch := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:    "run-1/constraint/e1",
			Constraints: []wontonsched.Constraint{{LTarget: "meta.pool", Operand: "=", RTarget: "cpu-ci"}},
		})
		assert.True(t, mismatch.Pending, "%+v", mismatch)
		assert.Equal(t, 1, mismatch.Rejections.Constraint, "%+v", mismatch)

		match := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:    "run-1/constraint/e2",
			Constraints: []wontonsched.Constraint{{LTarget: "meta.pool", Operand: "=", RTarget: "gpu-ci"}},
		})
		assert.True(t, match.Granted, "a satisfied constraint must be admitted: %+v", match)
	})

	t.Run("host sandbox disabled", func(t *testing.T) {
		t.Parallel()
		rig := newSchedulerRig(t, wontonsched.ScoringSpread)
		rig.register(t, registry.RegisterProcessReq{ProcessID: "container-only", MaxConcurrency: 4, Arch: "linux/amd64"})
		resp := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/host/e1", RequireHostSandbox: true})
		assert.True(t, resp.Pending, "%+v", resp)
		assert.Equal(t, 1, resp.Rejections.HostDisabled, "%+v", resp)
		assert.Contains(t, resp.Reason, "host sandbox")
	})
}

func TestDeadRecordsAreBoundedAndRetainedForFencing(t *testing.T) {
	t.Parallel()

	killAll := func(t *testing.T, rig *schedulerRig, processIDs []string) {
		t.Helper()
		for _, pid := range processIDs {
			rig.probe.setErr(pid, errors.New("probe failed"))
		}
		rig.clock.Advance(16 * time.Second)
		for i := 0; i < 3; i++ {
			rig.actor.ReminderCall("", nil, "", "")
		}
	}

	deadIDs := func(resp *registry.ListProcessesResp) []string {
		out := make([]string, 0)
		for _, proc := range resp.Processes {
			if proc.Status == registry.StatusDead {
				out = append(out, proc.ProcessID)
			}
		}
		return out
	}

	t.Run("forty dead records collapse to thirty-two newest", func(t *testing.T) {
		t.Parallel()
		rig := newSchedulerRig(t, wontonsched.ScoringSpread)
		ids := make([]string, 0, 40)
		for i := 0; i < 40; i++ {
			pid := fmt.Sprintf("dead-%02d", i)
			ids = append(ids, pid)
			rig.register(t, registry.RegisterProcessReq{ProcessID: pid, MaxConcurrency: 1, Arch: "linux/amd64"})
		}
		killAll(t, rig, ids)

		// The sweep that marks records DEAD must not evict the records it just marked: a late
		// heartbeat from the oldest of them still observes DEAD + fence before any retention pass.
		hb, err := rig.actor.Heartbeat(context.Background(), &registry.HeartbeatReq{ProcessID: "dead-00"})
		require.NoError(t, err)
		assert.Equal(t, registry.StatusDead, hb.Status)
		assert.True(t, hb.FenceRequired, "a just-marked DEAD record must still fence a late heartbeat")

		rig.clock.Advance(time.Second)
		rig.register(t, registry.RegisterProcessReq{ProcessID: "live-1", MaxConcurrency: 1, Arch: "linux/amd64"})

		remaining := deadIDs(rig.list(t))
		require.Len(t, remaining, registry.MaxDeadRecords)
		for _, evicted := range []string{"dead-00", "dead-07"} {
			assert.NotContains(t, remaining, evicted)
		}
		assert.Contains(t, remaining, "dead-08")
		assert.Contains(t, remaining, "dead-39")
	})

	t.Run("older than retention is evicted while fresh dead survives", func(t *testing.T) {
		t.Parallel()
		rig := newSchedulerRig(t, wontonsched.ScoringSpread)
		rig.register(t, registry.RegisterProcessReq{ProcessID: "stale-node", MaxConcurrency: 1, Arch: "linux/amd64"})
		rig.register(t, registry.RegisterProcessReq{ProcessID: "fresh-node", MaxConcurrency: 1, Arch: "linux/amd64"})
		killAll(t, rig, []string{"stale-node"})
		require.Contains(t, deadIDs(rig.list(t)), "stale-node")

		rig.clock.Advance(registry.DeadRecordRetention + time.Hour)
		killAll(t, rig, []string{"fresh-node"})

		remaining := deadIDs(rig.list(t))
		assert.NotContains(t, remaining, "stale-node", "a >24h DEAD record must be evicted")
		assert.Contains(t, remaining, "fresh-node")

		rig.clock.Advance(5 * time.Minute)
		hb, err := rig.actor.Heartbeat(context.Background(), &registry.HeartbeatReq{ProcessID: "fresh-node"})
		require.NoError(t, err)
		assert.Equal(t, registry.StatusDead, hb.Status)
		assert.True(t, hb.FenceRequired, "a recently dead worker must still fence a late heartbeat")
	})
}

// TestSchedulerWireNames pins the additive snake_case wire contract used by slice 067.
func TestSchedulerWireNames(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(registry.ClaimSlotResp{
		Granted:         false,
		Pending:         true,
		RetryAfter:      registry.DefaultPendingClaimTTL,
		Rejections:      registry.PlacementRejections{CPUMemory: 2, Device: 1, ActiveDrain: 1},
		PendingQueueLen: 1,
		Reason:          "queued: no fit",
		MilliCPU:        3000,
		MemoryBytes:     3 * testGiB,
		RunID:           "run-1",
		NodeAddr:        "node.a",
	})
	require.NoError(t, err)
	var keys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &keys))
	for _, key := range []string{"pending", "retry_after", "rejections", "pending_queue_len", "milli_cpu", "memory_bytes", "run_id", "node_addr"} {
		_, ok := keys[key]
		assert.True(t, ok, "ClaimSlotResp must expose %q: %s", key, raw)
	}
	var rejections map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(keys["rejections"], &rejections))
	for _, key := range []string{"cpu_memory", "device", "active_drain"} {
		_, ok := rejections[key]
		assert.True(t, ok, "PlacementRejections must expose %q: %s", key, raw)
	}
	assert.JSONEq(t, "2", string(rejections["cpu_memory"]))

	listRaw, err := json.Marshal(registry.ListProcessesResp{
		Processes: []registry.ProcessRecord{},
		PendingQueue: []registry.PendingClaim{{
			LeaseKey:    "run-1/node.a/e1",
			RequestedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		}},
		ActiveDrain: &registry.DrainReservation{LeaseKey: "run-1/node.a/e1", TargetProcessID: "proc-1"},
	})
	require.NoError(t, err)
	keys = nil
	require.NoError(t, json.Unmarshal(listRaw, &keys))
	for _, key := range []string{"pending_queue", "active_drain"} {
		_, ok := keys[key]
		assert.True(t, ok, "ListProcessesResp must expose %q: %s", key, listRaw)
	}
	var pendingEntries []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(keys["pending_queue"], &pendingEntries))
	require.Len(t, pendingEntries, 1)
	for _, key := range []string{"lease_key", "requested_at", "last_attempt_at", "attempts", "last_rejections", "milli_cpu", "memory_bytes"} {
		_, ok := pendingEntries[0][key]
		assert.True(t, ok, "PendingClaim must expose %q: %s", key, listRaw)
	}
	var drain map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(keys["active_drain"], &drain))
	for _, key := range []string{"lease_key", "target_process_id", "reserved_at", "milli_cpu", "memory_bytes"} {
		_, ok := drain[key]
		assert.True(t, ok, "DrainReservation must expose %q: %s", key, listRaw)
	}
}

// persistedDeadIDs reads the DEAD records straight out of the persisted actor document, so a test
// can prove a sweep PERSISTED its retention prune instead of only mutating an in-memory clone.
func persistedDeadIDs(t *testing.T, sm *memoryStateManager) []string {
	t.Helper()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for _, raw := range sm.persisted {
		var doc struct {
			Domain struct {
				Processes map[string]struct {
					Status string `json:"status"`
				} `json:"processes"`
			} `json:"domain"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil || doc.Domain.Processes == nil {
			continue
		}
		out := make([]string, 0, len(doc.Domain.Processes))
		for id, proc := range doc.Domain.Processes {
			if proc.Status == string(registry.StatusDead) {
				out = append(out, id)
			}
		}
		sort.Strings(out)
		return out
	}
	return nil
}

// reopenRegistryActor rehydrates a second actor from the SAME state manager to prove what the
// first actor actually persisted.
func reopenRegistryActor(t *testing.T, rig *schedulerRig) *genregistry.ProcessRegistryActor {
	t.Helper()
	reopened := genregistry.NewProcessRegistryActor(genregistry.Options{
		Prober:         rig.probe,
		DeadNotifier:   &fakeDeadNotifier{},
		Clock:          rig.clock.Now,
		Now:            rig.clock.Now,
		SchedulerAlg:   wontonsched.ScoringSpread,
		SuspectTimeout: 15 * time.Second,
		ProbeInterval:  3 * time.Second,
		DeadThreshold:  3,
	})
	reopened.SetID(registry.GlobalActorID)
	reopened.SetStateManager(rig.sm)
	return reopened
}

// TestSchedulerBinPackKeepsCPUOnlyWorkloadsOffIdleGPUWorkers is the blueprint §4 mandated default
// scenario: small CPU-only workloads pack onto the CPU-only worker while an IDLE four-GPU worker
// is left untouched, because the GPU soft-avoidance penalty outweighs binpack's packing gain.
func TestSchedulerBinPackKeepsCPUOnlyWorkloadsOffIdleGPUWorkers(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringBinPack)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "cpu-only",
		MaxConcurrency:         8,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
	})
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "gpu-idle",
		MaxConcurrency:         8,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
		Devices:                testGPUGroup(4),
	})

	for i := 0; i < 3; i++ {
		resp := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:    fmt.Sprintf("run-1/cpu/e%d", i),
			MilliCPU:    1000,
			MemoryBytes: testGiB,
		})
		require.True(t, resp.Granted, "CPU-only claim %d: %+v", i, resp)
		assert.Equal(t, "cpu-only", resp.ProcessID,
			"binpack must not pack CPU-only work onto an idle GPU worker: %+v", resp)
	}

	for _, proc := range rig.list(t).Processes {
		if proc.ProcessID == "gpu-idle" {
			assert.Zero(t, proc.ActiveSlots, "the idle GPU worker must stay untouched: %+v", proc)
		}
	}
}

// TestSchedulerBinPackAndSpreadPickDifferentWorkers proves the configured strategy is observable:
// with two identical CPU workers the second claim returns to the fuller worker under binpack and to
// the empty one under spread.
func TestSchedulerBinPackAndSpreadPickDifferentWorkers(t *testing.T) {
	t.Parallel()

	secondClaimTarget := func(t *testing.T, alg wontonsched.ScoringStrategy) string {
		t.Helper()
		rig := newSchedulerRig(t, alg)
		for _, pid := range []string{"cpu-a", "cpu-b"} {
			rig.register(t, registry.RegisterProcessReq{
				ProcessID:              pid,
				MaxConcurrency:         4,
				Arch:                   "linux/amd64",
				AllocatableMilliCPU:    4000,
				AllocatableMemoryBytes: 4 * testGiB,
			})
		}
		first := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/e1", MilliCPU: 1000, MemoryBytes: testGiB})
		require.True(t, first.Granted, "%+v", first)
		require.Equal(t, "cpu-a", first.ProcessID, "an idle tie breaks on the lowest process id")
		second := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/e2", MilliCPU: 1000, MemoryBytes: testGiB})
		require.True(t, second.Granted, "%+v", second)
		return second.ProcessID
	}

	t.Run("binpack refills the fuller worker", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "cpu-a", secondClaimTarget(t, wontonsched.ScoringBinPack))
	})
	t.Run("spread prefers the empty worker", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "cpu-b", secondClaimTarget(t, wontonsched.ScoringSpread))
	})
	t.Run("zero value falls back to spread", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "cpu-b", secondClaimTarget(t, ""))
	})
}

// TestSchedulerDrainFollowsOldestSatisfiableClaim pins blueprint §3.2: an impossible claim at the
// head of the FIFO must not monopolize drain eligibility, so a later satisfiable-but-blocked claim
// still gets the reservation and newcomers stay blocked behind it.
func TestSchedulerDrainFollowsOldestSatisfiableClaim(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "gpu-node",
		MaxConcurrency:         8,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
		Devices:                testGPUGroup(4),
	})

	var activeLeaseIDs []string
	for i := 0; i < 2; i++ {
		resp := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:         fmt.Sprintf("run-1/active/e%d", i),
			MilliCPU:         1000,
			MemoryBytes:      testGiB,
			RequestedDevices: gpuRequest(1),
		})
		require.True(t, resp.Granted, "%+v", resp)
		activeLeaseIDs = append(activeLeaseIDs, resp.LeaseID)
	}

	const (
		impossibleKey = "run-1/impossible/e1"
		headKey       = "run-1/head/e1"
	)
	impossible := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         impossibleKey,
		RunID:            "run-1",
		MilliCPU:         2000,
		MemoryBytes:      4 * testGiB,
		RequestedDevices: gpuRequest(8),
	})
	require.True(t, impossible.Pending, "%+v", impossible)
	assert.Nil(t, rig.list(t).ActiveDrain, "a claim no worker can ever host must not reserve a worker")

	rig.clock.Advance(time.Second)

	blockedHead := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         headKey,
		RunID:            "run-1",
		MilliCPU:         4000,
		MemoryBytes:      4 * testGiB,
		RequestedDevices: gpuRequest(4),
	})
	require.True(t, blockedHead.Pending, "%+v", blockedHead)
	snapshot := rig.list(t)
	require.Len(t, snapshot.PendingQueue, 2)
	require.Equal(t, impossibleKey, snapshot.PendingQueue[0].LeaseKey, "the impossible claim stays older")
	require.NotNil(t, snapshot.ActiveDrain, "the satisfiable claim must own the reservation")
	assert.Equal(t, headKey, snapshot.ActiveDrain.LeaseKey)
	assert.Equal(t, "gpu-node", snapshot.ActiveDrain.TargetProcessID)

	for _, key := range []string{"run-1/n1/e1", "run-1/n2/e1", "run-1/n3/e1"} {
		rig.clock.Advance(time.Second)
		newcomer := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:         key,
			MilliCPU:         500,
			MemoryBytes:      testGiB,
			RequestedDevices: gpuRequest(1),
		})
		require.False(t, newcomer.Granted, "newcomer %s must wait behind the satisfiable head: %+v", key, newcomer)
		assert.Equal(t, 1, newcomer.Rejections.ActiveDrain, "newcomer %s: %+v", key, newcomer)
	}

	for _, leaseID := range activeLeaseIDs {
		rig.release(t, leaseID)
	}
	rig.clock.Advance(time.Second)
	grantedHead := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         headKey,
		RunID:            "run-1",
		MilliCPU:         4000,
		MemoryBytes:      4 * testGiB,
		RequestedDevices: gpuRequest(4),
	})
	require.True(t, grantedHead.Granted, "the satisfiable head must win the released capacity: %+v", grantedHead)
	assert.ElementsMatch(t, []string{"GPU-1", "GPU-2", "GPU-3", "GPU-4"}, grantedHead.DeviceIDs)
	assert.Nil(t, rig.list(t).ActiveDrain)
}

// TestSchedulerDrainTargetPrefersHighestStaticAffinity pins blueprint §3.2's "按最高静态亲和度挑定":
// the queued claim's affinities participate in drain-target selection, so a higher-affinity worker
// is reserved even when it sorts last by process id.
func TestSchedulerDrainTargetPrefersHighestStaticAffinity(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "aaa-node",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    4000,
		AllocatableMemoryBytes: 4 * testGiB,
		Attributes:             map[string]string{"meta.pool": "cpu-ci"},
	})
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "zzz-node",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    4000,
		AllocatableMemoryBytes: 4 * testGiB,
		Attributes:             map[string]string{"meta.pool": "gpu-ci"},
	})
	for _, key := range []string{"run-1/busy-a/e1", "run-1/busy-z/e1"} {
		busy := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:    key,
			MilliCPU:    3000,
			MemoryBytes: 3 * testGiB,
		})
		require.True(t, busy.Granted, "%+v", busy)
	}

	head := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:    "run-1/head/e1",
		MilliCPU:    2000,
		MemoryBytes: 2 * testGiB,
		Affinities: []wontonsched.Affinity{{
			Constraint: wontonsched.Constraint{LTarget: "meta.pool", Operand: "=", RTarget: "gpu-ci"},
			Weight:     100,
		}},
	})
	require.True(t, head.Pending, "%+v", head)
	drain := rig.list(t).ActiveDrain
	require.NotNil(t, drain, "a satisfiable head must reserve a worker")
	assert.Equal(t, "zzz-node", drain.TargetProcessID,
		"the higher-affinity worker must win even though it sorts last")
	assert.Equal(t, int64(2000), drain.MilliCPU)
	assert.Equal(t, 2*testGiB, drain.MemoryBytes)
}

// TestSchedulerSweepSuspectTransitionClearsDrain proves the reminder-driven HEALTHY->SUSPECT
// transition (not just ReportSuspect) clears the reservation and that a later probe recovery never
// revives it.
func TestSchedulerSweepSuspectTransitionClearsDrain(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "gpu-node",
		MaxConcurrency:         8,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
		Devices:                testGPUGroup(4),
	})
	for i := 0; i < 2; i++ {
		active := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:         fmt.Sprintf("run-1/active/e%d", i),
			MilliCPU:         1000,
			MemoryBytes:      testGiB,
			RequestedDevices: gpuRequest(1),
		})
		require.True(t, active.Granted, "%+v", active)
	}
	head := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         "run-1/head/e1",
		MilliCPU:         4000,
		MemoryBytes:      4 * testGiB,
		RequestedDevices: gpuRequest(4),
	})
	require.True(t, head.Pending, "%+v", head)
	require.NotNil(t, rig.list(t).ActiveDrain)

	// Silence + failing probe: the sweep itself moves the worker HEALTHY -> SUSPECT.
	rig.probe.setErr("gpu-node", errors.New("ping timeout"))
	rig.clock.Advance(16 * time.Second)
	rig.actor.ReminderCall("", nil, "", "")
	snapshot := rig.list(t)
	require.Len(t, snapshot.Processes, 1)
	require.Equal(t, registry.StatusSuspect, snapshot.Processes[0].Status)
	assert.Nil(t, snapshot.ActiveDrain, "the sweep's SUSPECT transition must clear the reservation")

	// A successful probe restores HEALTHY; the reservation must NOT come back by itself.
	rig.probe.setErr("gpu-node", nil)
	rig.clock.Advance(3 * time.Second)
	rig.actor.ReminderCall("", nil, "", "")
	snapshot = rig.list(t)
	require.Len(t, snapshot.Processes, 1)
	require.Equal(t, registry.StatusHealthy, snapshot.Processes[0].Status)
	assert.Nil(t, snapshot.ActiveDrain, "a probe recovery must not revive the stale reservation")

	newcomer := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         "run-1/newcomer/e1",
		MilliCPU:         500,
		MemoryBytes:      testGiB,
		RequestedDevices: gpuRequest(1),
	})
	assert.True(t, newcomer.Granted, "a stale drain must not block the recovered worker: %+v", newcomer)
	assert.Zero(t, newcomer.Rejections.ActiveDrain)
}

// TestSchedulerSameKeyRetryRebuildsReservationFromCurrentDemand pins the repair for a same-key
// retry: the whole reservation is rebuilt from the CURRENT queue entry, and it is cleared outright
// when the revised demand no longer fits any single worker.
func TestSchedulerSameKeyRetryRebuildsReservationFromCurrentDemand(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "gpu-node",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    4000,
		AllocatableMemoryBytes: 4 * testGiB,
		Devices:                testGPUGroup(4),
	})
	busy := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         "run-1/busy/e1",
		MilliCPU:         3500,
		MemoryBytes:      (7 * testGiB) / 2,
		RequestedDevices: gpuRequest(1),
	})
	require.True(t, busy.Granted, "%+v", busy)

	const headKey = "run-1/head/e1"
	head := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:    headKey,
		MilliCPU:    1000,
		MemoryBytes: testGiB,
	})
	require.True(t, head.Pending, "%+v", head)
	first := rig.list(t).ActiveDrain
	require.NotNil(t, first)
	require.Equal(t, headKey, first.LeaseKey)
	require.Equal(t, int64(1000), first.MilliCPU)
	requestedAt := rig.list(t).PendingQueue[0].RequestedAt

	// Same key, larger but still satisfiable demand: the reservation follows the new demand.
	rig.clock.Advance(time.Second)
	regrown := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:    headKey,
		MilliCPU:    2000,
		MemoryBytes: 2 * testGiB,
	})
	require.True(t, regrown.Pending, "%+v", regrown)
	rebuilt := rig.list(t).ActiveDrain
	require.NotNil(t, rebuilt)
	assert.Equal(t, int64(2000), rebuilt.MilliCPU, "the reservation must track the revised demand")
	assert.Equal(t, 2*testGiB, rebuilt.MemoryBytes)
	assert.Equal(t, "gpu-node", rebuilt.TargetProcessID)
	assert.Equal(t, requestedAt, rig.list(t).PendingQueue[0].RequestedAt, "FIFO age must survive a retry")

	// Same key, demand beyond the worker's whole capacity: no target fits, so the stale
	// reservation must be dropped instead of surviving with obsolete numbers.
	rig.clock.Advance(time.Second)
	impossible := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:    headKey,
		MilliCPU:    8000,
		MemoryBytes: 8 * testGiB,
	})
	require.True(t, impossible.Pending, "%+v", impossible)
	assert.Nil(t, rig.list(t).ActiveDrain, "a reservation whose claim no longer fits must be cleared")
}

// TestSchedulerRetryCadenceRenewsReservationInsideTTL pins the production retry cadence: an on-time
// retry at the advertised retry_after and a slightly delayed retry both renew the reservation and
// keep the claim's FIFO age, while a retry past the pending TTL lets newcomers take the capacity.
func TestSchedulerRetryCadenceRenewsReservationInsideTTL(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "gpu-node",
		MaxConcurrency:         8,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
		Devices:                testGPUGroup(4),
	})
	var activeLeaseIDs []string
	for i := 0; i < 2; i++ {
		active := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:         fmt.Sprintf("run-1/active/e%d", i),
			MilliCPU:         1000,
			MemoryBytes:      testGiB,
			RequestedDevices: gpuRequest(1),
		})
		require.True(t, active.Granted, "%+v", active)
		activeLeaseIDs = append(activeLeaseIDs, active.LeaseID)
	}

	const headKey = "run-1/head/e1"
	headReq := registry.ClaimSlotReq{
		LeaseKey:         headKey,
		RunID:            "run-1",
		MilliCPU:         4000,
		MemoryBytes:      4 * testGiB,
		RequestedDevices: gpuRequest(4),
	}
	head := rig.claim(t, headReq)
	require.True(t, head.Pending, "%+v", head)
	require.Equal(t, registry.DefaultClaimRetryInterval, head.RetryAfter)
	require.Less(t, head.RetryAfter, registry.DefaultPendingClaimTTL,
		"the advertised retry must fire strictly inside the pending TTL")
	reservedAt := rig.list(t).ActiveDrain.ReservedAt
	requestedAt := rig.list(t).PendingQueue[0].RequestedAt

	// On-time retry exactly at retry_after: the reservation is renewed before it expires.
	rig.clock.Advance(head.RetryAfter)
	onTime := rig.claim(t, headReq)
	require.True(t, onTime.Pending, "%+v", onTime)
	drain := rig.list(t).ActiveDrain
	require.NotNil(t, drain, "an on-time retry must renew the reservation")
	assert.True(t, drain.ReservedAt.After(reservedAt), "the renewal must refresh reserved_at")
	newcomer := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         "run-1/n1/e1",
		MilliCPU:         500,
		MemoryBytes:      testGiB,
		RequestedDevices: gpuRequest(1),
	})
	assert.Equal(t, 1, newcomer.Rejections.ActiveDrain, "newcomers stay behind the renewed head: %+v", newcomer)

	// Slightly delayed retry, still inside the renewed TTL: FIFO age and reservation survive.
	rig.clock.Advance(delayedRetryGap())
	delayed := rig.claim(t, headReq)
	require.True(t, delayed.Pending, "%+v", delayed)
	snapshot := rig.list(t)
	require.NotNil(t, snapshot.ActiveDrain, "a slightly delayed retry must still hold the reservation")
	require.Len(t, snapshot.PendingQueue, 2)
	assert.Equal(t, headKey, snapshot.PendingQueue[0].LeaseKey, "a retry must preserve FIFO position")
	assert.Equal(t, requestedAt, snapshot.PendingQueue[0].RequestedAt, "a retry must preserve FIFO age")
	assert.Equal(t, 3, snapshot.PendingQueue[0].Attempts)

	// A caller that stops retrying no longer forfeits its claim: the drain reservation expires,
	// a newcomer may take spare capacity, but the queued head keeps its FIFO position until it is
	// granted or explicitly released.
	rig.clock.Advance(delayedRetryGap() + 2*time.Second)
	taker := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         "run-1/n2/e1",
		MilliCPU:         500,
		MemoryBytes:      testGiB,
		RequestedDevices: gpuRequest(1),
	})
	require.True(t, taker.Granted, "spare capacity must remain usable after the reservation expires: %+v", taker)
	snapshot = rig.list(t)
	require.Len(t, snapshot.PendingQueue, 2, "queued claims keep their positions past the reservation TTL")
	assert.Equal(t, headKey, snapshot.PendingQueue[0].LeaseKey)
	assert.Nil(t, snapshot.ActiveDrain)

	for _, leaseID := range append(activeLeaseIDs, taker.LeaseID) {
		rig.release(t, leaseID)
	}
	late := rig.claim(t, headReq)
	require.True(t, late.Granted, "the head must place once real capacity frees: %+v", late)
}

// delayedRetryGap is the largest retry delay that still lands inside an already-renewed
// reservation: just under the pending TTL.
func delayedRetryGap() time.Duration {
	return registry.DefaultPendingClaimTTL - time.Second
}

// TestSchedulerPruneOnlySweepAndRestoreArePersisted pins the repair for a prune-only liveness
// sweep: the retention eviction is persisted even when the sweep performs no status transition and
// no probe, and restored state is reconciled when it is loaded again.
func TestSchedulerPruneOnlySweepAndRestoreArePersisted(t *testing.T) {
	t.Parallel()

	registerAndKillForty := func(t *testing.T) *schedulerRig {
		t.Helper()
		rig := newSchedulerRig(t, wontonsched.ScoringSpread)
		ids := make([]string, 0, 40)
		for i := 0; i < 40; i++ {
			pid := fmt.Sprintf("dead-%02d", i)
			ids = append(ids, pid)
			rig.register(t, registry.RegisterProcessReq{ProcessID: pid, MaxConcurrency: 1, Arch: "linux/amd64"})
		}
		for _, pid := range ids {
			rig.probe.setErr(pid, errors.New("probe failed"))
		}
		rig.clock.Advance(16 * time.Second)
		for i := 0; i < 3; i++ {
			rig.actor.ReminderCall("", nil, "", "")
		}
		require.Len(t, persistedDeadIDs(t, rig.sm), 40, "the marking sweep must persist every DEAD record")
		return rig
	}

	t.Run("idle sweep persists its own prune", func(t *testing.T) {
		t.Parallel()
		rig := registerAndKillForty(t)

		savesBefore := rig.sm.SaveCount()
		rig.actor.ReminderCall("", nil, "", "")
		assert.Greater(t, rig.sm.SaveCount(), savesBefore,
			"a sweep that only pruned DEAD records must still persist")

		persisted := persistedDeadIDs(t, rig.sm)
		require.Len(t, persisted, registry.MaxDeadRecords, "the eviction must be persisted, not just staged")
		assert.NotContains(t, persisted, "dead-00")
		assert.Contains(t, persisted, "dead-39")
	})

	t.Run("restored state is reconciled on reopen", func(t *testing.T) {
		t.Parallel()
		rig := registerAndKillForty(t)

		reopened := reopenRegistryActor(t, rig)
		resp, err := reopened.ListProcesses(context.Background(), &registry.ListProcessesReq{})
		require.NoError(t, err)
		dead := 0
		for _, proc := range resp.Processes {
			if proc.Status == registry.StatusDead {
				dead++
			}
		}
		require.Equal(t, registry.MaxDeadRecords, dead, "a restore must not expose over-cap DEAD records")

		persisted := persistedDeadIDs(t, rig.sm)
		require.Len(t, persisted, registry.MaxDeadRecords,
			"the restore-time reconciliation must be persisted for the next load")
	})
}

// TestSchedulerFunnelCountsFirstFailureOncePerWorker proves the eight-dimension funnel is ordered and
// that each worker contributes exactly ONE counter — its earliest failing dimension — even when it
// fails several. Separate single-worker fixtures cannot detect a reordered funnel or double counting.
func TestSchedulerFunnelCountsFirstFailureOncePerWorker(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	// unhealthy + host-disabled + arch/constraint + capacity: only unhealthy_or_dead may count.
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:      "w-unhealthy",
		MaxConcurrency: 1,
		Arch:           "linux/arm64",
	})
	// host-disabled + arch mismatch + constraint mismatch: only host_disabled may count.
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:      "w-nohost",
		MaxConcurrency: 4,
		Arch:           "linux/arm64",
		Attributes:     map[string]string{"meta.pool": "other"},
	})
	// arch mismatch + constraint mismatch: only constraint may count.
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-arch",
		MaxConcurrency:         4,
		Arch:                   "linux/arm64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
		Attributes:             map[string]string{"meta.pool": "ci"},
		AllowHostSandbox:       true,
		Devices:                testGPUGroup(4),
	})
	// full concurrency AND tiny capacity: only cpu_memory may count.
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-crowded",
		MaxConcurrency:         1,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    1000,
		AllocatableMemoryBytes: testGiB,
		Attributes:             map[string]string{"meta.pool": "ci", "meta.slot": "one"},
		AllowHostSandbox:       true,
		Devices:                testGPUGroup(4),
	})
	// roomy but no devices: only device may count.
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-nogpu",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
		Attributes:             map[string]string{"meta.pool": "ci"},
		AllowHostSandbox:       true,
	})
	// the drain target: roomy + 4 GPUs.
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-reserved",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
		Attributes:             map[string]string{"meta.pool": "ci", "meta.slot": "reserved"},
		AllowHostSandbox:       true,
		Devices:                testGPUGroup(4),
	})

	// Occupy the crowded worker's single slot.
	crowded := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         "run-1/crowded/e1",
		MilliCPU:         500,
		MemoryBytes:      testGiB,
		RequestedDevices: gpuRequest(1),
		Constraints:      []wontonsched.Constraint{{LTarget: "meta.slot", Operand: "=", RTarget: "one"}},
	})
	require.True(t, crowded.Granted, "%+v", crowded)
	require.Equal(t, "w-crowded", crowded.ProcessID)
	// Occupy two of the drain target's four GPUs.
	for i := 0; i < 2; i++ {
		held := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:         fmt.Sprintf("run-1/reserved/e%d", i),
			MilliCPU:         1000,
			MemoryBytes:      testGiB,
			RequestedDevices: gpuRequest(1),
			Constraints:      []wontonsched.Constraint{{LTarget: "meta.slot", Operand: "=", RTarget: "reserved"}},
		})
		require.True(t, held.Granted, "%+v", held)
		require.Equal(t, "w-reserved", held.ProcessID)
	}
	if _, err := rig.actor.ReportSuspect(context.Background(), &registry.ReportSuspectReq{
		ProcessID: "w-unhealthy",
		Reason:    "probe timeout",
	}); err != nil {
		require.NoError(t, err)
	}

	// A blocked-but-satisfiable head owns the drain reservation on w-reserved.
	head := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:           "run-1/head/e1",
		RunID:              "run-1",
		MilliCPU:           4000,
		MemoryBytes:        4 * testGiB,
		RequestedDevices:   gpuRequest(4),
		RequiredArch:       "linux/amd64",
		RequireHostSandbox: true,
		Constraints:        []wontonsched.Constraint{{LTarget: "meta.pool", Operand: "=", RTarget: "ci"}},
	})
	require.True(t, head.Pending, "%+v", head)
	require.NotNil(t, rig.list(t).ActiveDrain)
	require.Equal(t, "w-reserved", rig.list(t).ActiveDrain.TargetProcessID)

	rig.clock.Advance(time.Second)
	probe := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:           "run-1/probe/e1",
		MilliCPU:           500,
		MemoryBytes:        testGiB,
		RequestedDevices:   gpuRequest(1),
		RequiredArch:       "linux/amd64",
		RequireHostSandbox: true,
		Constraints:        []wontonsched.Constraint{{LTarget: "meta.pool", Operand: "=", RTarget: "ci"}},
	})
	require.False(t, probe.Granted, "%+v", probe)
	require.True(t, probe.Pending, "%+v", probe)
	assert.Equal(t, registry.PlacementRejections{
		UnhealthyOrDead: 1,
		HostDisabled:    1,
		Constraint:      1,
		CPUMemory:       1,
		Device:          1,
		ActiveDrain:     1,
	}, probe.Rejections, "each worker must count exactly once, in funnel order")
	assert.Contains(t, probe.Reason,
		"unhealthy_or_dead=1 host_disabled=1 unsupported_executor=0 tainted=0 constraint=1 cpu_memory=1 device=1 active_drain=1",
		"the funnel summary must report the ordered counters: %s", probe.Reason)
}

// TestSchedulerRetriedPendingClaimKeepsFIFOPosition pins FR-005/FR-010's idempotent queue update:
// re-claiming a still-pending key refreshes its retry metadata in place — one entry, unchanged
// arrival time and FIFO position, incremented attempts, and the latest rejection counts.
func TestSchedulerRetriedPendingClaimKeepsFIFOPosition(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "tiny",
		MaxConcurrency:         2,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    1000,
		AllocatableMemoryBytes: testGiB,
	})

	const firstKey, secondKey = "run-1/a/e1", "run-1/b/e1"
	first := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:     firstKey,
		MilliCPU:     8000,
		MemoryBytes:  8 * testGiB,
		RequiredArch: "linux/arm64",
	})
	require.True(t, first.Pending, "%+v", first)
	assert.Equal(t, 1, first.Rejections.Constraint, "%+v", first)
	requestedAt := rig.list(t).PendingQueue[0].RequestedAt

	rig.clock.Advance(time.Second)
	second := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:    secondKey,
		MilliCPU:    8000,
		MemoryBytes: 8 * testGiB,
	})
	require.True(t, second.Pending, "%+v", second)
	assert.Equal(t, 1, second.Rejections.CPUMemory, "%+v", second)

	rig.clock.Advance(time.Second)
	retried := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:    firstKey,
		MilliCPU:    8000,
		MemoryBytes: 8 * testGiB,
	})
	require.True(t, retried.Pending, "%+v", retried)
	assert.Equal(t, 2, retried.PendingQueueLen, "a retry must not add a second queue entry")
	assert.Equal(t, 1, retried.Rejections.CPUMemory, "%+v", retried)
	assert.Zero(t, retried.Rejections.Constraint, "the latest rejection counts must replace the old ones")

	snapshot := rig.list(t)
	require.Len(t, snapshot.PendingQueue, 2)
	assert.Equal(t, firstKey, snapshot.PendingQueue[0].LeaseKey, "the retried claim keeps its FIFO position")
	assert.Equal(t, requestedAt, snapshot.PendingQueue[0].RequestedAt, "a retry must preserve the arrival time")
	assert.Equal(t, requestedAt.Add(2*time.Second), snapshot.PendingQueue[0].LastAttemptAt)
	assert.Equal(t, 2, snapshot.PendingQueue[0].Attempts)
	assert.Equal(t, secondKey, snapshot.PendingQueue[1].LeaseKey)
	assert.Equal(t, 1, snapshot.PendingQueue[1].Attempts)
}

// stripLegacyLeaseDemand rewrites the persisted registry document so every lease looks like a
// pre-066 record: no milli_cpu and no memory_bytes. This is the exact shape an upgraded control
// plane reads back after a restart.
func stripLegacyLeaseDemand(t *testing.T, sm *memoryStateManager) int {
	t.Helper()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	stripped := 0
	for name, raw := range sm.persisted {
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			continue
		}
		domain, ok := doc["domain"].(map[string]any)
		if !ok {
			continue
		}
		leases, ok := domain["leases"].(map[string]any)
		if !ok {
			continue
		}
		for _, entry := range leases {
			lease, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			delete(lease, "milli_cpu")
			delete(lease, "memory_bytes")
			stripped++
		}
		updated, err := json.Marshal(doc)
		require.NoError(t, err)
		sm.persisted[name] = updated
	}
	return stripped
}

// TestSchedulerDrainTargetPrefersAffinityOverGPUAvoidancePenalty pins blueprint §3.2: the drain
// target is the feasible worker with the HIGHEST STATIC AFFINITY. Affinity must be the primary
// key, not an additive bonus, because ScoreCandidate's GPU soft-avoidance penalty (0.5) dwarfs any
// scaled affinity term and would otherwise hand the reservation to a lower-affinity worker.
func TestSchedulerDrainTargetPrefersAffinityOverGPUAvoidancePenalty(t *testing.T) {
	t.Parallel()

	t.Run("high-affinity GPU target wins for a CPU-only head", func(t *testing.T) {
		t.Parallel()

		rig := newSchedulerRig(t, wontonsched.ScoringSpread)
		rig.register(t, registry.RegisterProcessReq{
			ProcessID:              "aaa-cpu",
			MaxConcurrency:         2,
			Arch:                   "linux/amd64",
			AllocatableMilliCPU:    1000,
			AllocatableMemoryBytes: 2 * testGiB,
			Attributes:             map[string]string{"meta.pool": "cpu-ci"},
		})
		rig.register(t, registry.RegisterProcessReq{
			ProcessID:              "zzz-gpu",
			MaxConcurrency:         2,
			Arch:                   "linux/amd64",
			AllocatableMilliCPU:    1000,
			AllocatableMemoryBytes: 2 * testGiB,
			Devices:                testGPUGroup(4),
			Attributes:             map[string]string{"meta.pool": "gpu-ci"},
		})
		for _, key := range []string{"run-fill/a/e1", "run-fill/z/e1"} {
			fill := rig.claim(t, registry.ClaimSlotReq{
				LeaseKey:    key,
				MilliCPU:    600,
				MemoryBytes: testGiB,
			})
			require.True(t, fill.Granted, "%+v", fill)
		}

		head := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:    "run-1/head/e1",
			MilliCPU:    500,
			MemoryBytes: testGiB,
			Affinities: []wontonsched.Affinity{{
				Constraint: wontonsched.Constraint{LTarget: "meta.pool", Operand: "=", RTarget: "gpu-ci"},
				Weight:     100,
			}},
		})
		require.True(t, head.Pending, "%+v", head)

		drain := rig.list(t).ActiveDrain
		require.NotNil(t, drain, "a satisfiable CPU-only head must reserve a worker")
		assert.Equal(t, "zzz-gpu", drain.TargetProcessID,
			"the highest-static-affinity target must win even though the GPU soft-avoidance penalty makes it score lower")
	})

	t.Run("equal affinity falls back to ScoreCandidate", func(t *testing.T) {
		t.Parallel()

		rig := newSchedulerRig(t, wontonsched.ScoringSpread)
		rig.register(t, registry.RegisterProcessReq{
			ProcessID:              "aaa-gpu",
			MaxConcurrency:         2,
			Arch:                   "linux/amd64",
			AllocatableMilliCPU:    1000,
			AllocatableMemoryBytes: 2 * testGiB,
			Devices:                testGPUGroup(4),
			Attributes:             map[string]string{"meta.pool": "other"},
		})
		rig.register(t, registry.RegisterProcessReq{
			ProcessID:              "zzz-cpu",
			MaxConcurrency:         2,
			Arch:                   "linux/amd64",
			AllocatableMilliCPU:    1000,
			AllocatableMemoryBytes: 2 * testGiB,
			Attributes:             map[string]string{"meta.pool": "other"},
		})
		for _, key := range []string{"run-fill/a/e1", "run-fill/z/e1"} {
			fill := rig.claim(t, registry.ClaimSlotReq{
				LeaseKey:    key,
				MilliCPU:    600,
				MemoryBytes: testGiB,
			})
			require.True(t, fill.Granted, "%+v", fill)
		}

		head := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey:    "run-1/head/e1",
			MilliCPU:    500,
			MemoryBytes: testGiB,
			Affinities: []wontonsched.Affinity{{
				Constraint: wontonsched.Constraint{LTarget: "meta.pool", Operand: "=", RTarget: "gpu-ci"},
				Weight:     100,
			}},
		})
		require.True(t, head.Pending, "%+v", head)

		drain := rig.list(t).ActiveDrain
		require.NotNil(t, drain)
		assert.Equal(t, "zzz-cpu", drain.TargetProcessID,
			"neither target matches the affinity, so ScoreCandidate decides and the GPU-free worker wins")
	})
}

// TestSchedulerDrainSurvivesNewlyPreferredTarget proves a live reservation is never dropped just
// because another feasible worker became preferred: the head keeps its protected capacity and a
// newcomer cannot take it in the window before the head's next retry.
func TestSchedulerDrainSurvivesNewlyPreferredTarget(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringBinPack)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "aaa-node",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 * testGiB,
		Devices:                testGPUGroup(4),
		Attributes:             map[string]string{"meta.pool": "a-zone"},
	})
	// One small lease keeps aaa-node from hosting the four-GPU head immediately.
	fill := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         "run-0/fill/e1",
		MilliCPU:         500,
		MemoryBytes:      testGiB,
		RequestedDevices: gpuRequest(1),
	})
	require.True(t, fill.Granted, "%+v", fill)

	head := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         "run-1/head/e1",
		RunID:            "run-1",
		NodeAddr:         "node.head",
		MilliCPU:         1500,
		MemoryBytes:      testGiB,
		RequestedDevices: gpuRequest(4),
		Affinities: []wontonsched.Affinity{{
			Constraint: wontonsched.Constraint{LTarget: "meta.pool", Operand: "=", RTarget: "b-zone"},
			Weight:     100,
		}},
	})
	require.True(t, head.Pending, "%+v", head)
	drain := rig.list(t).ActiveDrain
	require.NotNil(t, drain)
	require.Equal(t, "aaa-node", drain.TargetProcessID)

	// A second, now-preferred target appears while the head still waits for aaa-node.
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "zzz-node",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 * testGiB,
		Devices:                testGPUGroup(4),
		Attributes:             map[string]string{"meta.pool": "b-zone"},
	})

	// The newcomer can only run on aaa-node, so a dropped reservation would let it take the exact
	// capacity the head is waiting for.
	newcomer := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         "run-2/n1/e1",
		MilliCPU:         500,
		MemoryBytes:      testGiB,
		RequestedDevices: gpuRequest(1),
		Constraints: []wontonsched.Constraint{{
			LTarget: "meta.pool", Operand: "=", RTarget: "a-zone",
		}},
	})
	assert.False(t, newcomer.Granted,
		"the newcomer must not take the capacity the head is waiting for: %+v", newcomer)
	assert.Equal(t, 1, newcomer.Rejections.ActiveDrain, "%+v", newcomer)

	drain = rig.list(t).ActiveDrain
	require.NotNil(t, drain, "a still-feasible reservation must never be cleared before a newcomer is ranked")
	assert.Equal(t, "run-1/head/e1", drain.LeaseKey)
	assert.Equal(t, "aaa-node", drain.TargetProcessID,
		"the live reservation keeps its target instead of being dropped for a newly preferred worker")

	// Freeing aaa-node gives the head its protected placement.
	rig.release(t, fill.LeaseID)
	rig.clock.Advance(time.Second)
	grantedHead := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:         "run-1/head/e1",
		RunID:            "run-1",
		NodeAddr:         "node.head",
		MilliCPU:         1500,
		MemoryBytes:      testGiB,
		RequestedDevices: gpuRequest(4),
		Affinities: []wontonsched.Affinity{{
			Constraint: wontonsched.Constraint{LTarget: "meta.pool", Operand: "=", RTarget: "b-zone"},
			Weight:     100,
		}},
	})
	require.True(t, grantedHead.Granted, "the head must eventually get its protected placement: %+v", grantedHead)
	assert.Len(t, grantedHead.DeviceIDs, 4)
}

// TestSchedulerLegacyLeasesChargeAccountingFloors proves an upgraded control plane cannot
// over-commit a worker by charging restored pre-066 leases zero: absent demand resolves to the
// same floor a fresh claim gets, and the funnel still rejects the excess claim.
func TestSchedulerLegacyLeasesChargeAccountingFloors(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringBinPack)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "legacy-node",
		MaxConcurrency:         3,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    2 * wontonsched.DefaultFloorMilliCPU,
		AllocatableMemoryBytes: 2 * uint64(wontonsched.DefaultFloorMemoryBytes),
	})
	for i := 0; i < 2; i++ {
		lease := rig.claim(t, registry.ClaimSlotReq{
			LeaseKey: fmt.Sprintf("run-legacy/old/e%d", i),
		})
		require.True(t, lease.Granted, "%+v", lease)
	}

	require.Equal(t, 2, stripLegacyLeaseDemand(t, rig.sm),
		"both persisted leases must lose their demand fields to model a pre-066 document")

	reopened := reopenRegistryActor(t, rig)
	reloaded, err := reopened.ListProcesses(context.Background(), &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, reloaded.Leases, 2, "the legacy leases must survive the restore")
	for _, lease := range reloaded.Leases {
		assert.Zero(t, lease.MilliCPU, "the fixture must really be a pre-066 lease")
		assert.Zero(t, lease.MemoryBytes)
	}

	// The two legacy leases already saturate the node once each is charged its floor.
	third, err := reopened.ClaimSlot(context.Background(), &registry.ClaimSlotReq{
		LeaseKey:       "run-legacy/new/e1",
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-legacy::node.a",
	})
	require.NoError(t, err)
	require.NotNil(t, third)
	assert.False(t, third.Granted, "a floored legacy ledger must not admit a third claim: %+v", third)
	assert.True(t, third.Pending)
	assert.Greater(t, third.Rejections.CPUMemory, 0,
		"the excess claim must be rejected by the cpu_memory dimension: %+v", third)
}

// TestSchedulerTaintFunnelAdmissionMatrix pins the seventh placement dimension: a worker whose taint
// set is not a subset of the claim's tolerations can never host that claim.
func TestSchedulerTaintFunnelAdmissionMatrix(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		tolerations []string
		wantGranted bool
	}{
		{name: "no tolerations rejects the tainted worker"},
		{name: "partial tolerations reject the tainted worker", tolerations: []string{"gpu"}},
		{name: "a single tolerated taint rejects the tainted worker", tolerations: []string{"canary"}},
		{name: "superset tolerations schedule onto the tainted worker", tolerations: []string{"canary", "gpu", "extra"}, wantGranted: true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rig := newSchedulerRig(t, wontonsched.ScoringSpread)
			rig.register(t, registry.RegisterProcessReq{
				ProcessID:              "w-tainted",
				MaxConcurrency:         4,
				Arch:                   "linux/amd64",
				AllocatableMilliCPU:    8000,
				AllocatableMemoryBytes: 16 * testGiB,
				Taints:                 []string{"gpu", "canary"},
			})

			resp := rig.claim(t, registry.ClaimSlotReq{
				LeaseKey:    "run-1/node.a/e1",
				MilliCPU:    1000,
				MemoryBytes: testGiB,
				Tolerations: tc.tolerations,
			})

			if tc.wantGranted {
				require.True(t, resp.Granted, "%+v", resp)
				assert.Equal(t, "w-tainted", resp.ProcessID)
				assert.Zero(t, resp.Rejections.Tainted, "%+v", resp.Rejections)
				return
			}
			require.False(t, resp.Granted, "%+v", resp)
			require.True(t, resp.Pending, "%+v", resp)
			assert.Equal(t, 1, resp.Rejections.Tainted, "%+v", resp.Rejections)
			assert.Contains(t, resp.Rejections.Summary(), "tainted=1")
			assert.Contains(t, resp.Reason, "tainted=1")
			assert.Nil(t, rig.list(t).ActiveDrain,
				"a claim the tainted worker is not tolerated by must never reserve it")
		})
	}
}

// TestSchedulerTaintFunnelCountsEveryDimension proves the taint test sits between host_disabled and
// the resource dimensions, so one claim reports the tainted worker AND the saturated clean worker.
func TestSchedulerTaintFunnelCountsEveryDimension(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-clean",
		MaxConcurrency:         1,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    1000,
		AllocatableMemoryBytes: testGiB,
	})
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-tainted",
		MaxConcurrency:         1,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    1000,
		AllocatableMemoryBytes: testGiB,
		Taints:                 []string{"gpu", "canary"},
	})

	first := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/a/e1", MilliCPU: 1000, MemoryBytes: testGiB})
	require.True(t, first.Granted, "%+v", first)
	assert.Equal(t, "w-clean", first.ProcessID, "the only tolerated worker must take the claim")

	queued := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/b/e1", MilliCPU: 1000, MemoryBytes: testGiB})
	require.False(t, queued.Granted, "%+v", queued)
	require.True(t, queued.Pending, "%+v", queued)
	assert.Equal(t, 1, queued.Rejections.Tainted, "%+v", queued.Rejections)
	assert.Equal(t, 1, queued.Rejections.CPUMemory, "%+v", queued.Rejections)
	assert.Contains(t, queued.Rejections.Summary(), "tainted=1")
}

// TestSchedulerRegisterRefreshPreservesTaints proves a capacity refresh of the same live process_id
// never clobbers the taint set an operator set through UpdateTaints.
func TestSchedulerRegisterRefreshPreservesTaints(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-1",
		MaxConcurrency:         4,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 * testGiB,
		Taints:                 []string{"upgrade", "gpu", "upgrade", "  "},
	})
	assert.Equal(t, []string{"gpu", "upgrade"}, rig.process(t, "w-1").Taints,
		"registration must persist the normalized taint set")

	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-1",
		MaxConcurrency:         8,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    16000,
		AllocatableMemoryBytes: 32 * testGiB,
	})
	assert.Equal(t, []string{"gpu", "upgrade"}, rig.process(t, "w-1").Taints,
		"a same-process capacity refresh must preserve the existing taints")
	assert.Equal(t, 8, rig.process(t, "w-1").MaxConcurrency)

	rejected := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/node.a/e1", MilliCPU: 1000, MemoryBytes: testGiB})
	require.False(t, rejected.Granted, "%+v", rejected)
	assert.Equal(t, 1, rejected.Rejections.Tainted, "%+v", rejected.Rejections)
}

// TestSchedulerTaintWithdrawsAndRestoresDrainReservation proves the drain reservation follows the
// tolerance relation in both directions.
func TestSchedulerTaintWithdrawsAndRestoresDrainReservation(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	for _, id := range []string{"w-1", "w-2"} {
		rig.register(t, registry.RegisterProcessReq{
			ProcessID:              id,
			MaxConcurrency:         1,
			Arch:                   "linux/amd64",
			AllocatableMilliCPU:    1000,
			AllocatableMemoryBytes: testGiB,
		})
	}
	for _, key := range []string{"run-1/a/e1", "run-1/b/e1"} {
		resp := rig.claim(t, registry.ClaimSlotReq{LeaseKey: key, MilliCPU: 1000, MemoryBytes: testGiB})
		require.True(t, resp.Granted, "%+v", resp)
	}

	head := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/head/e1", MilliCPU: 1000, MemoryBytes: testGiB})
	require.True(t, head.Pending, "%+v", head)
	snapshot := rig.list(t)
	require.NotNil(t, snapshot.ActiveDrain)
	require.Equal(t, "run-1/head/e1", snapshot.ActiveDrain.LeaseKey)
	reserved := snapshot.ActiveDrain.TargetProcessID
	other := "w-1"
	if reserved == "w-1" {
		other = "w-2"
	}

	// ① Tainting the reserved target must withdraw/migrate the reservation.
	tainted := rig.updateTaints(t, registry.UpdateTaintsReq{
		ProcessID: reserved,
		Mode:      registry.TaintUpdateModeSet,
		Taints:    []string{"upgrading"},
	})
	assert.True(t, tainted.Tainted)
	assert.Equal(t, []string{"upgrading"}, tainted.Taints)
	snapshot = rig.list(t)
	require.NotNil(t, snapshot.ActiveDrain, "the reservation must migrate to the remaining clean worker")
	assert.Equal(t, other, snapshot.ActiveDrain.TargetProcessID)
	assert.Equal(t, "run-1/head/e1", snapshot.ActiveDrain.LeaseKey)

	// ② Tainting every worker leaves no satisfiable target at all.
	rig.updateTaints(t, registry.UpdateTaintsReq{
		ProcessID: other,
		Mode:      registry.TaintUpdateModeSet,
		Taints:    []string{"upgrading"},
	})
	snapshot = rig.list(t)
	assert.Nil(t, snapshot.ActiveDrain, "no clean worker may keep a reservation")
	require.Len(t, snapshot.PendingQueue, 1, "the head must stay queued")

	// ③ Untainting a worker must re-establish the reservation in the SAME turn.
	cleared := rig.updateTaints(t, registry.UpdateTaintsReq{
		ProcessID: "w-1",
		Mode:      registry.TaintUpdateModeRemove,
		Remove:    []string{"upgrading"},
	})
	assert.False(t, cleared.Tainted)
	assert.Empty(t, cleared.Taints)
	snapshot = rig.list(t)
	require.NotNil(t, snapshot.ActiveDrain, "untainting must immediately re-reserve for the queued head")
	assert.Equal(t, "w-1", snapshot.ActiveDrain.TargetProcessID)
	assert.Equal(t, "run-1/head/e1", snapshot.ActiveDrain.LeaseKey)
	assert.Equal(t, int64(1000), snapshot.ActiveDrain.MilliCPU)
}

// TestSchedulerNoQueueProbeNeverQueuesOrPersists pins the poll-trap short-probe contract: a missed
// NoQueue claim neither queues nor reserves, and changes no persisted state.
func TestSchedulerNoQueueProbeNeverQueuesOrPersists(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRig(t, wontonsched.ScoringSpread)
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-1",
		MaxConcurrency:         1,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    1000,
		AllocatableMemoryBytes: testGiB,
	})
	busy := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/node.a/e1", MilliCPU: 1000, MemoryBytes: testGiB})
	require.True(t, busy.Granted, "%+v", busy)
	rig.list(t)
	before := rig.sm.SaveCount()

	probe := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:    "run-1/node.b/poll",
		RunID:       "run-1",
		NodeAddr:    "node.b",
		MilliCPU:    1000,
		MemoryBytes: testGiB,
		TaskKind:    registry.TaskKindTrapPoll,
		NoQueue:     true,
	})
	require.False(t, probe.Granted, "%+v", probe)
	assert.False(t, probe.Pending, "a NoQueue probe must never report a queue entry: %+v", probe)
	assert.Zero(t, probe.PendingQueueLen)
	assert.Equal(t, 1, probe.Rejections.CPUMemory, "%+v", probe.Rejections)
	assert.Contains(t, probe.Reason, "no_queue")

	snapshot := rig.list(t)
	assert.Empty(t, snapshot.PendingQueue, "a NoQueue probe must never queue")
	assert.Nil(t, snapshot.ActiveDrain, "a NoQueue probe must never reserve a worker")
	assert.Equal(t, before, rig.sm.SaveCount(),
		"a NoQueue probe that changed nothing must not write the state store")

	queued := rig.claim(t, registry.ClaimSlotReq{LeaseKey: "run-1/node.a/head", MilliCPU: 1000, MemoryBytes: testGiB})
	require.True(t, queued.Pending, "%+v", queued)
	assert.Len(t, rig.list(t).PendingQueue, 1)
	assert.Greater(t, rig.sm.SaveCount(), before, "a real queued claim must still persist")
}

// TestSchedulerEphemeralSyncOwnerSkipsDeadAcks proves a TaskDispatcher lease releases its slots when
// the worker dies but never leaves a durable dead-ack behind for an owner without OnWorkerDead.
func TestSchedulerEphemeralSyncOwnerSkipsDeadAcks(t *testing.T) {
	t.Parallel()

	rig := newSchedulerRigWith(t, func(opts *genregistry.Options) {
		opts.DeadThreshold = 1
	})
	rig.register(t, registry.RegisterProcessReq{
		ProcessID:              "w-1",
		MaxConcurrency:         2,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    2000,
		AllocatableMemoryBytes: 2 * testGiB,
	})

	ephemeral := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:       "run-1/node.a/dispatch",
		OwnerActorType: registry.EphemeralSyncOwnerActorType,
		OwnerActorID:   "run-1",
		MilliCPU:       1000,
		MemoryBytes:    testGiB,
	})
	require.True(t, ephemeral.Granted, "%+v", ephemeral)
	durable := rig.claim(t, registry.ClaimSlotReq{
		LeaseKey:       "run-1/node.a/e1",
		OwnerActorType: registry.ActorType,
		OwnerActorID:   "run-1::node.a",
		MilliCPU:       1000,
		MemoryBytes:    testGiB,
	})
	require.True(t, durable.Granted, "%+v", durable)

	rig.probe.setErr("w-1", errors.New("connection refused"))
	rig.clock.Advance(16 * time.Second)
	rig.actor.ReminderCall(registry.DefaultReminderName, nil, "3s", "3s")

	proc := rig.process(t, "w-1")
	assert.Equal(t, registry.StatusDead, proc.Status)
	assert.Zero(t, proc.ActiveSlots, "a DEAD worker must release every slot, including ephemeral ones")
	assert.Empty(t, rig.list(t).Leases)

	persisted := readPersistedPendingDeadAcks(t, rig.sm)
	require.Len(t, persisted, 1, "only the durable owner may receive a dead-ack")
	assert.Equal(t, registry.ActorType, persisted[0].OwnerActorType)
	assert.Equal(t, durable.LeaseID, persisted[0].Notice.LeaseID)

	assert.Empty(t, rig.events.byKind(registry.WorkerEventDrained),
		"a DEAD purge must never publish drained")
}
