package domain

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
)

const (
	propFloorCPU      int64  = 50
	propFloorMemory   uint64 = 64 << 20
	propMaxLeases            = 256
	propFallbackUnits        = 10
	propSeedCount            = 4
	propStepsPerSeed         = 3000
	propDrainEvery           = 600
)

type propWorkerDef struct {
	id                string
	appID             string
	maxConcurrency    int
	arch              string
	allocatableCPU    int64
	allocatableMemory uint64
	executors         []string
	allowHostSandbox  bool
	devices           []wontonsched.NodeDeviceGroup
}

type propPRNG struct {
	state uint64
}

type propSim struct {
	t           *testing.T
	st          State
	pol         Policy
	now         time.Time
	rng         *propPRNG
	seed        uint64
	seq         int
	steps       int
	granted     int
	queued      int
	idempotent  int
	rejected    int
	noFit       int
	freed       int
	reservation int
	closed      int
	registers   int
	heartbeats  int
	taints      int
	reconciles  int
}

func TestSchedulerProperty(t *testing.T) {
	t.Run("randomized-sequences", testSchedulerPropertyRandomized)
	t.Run("safety-lease-guard", testSchedulerPropertySafetyLeaseGuard)
	t.Run("fallback-capacity-decoupling", testSchedulerPropertyFallbackCapacityDecoupling)
	t.Run("billing-floor", testSchedulerPropertyBillingFloor)
	t.Run("saturated-queue", testSchedulerPropertySaturatedQueue)
}

func testSchedulerPropertyRandomized(t *testing.T) {
	var total propSim
	for seed := uint64(1); seed <= propSeedCount; seed++ {
		sim := propRunSeed(t, seed)
		total.steps += sim.steps
		total.granted += sim.granted
		total.queued += sim.queued
		total.idempotent += sim.idempotent
		total.rejected += sim.rejected
		total.noFit += sim.noFit
		total.freed += sim.freed
		total.reservation += sim.reservation
		total.closed += sim.closed
		total.registers += sim.registers
		total.heartbeats += sim.heartbeats
		total.taints += sim.taints
		total.reconciles += sim.reconciles
	}

	require.GreaterOrEqual(t, total.steps, 10_000, "property test must run 10,000+ randomized operations")
	assert.Positive(t, total.granted)
	assert.Positive(t, total.queued)
	assert.Positive(t, total.idempotent)
	assert.Positive(t, total.rejected)
	assert.Positive(t, total.noFit)
	assert.Positive(t, total.freed)
	assert.Positive(t, total.reservation)
	assert.Positive(t, total.closed)
	assert.Positive(t, total.registers)
	assert.Positive(t, total.heartbeats)
	assert.Positive(t, total.taints)
	assert.Positive(t, total.reconciles)
}

func testSchedulerPropertySafetyLeaseGuard(t *testing.T) {
	now := testClock()
	pol := Policy{}.Normalized()
	st := NewState()
	_, _, err := Register(&st, &regtypes.RegisterProcessReq{
		ProcessID:              "guard-worker",
		AppID:                  "app",
		MaxConcurrency:         0,
		TotalMilliCPU:          1_000_000_000,
		AllocatableMilliCPU:    1_000_000_000,
		TotalMemoryBytes:       1 << 40,
		AllocatableMemoryBytes: 1 << 40,
	}, now)
	require.NoError(t, err)
	require.Equal(t, propMaxLeases, st.Processes["guard-worker"].MaxConcurrency)

	granted, queued := 0, 0
	for i := 0; i < 300; i++ {
		verdict, resp, claimErr := Claim(&st, pol, &regtypes.ClaimSlotReq{
			LeaseKey:       fmt.Sprintf("guard-claim-%d", i),
			OwnerActorType: "TaskActor",
			OwnerActorID:   fmt.Sprintf("owner-%d", i),
			IssuedAt:       now,
		}, now)
		require.NoError(t, claimErr)
		require.NotNil(t, resp)
		switch verdict {
		case ClaimGranted:
			granted++
			assert.True(t, resp.Granted)
			assert.Equal(t, propFloorCPU, resp.MilliCPU)
			assert.Equal(t, propFloorMemory, resp.MemoryBytes)
		case ClaimQueued:
			queued++
			assert.False(t, resp.Granted)
			assert.True(t, resp.Pending)
			assert.Equal(t, propFloorCPU, resp.MilliCPU)
			assert.Equal(t, propFloorMemory, resp.MemoryBytes)
		default:
			t.Fatalf("claim %d: unexpected verdict %s", i, verdict)
		}
	}
	require.Equal(t, propMaxLeases, granted, "the 256 lease guard must cap a zero-concurrency worker")
	require.Equal(t, 300-propMaxLeases, queued)
	require.Len(t, st.Leases, propMaxLeases)
	require.Equal(t, propMaxLeases, st.Processes["guard-worker"].ActiveSlots)
	for _, lease := range st.Leases {
		assert.Equal(t, propFloorCPU, lease.MilliCPU)
		assert.Equal(t, propFloorMemory, lease.MemoryBytes)
	}
	assertSchedulerInvariants(t, &st)
	drainPropSim(t, &st, pol, now)

	raw := regtypes.ProcessRecord{MaxConcurrency: 1000}
	assert.Equal(t, propMaxLeases, effectiveMaxConcurrency(raw))
}

func testSchedulerPropertyFallbackCapacityDecoupling(t *testing.T) {
	require.Equal(t, propMaxLeases, DefaultSafetyMaxLeases)
	require.Equal(t, propFallbackUnits, DefaultFallbackCapacityUnits)
	require.Equal(t, propFloorCPU, wontonsched.DefaultFloorMilliCPU)
	require.Equal(t, propFloorMemory, uint64(wontonsched.DefaultFloorMemoryBytes))

	wantCPU := int64(propFallbackUnits) * propFloorCPU
	wantMemory := uint64(propFallbackUnits) * propFloorMemory
	for _, maxConc := range []int{0, 2, 256, 1000} {
		proc := regtypes.ProcessRecord{MaxConcurrency: maxConc}
		got := processCapacity(proc)
		assert.Equal(t, wantCPU, got.MilliCPU, "fallback CPU must not scale with MaxConcurrency=%d", maxConc)
		assert.Equal(t, int64(wantMemory), got.MemoryBytes, "fallback memory must not scale with MaxConcurrency=%d", maxConc)
		assert.Equal(t, propExpectedMaxConcurrency(maxConc), effectiveMaxConcurrency(proc))
	}

	explicit := processCapacity(regtypes.ProcessRecord{
		MaxConcurrency:         1000,
		AllocatableMilliCPU:    1234,
		AllocatableMemoryBytes: 5678,
	})
	assert.Equal(t, int64(1234), explicit.MilliCPU)
	assert.Equal(t, int64(5678), explicit.MemoryBytes)

	cpuOnly := processCapacity(regtypes.ProcessRecord{MaxConcurrency: 256, AllocatableMilliCPU: 2000})
	assert.Equal(t, int64(2000), cpuOnly.MilliCPU)
	assert.Equal(t, int64(wantMemory), cpuOnly.MemoryBytes)
	memoryOnly := processCapacity(regtypes.ProcessRecord{MaxConcurrency: 256, AllocatableMemoryBytes: 2 << 30})
	assert.Equal(t, wantCPU, memoryOnly.MilliCPU)
	assert.Equal(t, int64(2<<30), memoryOnly.MemoryBytes)

	now := testClock()
	st := NewState()
	for _, tc := range []struct {
		id          string
		input, want int
	}{
		{"zero", 0, 256},
		{"negative", -3, 256},
		{"explicit", 2, 2},
		{"guard", 256, 256},
		{"over", 1000, 256},
	} {
		_, _, err := Register(&st, &regtypes.RegisterProcessReq{
			ProcessID:      tc.id,
			AppID:          "app",
			MaxConcurrency: tc.input,
		}, now)
		require.NoError(t, err)
		assert.Equal(t, tc.want, st.Processes[tc.id].MaxConcurrency, tc.id)
	}

	resourceDriven := regtypes.ProcessRecord{
		ProcessID:              "resource-driven",
		AppID:                  "app",
		Status:                 regtypes.StatusHealthy,
		MaxConcurrency:         0,
		AllocatableMilliCPU:    1000,
		AllocatableMemoryBytes: 1 << 30,
	}
	assert.True(t, hostsClaimOnEmpty(resourceDriven, &regtypes.PendingClaim{LeaseKey: "small"}))
	assert.False(t, hostsClaimOnEmpty(resourceDriven, &regtypes.PendingClaim{LeaseKey: "large", MilliCPU: 1001}))
}

func testSchedulerPropertyBillingFloor(t *testing.T) {
	require.Equal(t, propFloorCPU, wontonsched.DefaultFloorMilliCPU)
	require.Equal(t, propFloorMemory, uint64(wontonsched.DefaultFloorMemoryBytes))

	cases := []struct {
		name     string
		inCPU    int64
		inMemory uint64
		wantCPU  int64
		wantMem  uint64
	}{
		{"undeclared", 0, 0, propFloorCPU, propFloorMemory},
		{"negative", -5, 0, propFloorCPU, propFloorMemory},
		{"tiny", 1, 1, propFloorCPU, propFloorMemory},
		{"just-below", propFloorCPU - 1, propFloorMemory - 1, propFloorCPU, propFloorMemory},
		{"exact", propFloorCPU, propFloorMemory, propFloorCPU, propFloorMemory},
		{"above", propFloorCPU + 150, propFloorMemory + 64<<20, propFloorCPU + 150, propFloorMemory + 64<<20},
		{"cpu-above", 1000, 0, 1000, propFloorMemory},
		{"memory-above", 0, 128 << 20, propFloorCPU, 128 << 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotCPU, gotMemory := resolveDemand(tc.inCPU, tc.inMemory)
			assert.Equal(t, tc.wantCPU, gotCPU)
			assert.Equal(t, tc.wantMem, gotMemory)
		})
	}

	now := testClock()
	pol := Policy{}.Normalized()
	st := NewState()
	_, _, err := Register(&st, &regtypes.RegisterProcessReq{
		ProcessID:              "floor-worker",
		AppID:                  "app",
		MaxConcurrency:         16,
		AllocatableMilliCPU:    4000,
		AllocatableMemoryBytes: 4 << 30,
		SupportedExecutors:     []string{"sofa"},
	}, now)
	require.NoError(t, err)

	for i, tc := range cases[:7] {
		req := &regtypes.ClaimSlotReq{
			LeaseKey:       "floor-" + tc.name,
			OwnerActorType: "TaskActor",
			OwnerActorID:   "owner",
			IssuedAt:       now,
			MilliCPU:       tc.inCPU,
			MemoryBytes:    tc.inMemory,
		}
		verdict, resp, claimErr := Claim(&st, pol, req, now.Add(time.Duration(i)*time.Second))
		require.NoError(t, claimErr)
		require.Equal(t, ClaimGranted, verdict)
		assert.Equal(t, tc.wantCPU, resp.MilliCPU)
		assert.Equal(t, tc.wantMem, resp.MemoryBytes)
		lease := st.Leases[st.LeaseKeys[req.LeaseKey]]
		assert.Equal(t, tc.wantCPU, lease.MilliCPU)
		assert.Equal(t, tc.wantMem, lease.MemoryBytes)
	}

	queuedReq := &regtypes.ClaimSlotReq{
		LeaseKey:       "floor-queued",
		OwnerActorType: "TaskActor",
		OwnerActorID:   "owner",
		IssuedAt:       now,
		MilliCPU:       5000,
		MemoryBytes:    0,
	}
	verdict, queuedResp, err := Claim(&st, pol, queuedReq, now.Add(10*time.Second))
	require.NoError(t, err)
	require.Equal(t, ClaimQueued, verdict)
	assert.Equal(t, int64(5000), queuedResp.MilliCPU)
	assert.Equal(t, propFloorMemory, queuedResp.MemoryBytes)
	require.Len(t, st.PendingQueue, 1)
	assert.Equal(t, int64(5000), st.PendingQueue[0].MilliCPU)
	assert.Equal(t, propFloorMemory, st.PendingQueue[0].MemoryBytes)

	noFitReq := &regtypes.ClaimSlotReq{
		LeaseKey:       "floor-nofit",
		OwnerActorType: "TaskActor",
		OwnerActorID:   "owner",
		IssuedAt:       now,
		MilliCPU:       5000,
		MemoryBytes:    0,
		NoQueue:        true,
	}
	verdict, noFitResp, err := Claim(&st, pol, noFitReq, now.Add(11*time.Second))
	require.NoError(t, err)
	require.Equal(t, ClaimNoFit, verdict)
	assert.Equal(t, int64(5000), noFitResp.MilliCPU)
	assert.Equal(t, propFloorMemory, noFitResp.MemoryBytes)

	leaseID := st.LeaseKeys["floor-undeclared"]
	original := st.Leases[leaseID]
	legacy := original
	legacy.MilliCPU = 0
	legacy.MemoryBytes = 0
	st.Leases[leaseID] = legacy
	used, _ := leaseUsage(&st, "floor-worker")
	wantUsedCPU, wantUsedMemory := int64(0), uint64(0)
	for _, lease := range st.Leases {
		if lease.ProcessID != "floor-worker" {
			continue
		}
		leaseCPU, leaseMemory := propApplyBillingFloor(lease.MilliCPU, lease.MemoryBytes)
		wantUsedCPU += leaseCPU
		wantUsedMemory += leaseMemory
	}
	assert.Equal(t, wantUsedCPU, used.MilliCPU)
	assert.Equal(t, int64(wantUsedMemory), used.MemoryBytes)
	st.Leases[leaseID] = original

	drainPropSim(t, &st, pol, now.Add(12*time.Second))
}

func testSchedulerPropertySaturatedQueue(t *testing.T) {
	now := testClock()
	pol := Policy{}.Normalized()
	st := NewState()
	_, _, err := Register(&st, &regtypes.RegisterProcessReq{
		ProcessID:              "sat",
		AppID:                  "app",
		MaxConcurrency:         4,
		AllocatableMilliCPU:    100,
		AllocatableMemoryBytes: 128 << 20,
		SupportedExecutors:     []string{"sofa"},
	}, now)
	require.NoError(t, err)

	for _, key := range []string{"sat-1", "sat-2"} {
		verdict, resp, claimErr := Claim(&st, pol, saturatedClaim(key, "sofa", 0, 0, now), now)
		require.NoError(t, claimErr)
		require.Equal(t, ClaimGranted, verdict)
		require.True(t, resp.Granted)
		assert.Equal(t, propFloorCPU, resp.MilliCPU)
		assert.Equal(t, propFloorMemory, resp.MemoryBytes)
	}
	require.Len(t, st.Leases, 2)

	for _, key := range []string{"sat-3", "sat-4"} {
		verdict, resp, claimErr := Claim(&st, pol, saturatedClaim(key, "sofa", 1, 1, now), now)
		require.NoError(t, claimErr)
		require.Equal(t, ClaimQueued, verdict)
		require.False(t, resp.Granted)
		require.True(t, resp.Pending)
		assert.Equal(t, propFloorCPU, resp.MilliCPU)
		assert.Equal(t, propFloorMemory, resp.MemoryBytes)
	}
	require.Len(t, st.PendingQueue, 2)
	require.NotNil(t, st.ActiveDrain)
	assert.Equal(t, "sat", st.ActiveDrain.TargetProcessID)
	assert.Equal(t, "sat-3", st.ActiveDrain.LeaseKey)
	assert.Equal(t, propFloorCPU, st.ActiveDrain.MilliCPU)
	assert.Equal(t, propFloorMemory, st.ActiveDrain.MemoryBytes)

	probeReq := saturatedClaim("sat-probe", "sofa", 1, 1, now)
	probeReq.NoQueue = true
	verdict, probeResp, err := Claim(&st, pol, probeReq, now)
	require.NoError(t, err)
	require.Equal(t, ClaimNoFit, verdict)
	assert.False(t, probeResp.Pending)
	assert.Equal(t, propFloorCPU, probeResp.MilliCPU)
	assert.Equal(t, propFloorMemory, probeResp.MemoryBytes)
	assert.Len(t, st.PendingQueue, 2)
	assert.Equal(t, "sat-3", st.ActiveDrain.LeaseKey)

	verdict, releaseResp, err := Release(&st, pol, &regtypes.ReleaseSlotReq{LeaseID: st.LeaseKeys["sat-1"]}, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, ReleaseFreed, verdict)
	require.True(t, releaseResp.Released)

	verdict, claimResp, err := Claim(&st, pol, saturatedClaim("sat-3", "sofa", 1, 1, now), now.Add(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, ClaimGranted, verdict)
	require.True(t, claimResp.Granted)
	assert.Equal(t, propFloorCPU, claimResp.MilliCPU)
	assert.Equal(t, propFloorMemory, claimResp.MemoryBytes)
	assert.Nil(t, st.ActiveDrain)

	verdict, reserveResp, err := Release(&st, pol, &regtypes.ReleaseSlotReq{LeaseKey: "sat-4"}, now.Add(3*time.Second))
	require.NoError(t, err)
	require.Equal(t, ReleaseReservation, verdict)
	require.True(t, reserveResp.Released)
	assert.Empty(t, st.PendingQueue)
	assert.Nil(t, st.ActiveDrain)

	verdict, replay, err := Claim(&st, pol, saturatedClaim("sat-1", "sofa", 0, 0, now), now.Add(4*time.Second))
	require.NoError(t, err)
	assert.Equal(t, ClaimRejected, verdict)
	assert.False(t, replay.Granted)

	drainPropSim(t, &st, pol, now.Add(5*time.Second))
	for _, key := range []string{"sat-1", "sat-2", "sat-3", "sat-4"} {
		assert.Contains(t, st.ClosedClaims, key)
	}
}

func propRunSeed(t *testing.T, seed uint64) *propSim {
	t.Helper()
	sim := propNewSim(t, seed)
	for step := 0; step < propStepsPerSeed; step++ {
		sim.steps++
		sim.now = sim.now.Add(time.Millisecond)
		propStep(sim)
		assertSchedulerInvariants(t, &sim.st)
		if (step+1)%propDrainEvery == 0 {
			propDrain(sim)
		}
	}
	propDrain(sim)
	return sim
}

func propNewSim(t *testing.T, seed uint64) *propSim {
	t.Helper()
	sim := &propSim{
		t:    t,
		st:   NewState(),
		pol:  Policy{}.Normalized(),
		now:  testClock(),
		rng:  propNewPRNG(seed),
		seed: seed,
	}
	for _, def := range propWorkerDefinitions() {
		_, _, err := Register(&sim.st, &regtypes.RegisterProcessReq{
			ProcessID:              def.id,
			AppID:                  def.appID,
			MaxConcurrency:         def.maxConcurrency,
			Arch:                   def.arch,
			TotalMilliCPU:          def.allocatableCPU,
			AllocatableMilliCPU:    def.allocatableCPU,
			TotalMemoryBytes:       def.allocatableMemory,
			AllocatableMemoryBytes: def.allocatableMemory,
			Devices:                def.devices,
			AllowHostSandbox:       def.allowHostSandbox,
			SupportedExecutors:     def.executors,
		}, sim.now)
		require.NoError(t, err)
		assert.Equal(t, propExpectedMaxConcurrency(def.maxConcurrency), sim.st.Processes[def.id].MaxConcurrency)
	}
	return sim
}

func propStep(sim *propSim) {
	switch op := propIntn(sim.rng, 100); {
	case op < 12:
		propRegisterRefresh(sim)
	case op < 35:
		propClaimNew(sim)
	case op < 48:
		propClaimRetryActive(sim)
	case op < 59:
		propClaimRetryPending(sim)
	case op < 65:
		propClaimRetryClosed(sim)
	case op < 70:
		propClaimNoQueue(sim)
	case op < 85:
		propReleaseRandom(sim)
	case op < 93:
		propHeartbeat(sim)
	case op < 98:
		propUpdateTaints(sim)
	default:
		sim.reconciles++
		Reconcile(&sim.st, sim.pol, sim.now)
	}
}

func propRegisterRefresh(sim *propSim) {
	sim.registers++
	defs := propWorkerDefinitions()
	def := defs[propIntn(sim.rng, len(defs))]
	proc := sim.st.Processes[def.id]
	used := propCurrentUsage(&sim.st, def.id)
	maxConc := proc.MaxConcurrency
	if proc.ActiveSlots == 0 {
		maxConc = []int{0, 2, 256, 1000}[propIntn(sim.rng, 4)]
	}
	cpu, memory := propPickCapacity(sim.rng, used)
	req := &regtypes.RegisterProcessReq{
		ProcessID:              def.id,
		AppID:                  def.appID,
		MaxConcurrency:         maxConc,
		Arch:                   propPickArch(sim.rng, def.arch),
		TotalMilliCPU:          cpu,
		AllocatableMilliCPU:    cpu,
		TotalMemoryBytes:       memory,
		AllocatableMemoryBytes: memory,
		Attributes:             map[string]string{"hostname": "node-" + def.id},
		Devices:                propCloneDevicesWithHealth(sim.rng, def.devices),
		AllowHostSandbox:       propBool(sim.rng),
		SupportedExecutors:     propPickExecutors(sim.rng, def.executors),
	}
	verdict, _, err := Register(&sim.st, req, sim.now)
	require.NoError(sim.t, err)
	require.Contains(sim.t, []Verdict{RegisterAccepted, RegisterRefreshed}, verdict)
	assert.Equal(sim.t, propExpectedMaxConcurrency(maxConc), sim.st.Processes[def.id].MaxConcurrency)
}

func propClaimNew(sim *propSim) {
	propDoClaim(sim, propRandomClaim(sim, propNextKey(sim), false))
}

func propClaimNoQueue(sim *propSim) {
	propDoClaim(sim, propRandomClaim(sim, propNextKey(sim), true))
}

func propClaimRetryActive(sim *propSim) {
	keys := propSortedLeaseKeys(&sim.st)
	if len(keys) == 0 {
		propClaimNew(sim)
		return
	}
	key := keys[propIntn(sim.rng, len(keys))]
	propDoClaim(sim, propRandomClaim(sim, key, false))
}

func propClaimRetryPending(sim *propSim) {
	keys := propSortedPendingKeys(&sim.st)
	if len(keys) == 0 {
		propClaimNew(sim)
		return
	}
	key := keys[propIntn(sim.rng, len(keys))]
	propDoClaim(sim, propRandomClaim(sim, key, false))
}

func propClaimRetryClosed(sim *propSim) {
	keys := propSortedClosedKeys(&sim.st)
	if len(keys) == 0 {
		key := propNextKey(sim)
		verdict, _, err := Release(&sim.st, sim.pol, &regtypes.ReleaseSlotReq{LeaseKey: key}, sim.now)
		require.NoError(sim.t, err)
		require.Equal(sim.t, ReleaseClosed, verdict)
		keys = []string{key}
	}
	key := keys[propIntn(sim.rng, len(keys))]
	propDoClaim(sim, propRandomClaim(sim, key, false))
}

func propDoClaim(sim *propSim, req *regtypes.ClaimSlotReq) {
	beforeLeases := make(map[string]struct{}, len(sim.st.Leases))
	for id := range sim.st.Leases {
		beforeLeases[id] = struct{}{}
	}
	pendingBefore := len(sim.st.PendingQueue)
	verdict, resp, err := Claim(&sim.st, sim.pol, req, sim.now)
	require.NoError(sim.t, err)
	require.NotNil(sim.t, resp)
	if strings.Contains(resp.Reason, "evidence cache is saturated") {
		sim.t.Fatalf("claim evidence cache saturated at step %d", sim.steps)
	}
	switch verdict {
	case ClaimGranted:
		sim.granted++
		require.True(sim.t, resp.Granted)
		_, existed := beforeLeases[resp.LeaseID]
		require.False(sim.t, existed, "a fresh grant must allocate a new lease id")
		assertNewGrantInvariants(sim.t, &sim.st, req, resp)
	case ClaimIdempotent:
		sim.idempotent++
		require.True(sim.t, resp.Granted)
		assert.GreaterOrEqual(sim.t, resp.MilliCPU, propFloorCPU)
		assert.GreaterOrEqual(sim.t, resp.MemoryBytes, propFloorMemory)
	case ClaimQueued:
		sim.queued++
		require.False(sim.t, req.NoQueue, "NoQueue claims must never queue")
		require.False(sim.t, resp.Granted)
		require.True(sim.t, resp.Pending)
		assert.GreaterOrEqual(sim.t, resp.MilliCPU, propFloorCPU)
		assert.GreaterOrEqual(sim.t, resp.MemoryBytes, propFloorMemory)
	case ClaimNoFit:
		sim.noFit++
		require.False(sim.t, resp.Granted)
		assert.False(sim.t, resp.Pending)
		assert.GreaterOrEqual(sim.t, resp.MilliCPU, propFloorCPU)
		assert.GreaterOrEqual(sim.t, resp.MemoryBytes, propFloorMemory)
		assert.Equal(sim.t, pendingBefore, len(sim.st.PendingQueue))
		assert.NotContains(sim.t, propSortedPendingKeys(&sim.st), req.LeaseKey)
	case ClaimRejected:
		sim.rejected++
		require.False(sim.t, resp.Granted)
	default:
		sim.t.Fatalf("unexpected claim verdict %q for key %q", verdict, req.LeaseKey)
	}
}

func assertNewGrantInvariants(t *testing.T, st *State, req *regtypes.ClaimSlotReq, resp *regtypes.ClaimSlotResp) {
	t.Helper()
	lease, ok := st.Leases[resp.LeaseID]
	require.True(t, ok, "granted response must reference a persisted lease")
	proc, ok := st.Processes[lease.ProcessID]
	require.True(t, ok, "lease process must exist")

	assert.Equal(t, req.LeaseKey, lease.LeaseKey)
	assert.Equal(t, req.LeaseKey, resp.LeaseKey)
	assert.Equal(t, lease.ProcessID, resp.ProcessID)
	assert.Equal(t, lease.MilliCPU, resp.MilliCPU)
	assert.Equal(t, lease.MemoryBytes, resp.MemoryBytes)
	assert.GreaterOrEqual(t, lease.MilliCPU, propFloorCPU)
	assert.GreaterOrEqual(t, lease.MemoryBytes, propFloorMemory)

	if req.Executor != "" {
		assert.Contains(t, proc.SupportedExecutors, req.Executor, "worker %s must advertise executor %q", proc.ProcessID, req.Executor)
	}
	if req.RequireHostSandbox {
		assert.True(t, proc.AllowHostSandbox, "host-sandbox claim must land on a capable worker")
	}
	assert.True(t, corespec.ToleratesAll(req.Tolerations, proc.Taints), "worker taints %v must be tolerated by %v", proc.Taints, req.Tolerations)
	if req.RequiredArch != "" {
		assert.True(t, strings.EqualFold(strings.TrimSpace(req.RequiredArch), strings.TrimSpace(proc.Arch)), "arch filter must be enforced")
	}

	wantDevices := 0
	for _, requested := range req.RequestedDevices {
		wantDevices += requested.Count
	}
	assert.Len(t, lease.DeviceIDs, wantDevices)
	inventory := propDeviceInventory(proc)
	seen := make(map[string]struct{}, len(lease.DeviceIDs))
	for _, deviceID := range lease.DeviceIDs {
		_, duplicate := seen[deviceID]
		assert.False(t, duplicate, "duplicate device id %q in lease", deviceID)
		seen[deviceID] = struct{}{}
		healthy, owned := inventory[deviceID]
		require.True(t, owned, "device %q must belong to worker %s", deviceID, proc.ProcessID)
		assert.True(t, healthy, "new grant must only assign healthy device %q", deviceID)
	}
	assert.ElementsMatch(t, resp.DeviceIDs, lease.DeviceIDs)
}

func assertSchedulerInvariants(t *testing.T, st *State) {
	t.Helper()
	for pid, proc := range st.Processes {
		capacity := propExpectedCapacity(proc)
		inventory := propDeviceInventory(proc)
		activeCount := 0
		var usedCPU int64
		var usedMemory uint64
		allocatedDevices := make(map[string]struct{})
		for _, lease := range st.Leases {
			if lease.ProcessID != pid {
				continue
			}
			activeCount++
			assert.GreaterOrEqual(t, lease.MilliCPU, propFloorCPU, "worker %s lease %s CPU below floor", pid, lease.LeaseKey)
			assert.GreaterOrEqual(t, lease.MemoryBytes, propFloorMemory, "worker %s lease %s memory below floor", pid, lease.LeaseKey)
			usedCPU += lease.MilliCPU
			usedMemory += lease.MemoryBytes
			for _, deviceID := range lease.DeviceIDs {
				if _, duplicate := allocatedDevices[deviceID]; duplicate {
					t.Fatalf("worker %s allocated duplicate device %q", pid, deviceID)
				}
				allocatedDevices[deviceID] = struct{}{}
				if _, owned := inventory[deviceID]; !owned {
					t.Fatalf("worker %s allocated device %q outside inventory", pid, deviceID)
				}
			}
		}
		if usedCPU < 0 || usedCPU > capacity.MilliCPU {
			t.Fatalf("worker %s CPU drift: used=%d capacity=%d", pid, usedCPU, capacity.MilliCPU)
		}
		if usedMemory > uint64(capacity.MemoryBytes) {
			t.Fatalf("worker %s memory drift: used=%d capacity=%d", pid, usedMemory, capacity.MemoryBytes)
		}
		if len(allocatedDevices) > len(inventory) {
			t.Fatalf("worker %s allocated %d devices but inventory has %d", pid, len(allocatedDevices), len(inventory))
		}
		if proc.ActiveSlots != activeCount {
			t.Fatalf("worker %s ActiveSlots=%d active leases=%d", pid, proc.ActiveSlots, activeCount)
		}
		if activeCount > propMaxLeases {
			t.Fatalf("worker %s holds %d leases, exceeding safety guard %d", pid, activeCount, propMaxLeases)
		}
		if limit := propExpectedMaxConcurrency(proc.MaxConcurrency); activeCount > limit {
			t.Fatalf("worker %s holds %d leases, exceeding effective max concurrency %d", pid, activeCount, limit)
		}
	}

	for leaseID, lease := range st.Leases {
		if _, ok := st.Processes[lease.ProcessID]; !ok {
			t.Fatalf("lease %s references unknown process %s", leaseID, lease.ProcessID)
		}
		if lease.LeaseKey != "" {
			mapped, ok := st.LeaseKeys[lease.LeaseKey]
			if !ok || mapped != leaseID {
				t.Fatalf("lease key %q maps to %q, want %q", lease.LeaseKey, mapped, leaseID)
			}
		}
	}
	for key, leaseID := range st.LeaseKeys {
		lease, ok := st.Leases[leaseID]
		if !ok || lease.LeaseKey != key {
			t.Fatalf("lease key %q points to missing or mismatched lease %q", key, leaseID)
		}
	}
	pendingSeen := make(map[string]struct{}, len(st.PendingQueue))
	for _, claim := range st.PendingQueue {
		if claim.MilliCPU < propFloorCPU || claim.MemoryBytes < propFloorMemory {
			t.Fatalf("pending claim %q demand (%d,%d) below billing floor", claim.LeaseKey, claim.MilliCPU, claim.MemoryBytes)
		}
		if _, duplicate := pendingSeen[claim.LeaseKey]; duplicate {
			t.Fatalf("duplicate pending claim %q", claim.LeaseKey)
		}
		pendingSeen[claim.LeaseKey] = struct{}{}
		if _, active := st.LeaseKeys[claim.LeaseKey]; active {
			t.Fatalf("claim %q is both active and pending", claim.LeaseKey)
		}
	}
	if st.ActiveDrain != nil {
		if _, ok := st.Processes[st.ActiveDrain.TargetProcessID]; !ok {
			t.Fatalf("active drain targets missing process %q", st.ActiveDrain.TargetProcessID)
		}
	}
}

func assertZeroDrift(t *testing.T, st *State) {
	t.Helper()
	assert.Empty(t, st.Leases, "all leases must be released")
	assert.Empty(t, st.LeaseKeys, "all lease keys must be released")
	assert.Empty(t, st.PendingQueue, "all pending claims must be released")
	assert.Nil(t, st.ActiveDrain, "active drain reservation must be cleared")
	for pid, proc := range st.Processes {
		assert.Zero(t, proc.ActiveSlots, "worker %s ActiveSlots must be zero", pid)
		used, devices := leaseUsage(st, pid)
		assert.Zero(t, used.MilliCPU, "worker %s CPU usage must be zero", pid)
		assert.Zero(t, used.MemoryBytes, "worker %s memory usage must be zero", pid)
		assert.Empty(t, devices, "worker %s device usage must be zero", pid)
	}
}

func drainPropSim(t *testing.T, st *State, pol Policy, now time.Time) {
	t.Helper()
	for _, leaseID := range propSortedLeaseIDs(st) {
		verdict, resp, err := Release(st, pol, &regtypes.ReleaseSlotReq{LeaseID: leaseID}, now)
		require.NoError(t, err)
		require.Equal(t, ReleaseFreed, verdict)
		require.True(t, resp.Released)
	}
	for _, key := range propSortedPendingKeys(st) {
		verdict, resp, err := Release(st, pol, &regtypes.ReleaseSlotReq{LeaseKey: key}, now)
		require.NoError(t, err)
		require.Equal(t, ReleaseReservation, verdict)
		require.True(t, resp.Released)
	}
	assertZeroDrift(t, st)
}

func propDrain(sim *propSim) {
	drainPropSim(sim.t, &sim.st, sim.pol, sim.now)
	sim.now = sim.now.Add(regtypes.ClaimIssuanceRetention + time.Minute)
	Reconcile(&sim.st, sim.pol, sim.now)
	assertSchedulerInvariants(sim.t, &sim.st)
	assertZeroDrift(sim.t, &sim.st)
}

func propReleaseRandom(sim *propSim) {
	leaseIDs := propSortedLeaseIDs(&sim.st)
	pendingKeys := propSortedPendingKeys(&sim.st)
	switch op := propIntn(sim.rng, 100); {
	case op < 45 && len(leaseIDs) > 0:
		leaseID := leaseIDs[propIntn(sim.rng, len(leaseIDs))]
		lease := sim.st.Leases[leaseID]
		req := &regtypes.ReleaseSlotReq{}
		if propBool(sim.rng) {
			req.LeaseID = leaseID
		} else {
			req.LeaseKey = lease.LeaseKey
		}
		verdict, resp, err := Release(&sim.st, sim.pol, req, sim.now)
		require.NoError(sim.t, err)
		require.Equal(sim.t, ReleaseFreed, verdict)
		require.NotNil(sim.t, resp)
		require.True(sim.t, resp.Released)
		if req.LeaseID != "" {
			assert.Equal(sim.t, lease.LeaseKey, req.LeaseKey)
		}
		sim.freed++
	case op < 75 && len(pendingKeys) > 0:
		key := pendingKeys[propIntn(sim.rng, len(pendingKeys))]
		verdict, resp, err := Release(&sim.st, sim.pol, &regtypes.ReleaseSlotReq{LeaseKey: key}, sim.now)
		require.NoError(sim.t, err)
		require.Equal(sim.t, ReleaseReservation, verdict)
		require.NotNil(sim.t, resp)
		require.True(sim.t, resp.Released)
		sim.reservation++
	default:
		key := propNextKey(sim)
		verdict, resp, err := Release(&sim.st, sim.pol, &regtypes.ReleaseSlotReq{LeaseKey: key}, sim.now)
		require.NoError(sim.t, err)
		require.Equal(sim.t, ReleaseClosed, verdict)
		require.NotNil(sim.t, resp)
		assert.False(sim.t, resp.Released)
		sim.closed++
	}
}

func propHeartbeat(sim *propSim) {
	sim.heartbeats++
	defs := propWorkerDefinitions()
	def := defs[propIntn(sim.rng, len(defs))]
	proc := sim.st.Processes[def.id]
	verdict, resp, err := Heartbeat(&sim.st, &regtypes.HeartbeatReq{
		ProcessID: def.id,
		Devices:   propCloneDevicesWithHealth(sim.rng, proc.Devices),
	}, sim.now)
	require.NoError(sim.t, err)
	require.Equal(sim.t, HeartbeatAccepted, verdict)
	require.NotNil(sim.t, resp)
	assert.Equal(sim.t, regtypes.StatusHealthy, resp.Status)
}

func propUpdateTaints(sim *propSim) {
	sim.taints++
	defs := propWorkerDefinitions()
	def := defs[propIntn(sim.rng, len(defs))]
	pool := []string{"gpu", "canary", "spot"}
	req := &regtypes.UpdateTaintsReq{ProcessID: def.id}
	switch propIntn(sim.rng, 3) {
	case 0:
		req.Mode = regtypes.TaintUpdateModeSet
		req.Taints = propSubset(sim.rng, pool)
	case 1:
		req.Mode = regtypes.TaintUpdateModeAdd
		req.Add = []string{pool[propIntn(sim.rng, len(pool))]}
	default:
		req.Mode = regtypes.TaintUpdateModeRemove
		req.Remove = []string{pool[propIntn(sim.rng, len(pool))]}
	}
	_, resp, err := UpdateTaints(&sim.st, sim.pol, req, sim.now)
	require.NoError(sim.t, err)
	require.NotNil(sim.t, resp)
}

func propRandomClaim(sim *propSim, key string, noQueue bool) *regtypes.ClaimSlotReq {
	req := &regtypes.ClaimSlotReq{
		LeaseKey:       key,
		OwnerActorType: "TaskActor",
		OwnerActorID:   "owner",
		RunID:          "run-prop",
		NodeAddr:       "node-prop",
		IssuedAt:       sim.now,
		NoQueue:        noQueue,
	}
	switch propIntn(sim.rng, 10) {
	case 0:
		req.MilliCPU, req.MemoryBytes = 0, 0
	case 1:
		req.MilliCPU, req.MemoryBytes = -1, 0
	case 2:
		req.MilliCPU, req.MemoryBytes = 1, 1
	case 3:
		req.MilliCPU, req.MemoryBytes = propFloorCPU-1, propFloorMemory-1
	case 4:
		req.MilliCPU, req.MemoryBytes = propFloorCPU, propFloorMemory
	case 5:
		req.MilliCPU, req.MemoryBytes = 100, 128<<20
	case 6:
		req.MilliCPU, req.MemoryBytes = 200, 256<<20
	case 7:
		req.MilliCPU, req.MemoryBytes = 500, 512<<20
	case 8:
		req.MilliCPU, req.MemoryBytes = 3000, 3<<30
	default:
		req.MilliCPU, req.MemoryBytes = 50_000, 10<<30
	}
	if propIntn(sim.rng, 100) < 40 {
		if propIntn(sim.rng, 100) < 75 {
			req.RequestedDevices = []wontonsched.RequestedDevice{{Name: "gpu", Count: 1}}
		} else {
			req.RequestedDevices = []wontonsched.RequestedDevice{{Name: "nvidia/gpu", Count: 2}}
		}
	}
	switch propIntn(sim.rng, 10) {
	case 0, 1:
		req.Executor = ""
	case 2, 3, 4:
		req.Executor = "sofa"
	case 5, 6, 7:
		req.Executor = "r42"
	case 8:
		req.Executor = "gpu-runner"
	default:
		req.Executor = "missing-executor"
	}
	req.RequireHostSandbox = propIntn(sim.rng, 100) < 15
	if propIntn(sim.rng, 100) < 50 {
		req.Tolerations = propSubset(sim.rng, []string{"gpu", "canary", "spot"})
	}
	switch propIntn(sim.rng, 10) {
	case 0, 1:
		req.RequiredArch = "linux/amd64"
	case 2:
		req.RequiredArch = "linux/arm64"
	default:
		req.RequiredArch = ""
	}
	return req
}

func propWorkerDefinitions() []propWorkerDef {
	return []propWorkerDef{
		{
			id:                "w-alpha",
			appID:             "app-w-alpha",
			maxConcurrency:    0,
			arch:              "linux/amd64",
			allocatableCPU:    4000,
			allocatableMemory: 4 << 30,
			executors:         []string{"sofa", "r42"},
			allowHostSandbox:  true,
			devices:           propDeviceGroups("alpha", 4),
		},
		{
			id:                "w-beta",
			appID:             "app-w-beta",
			maxConcurrency:    2,
			arch:              "linux/amd64",
			allocatableCPU:    600,
			allocatableMemory: 512 << 20,
			executors:         []string{"sofa"},
			allowHostSandbox:  false,
			devices:           propDeviceGroups("beta", 2),
		},
		{
			id:                "w-fallback",
			appID:             "app-w-fallback",
			maxConcurrency:    0,
			arch:              "linux/arm64",
			allocatableCPU:    0,
			allocatableMemory: 0,
			executors:         []string{"r42"},
			allowHostSandbox:  true,
		},
		{
			id:                "w-guard",
			appID:             "app-w-guard",
			maxConcurrency:    1000,
			arch:              "linux/amd64",
			allocatableCPU:    1_000_000,
			allocatableMemory: 1 << 40,
			executors:         []string{"sofa", "r42", "gpu-runner"},
			allowHostSandbox:  true,
			devices:           propDeviceGroups("guard", 4),
		},
	}
}

func propDeviceGroups(prefix string, count int) []wontonsched.NodeDeviceGroup {
	instances := make([]wontonsched.DeviceInstance, 0, count)
	for i := 0; i < count; i++ {
		instances = append(instances, wontonsched.DeviceInstance{
			ID:      fmt.Sprintf("%s-gpu-%d", prefix, i),
			Healthy: true,
		})
	}
	return []wontonsched.NodeDeviceGroup{{
		Vendor:     "nvidia",
		Type:       "gpu",
		Model:      "A100",
		Attributes: map[string]string{"memory": "40960"},
		Instances:  instances,
	}}
}

func propCloneDevicesWithHealth(r *propPRNG, groups []wontonsched.NodeDeviceGroup) []wontonsched.NodeDeviceGroup {
	if len(groups) == 0 {
		return nil
	}
	out := make([]wontonsched.NodeDeviceGroup, len(groups))
	for i, group := range groups {
		out[i] = group
		if group.Attributes != nil {
			attrs := make(map[string]string, len(group.Attributes))
			for key, value := range group.Attributes {
				attrs[key] = value
			}
			out[i].Attributes = attrs
		}
		instances := make([]wontonsched.DeviceInstance, len(group.Instances))
		for j, instance := range group.Instances {
			instances[j] = instance
			instances[j].Healthy = propIntn(r, 100) < 75
		}
		out[i].Instances = instances
	}
	return out
}

func propDeviceInventory(proc regtypes.ProcessRecord) map[string]bool {
	inventory := make(map[string]bool)
	for _, group := range proc.Devices {
		for _, instance := range group.Instances {
			inventory[instance.ID] = instance.Healthy
		}
	}
	return inventory
}

func propExpectedCapacity(proc regtypes.ProcessRecord) wontonsched.ResourceTuple {
	cpu := proc.AllocatableMilliCPU
	if cpu <= 0 {
		cpu = int64(propFallbackUnits) * propFloorCPU
	}
	memory := proc.AllocatableMemoryBytes
	if memory == 0 {
		memory = uint64(propFallbackUnits) * propFloorMemory
	}
	return wontonsched.ResourceTuple{MilliCPU: cpu, MemoryBytes: int64(memory)}
}

func propExpectedMaxConcurrency(value int) int {
	if value <= 0 || value > propMaxLeases {
		return propMaxLeases
	}
	return value
}

func propApplyBillingFloor(cpu int64, memory uint64) (int64, uint64) {
	if cpu < propFloorCPU {
		cpu = propFloorCPU
	}
	if memory < propFloorMemory {
		memory = propFloorMemory
	}
	return cpu, memory
}

func propCurrentUsage(st *State, processID string) wontonsched.ResourceTuple {
	var used wontonsched.ResourceTuple
	for _, lease := range st.Leases {
		if lease.ProcessID != processID {
			continue
		}
		used.MilliCPU += lease.MilliCPU
		used.MemoryBytes += int64(lease.MemoryBytes)
	}
	return used
}

func propPickCapacity(r *propPRNG, used wontonsched.ResourceTuple) (int64, uint64) {
	fallbackCPU := int64(propFallbackUnits) * propFloorCPU
	fallbackMemory := uint64(propFallbackUnits) * propFloorMemory
	tiers := []struct {
		cpu    int64
		memory uint64
	}{
		{0, 0},
		{2000, 2 << 30},
		{4000, 4 << 30},
		{100000, 100 << 30},
		{1000000, 1 << 40},
	}
	tier := tiers[propIntn(r, len(tiers))]
	if tier.cpu == 0 && tier.memory == 0 {
		if used.MilliCPU <= fallbackCPU && used.MemoryBytes <= int64(fallbackMemory) {
			return 0, 0
		}
		tier.cpu, tier.memory = 4000, 4<<30
	}
	cpu, memory := tier.cpu, tier.memory
	if cpu < used.MilliCPU {
		cpu = used.MilliCPU + 1000
	}
	if memory < uint64(used.MemoryBytes) {
		memory = uint64(used.MemoryBytes) + (1 << 30)
	}
	return cpu, memory
}

func propPickExecutors(r *propPRNG, base []string) []string {
	switch propIntn(r, 10) {
	case 0, 1:
		return nil
	case 2:
		return []string{"sofa"}
	case 3:
		return []string{"r42"}
	case 4:
		return []string{"sofa", "r42", "gpu-runner"}
	default:
		return append([]string(nil), base...)
	}
}

func propPickArch(r *propPRNG, base string) string {
	if propIntn(r, 100) < 80 {
		return base
	}
	if base == "linux/arm64" {
		return "linux/amd64"
	}
	return "linux/arm64"
}

func propSubset(r *propPRNG, pool []string) []string {
	out := make([]string, 0, len(pool))
	for _, item := range pool {
		if propBool(r) {
			out = append(out, item)
		}
	}
	return out
}

func propNewPRNG(seed uint64) *propPRNG {
	if seed == 0 {
		seed = 0x9e3779b97f4a7c15
	}
	return &propPRNG{state: seed}
}

func propNext(r *propPRNG) uint64 {
	r.state += 0x9e3779b97f4a7c15
	z := r.state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func propIntn(r *propPRNG, n int) int {
	if n <= 0 {
		return 0
	}
	return int(propNext(r) % uint64(n))
}

func propBool(r *propPRNG) bool {
	return propNext(r)&1 == 1
}

func propNextKey(sim *propSim) string {
	sim.seq++
	return fmt.Sprintf("s%d-k%d", sim.seed, sim.seq)
}

func propSortedLeaseIDs(st *State) []string {
	ids := make([]string, 0, len(st.Leases))
	for id := range st.Leases {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func propSortedLeaseKeys(st *State) []string {
	keys := make([]string, 0, len(st.LeaseKeys))
	for key := range st.LeaseKeys {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func propSortedPendingKeys(st *State) []string {
	keys := make([]string, 0, len(st.PendingQueue))
	for _, claim := range st.PendingQueue {
		keys = append(keys, claim.LeaseKey)
	}
	sort.Strings(keys)
	return keys
}

func propSortedClosedKeys(st *State) []string {
	keys := make([]string, 0, len(st.ClosedClaims))
	for key := range st.ClosedClaims {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func saturatedClaim(key, executor string, milliCPU int64, memoryBytes uint64, now time.Time) *regtypes.ClaimSlotReq {
	return &regtypes.ClaimSlotReq{
		LeaseKey:       key,
		OwnerActorType: "TaskActor",
		OwnerActorID:   "owner",
		Executor:       executor,
		IssuedAt:       now,
		MilliCPU:       milliCPU,
		MemoryBytes:    memoryBytes,
	}
}
