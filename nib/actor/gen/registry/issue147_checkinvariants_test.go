package registry

import (
	"context"
	"testing"
	"time"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	registrydomain "github.com/lonegunmanb/sofa/nib/actor/registry/domain"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func issue147ValidCtrl() RegistryCtrl {
	ctrl := defaultRegistryCtrl()
	ctrl.WorkerStatus["w1"] = "HEALTHY"
	ctrl.WorkerMaxSlots["w1"] = 4
	ctrl.WorkerSlots["w1"] = 1
	ctrl.ReadyWorkers = []string{"w1"}
	ctrl.ClaimHeld["taskA|g9|a1|c1"] = true
	ctrl.ClaimWorker["taskA|g9|a1|c1"] = "w1"
	ctrl.OwnerActiveGen["4:run1:nodeA"] = 2
	ctrl.OwnerPendingGen["4:run1:nodeA"] = 4
	ctrl.DrainActive = true
	ctrl.DrainPhase = "RESERVED"
	ctrl.DrainHolder = "taskA|g1|a1|c1"
	ctrl.DrainOwner = "4:run1:nodeA"
	ctrl.DrainGen = 5
	ctrl.DrainEpoch = 3
	return ctrl
}

func issue147ValidDomain() RegistryDomain {
	dom := NewRegistryDomain()
	dom.Leases["taskA|g9|a1|c1"] = regtypes.SlotLease{
		LeaseKey: "taskA|g9|a1|c1",
		RunID:    "run1",
		NodeAddr: "nodeA",
	}
	dom.PendingQueue = append(dom.PendingQueue, regtypes.PendingClaim{
		LeaseKey: "taskA|g1|a1|c1",
		RunID:    "run1",
		NodeAddr: "nodeA",
	})
	dom.ActiveDrain = &regtypes.DrainReservation{
		LeaseKey:   "taskA|g1|a1|c1",
		RunID:      "run1",
		NodeAddr:   "nodeA",
		Generation: 5,
	}
	dom.DrainEpoch = 3
	return dom
}

func TestIssue147_CheckInvariants_NegativeControls(t *testing.T) {
	t.Parallel()

	require.NoError(t, CheckInvariants(issue147ValidCtrl()))

	cases := []struct {
		name   string
		mutate func(*RegistryCtrl)
		want   string
	}{
		{
			name: "QC-004_sweep_clears_live_drain_consistency",
			mutate: func(ctrl *RegistryCtrl) {
				ctrl.DrainActive = true
				ctrl.DrainPhase = "IDLE"
			},
			want: "Inv_ConsistentDrainState",
		},
		{
			name: "reserved_phase_without_active_flag",
			mutate: func(ctrl *RegistryCtrl) {
				ctrl.DrainActive = false
				ctrl.DrainPhase = "RESERVED"
			},
			want: "Inv_ConsistentDrainState",
		},
		{
			name: "drain_holder_also_leased",
			mutate: func(ctrl *RegistryCtrl) {
				ctrl.DrainHolder = "c1"
				ctrl.ClaimHeld["c1"] = true
			},
			want: "Inv_DrainHolderNotLeased",
		},
		{
			name: "pending_does_not_advance_past_active",
			mutate: func(ctrl *RegistryCtrl) {
				ctrl.OwnerPendingGen = map[string]uint64{"o1": 2}
				ctrl.OwnerActiveGen = map[string]uint64{"o1": 2}
				ctrl.DrainActive = false
				ctrl.DrainPhase = "IDLE"
				ctrl.DrainHolder = "none"
				ctrl.DrainOwner = "none"
				ctrl.DrainGen = 0
			},
			want: "Inv_NoSupersededPendingOrDrain",
		},
		{
			name: "drain_owner_without_generation",
			mutate: func(ctrl *RegistryCtrl) {
				ctrl.DrainOwner = "o1"
				ctrl.DrainGen = 0
				ctrl.OwnerActiveGen = map[string]uint64{}
				ctrl.OwnerPendingGen = map[string]uint64{}
			},
			want: "Inv_NoSupersededPendingOrDrain",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := issue147ValidCtrl()
			tc.mutate(&ctrl)
			err := CheckInvariants(ctrl)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestIssue147_VerifyDomainParity_NegativeControls(t *testing.T) {
	t.Parallel()
	logic := NewRegistryLogic()

	validCtrl := issue147ValidCtrl()
	validDom := issue147ValidDomain()
	require.NoError(t, CheckInvariants(validCtrl))
	require.NoError(t, logic.VerifyDomainParity(validCtrl, validDom))

	cases := []struct {
		name   string
		mutate func(*RegistryCtrl, *RegistryDomain)
		want   string
	}{
		{
			name: "QC-001_retarget_losing_drain_projection",
			mutate: func(ctrl *RegistryCtrl, _ *RegistryDomain) {
				// Domain retargeted ActiveDrain but the control projection kept
				// the superseded holder key.
				ctrl.DrainHolder = "taskA|stale|a1|c1"
			},
			want: "disagrees with domain ActiveDrain",
		},
		{
			name: "QC-001_lost_drain_owner_projection",
			mutate: func(ctrl *RegistryCtrl, _ *RegistryDomain) {
				ctrl.DrainOwner = "none"
				ctrl.DrainGen = 0
			},
			want: "disagrees with domain ActiveDrain owner",
		},
		{
			name: "QC-002_leaked_owner_active_gen",
			mutate: func(ctrl *RegistryCtrl, _ *RegistryDomain) {
				ctrl.OwnerActiveGen["4:ghost:nodeX"] = 1
			},
			want: "leaked owner",
		},
		{
			name: "QC-004_sweep_clears_live_drain",
			mutate: func(ctrl *RegistryCtrl, _ *RegistryDomain) {
				ctrl.DrainActive = false
				ctrl.DrainPhase = "IDLE"
				ctrl.DrainHolder = "none"
				ctrl.DrainOwner = "none"
				ctrl.DrainGen = 0
			},
			want: "disagrees with domain ActiveDrain",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := issue147ValidCtrl()
			dom := issue147ValidDomain()
			tc.mutate(&ctrl, &dom)
			err := logic.VerifyDomainParity(ctrl, dom)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestIssue147_VerifyDomainParity_ToleratesLegacyUpgradeProjection(t *testing.T) {
	t.Parallel()
	logic := NewRegistryLogic()
	ctrl := issue147ValidCtrl()
	ctrl.OwnerActiveGen = map[string]uint64{}
	dom := issue147ValidDomain()
	require.NoError(t, VerifyDomainParityLegacyUpgrade(ctrl, dom))
	require.Error(t, logic.VerifyDomainParity(ctrl, dom))
}

type issue147FaultyLogic struct {
	*RegistryLogic
	claimFault func(RegistryDomain, regtypes.ClaimProjection) (RegistryDomain, regtypes.ClaimProjection)
	sweepFault func(RegistryDomain, regtypes.SweepProjection) (RegistryDomain, regtypes.SweepProjection)
	probeFault func(RegistryDomain, regtypes.ProbeProjection) (RegistryDomain, regtypes.ProbeProjection)
}

func (f *issue147FaultyLogic) ClaimSlot(ctrl RegistryCtrl, dom RegistryDomain, req *regtypes.ClaimSlotReq) (RegistryDomain, regtypes.ClaimProjection, *regtypes.ClaimSlotResp, error) {
	dom, proj, resp, err := f.RegistryLogic.ClaimSlot(ctrl, dom, req)
	if err == nil && f.claimFault != nil {
		dom, proj = f.claimFault(dom, proj)
	}
	return dom, proj, resp, err
}

func (f *issue147FaultyLogic) Sweep(ctrl RegistryCtrl, dom RegistryDomain, req LivenessSweepRequest) (RegistryDomain, regtypes.SweepProjection, *LivenessSweepAck, error) {
	dom, proj, ack, err := f.RegistryLogic.Sweep(ctrl, dom, req)
	if err == nil && f.sweepFault != nil {
		dom, proj = f.sweepFault(dom, proj)
	}
	return dom, proj, ack, err
}

func (f *issue147FaultyLogic) AdjudicateProbe(ctrl RegistryCtrl, dom RegistryDomain, req *regtypes.ReportProbeResultsReq) (RegistryDomain, regtypes.ProbeProjection, *regtypes.ReportProbeResultsResp, error) {
	dom, proj, resp, err := f.RegistryLogic.AdjudicateProbe(ctrl, dom, req)
	if err == nil && f.probeFault != nil {
		dom, proj = f.probeFault(dom, proj)
	}
	return dom, proj, resp, err
}

func issue147Now() time.Time {
	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
}

func issue147RuntimeActor(t *testing.T) (*ProcessRegistryActor, *actorrt.MemStateManager, *RegistryLogic) {
	t.Helper()
	now := issue147Now()
	return issue147RuntimeActorAt(t, func() time.Time { return now })
}

func issue147RuntimeActorAt(t *testing.T, clock func() time.Time) (*ProcessRegistryActor, *actorrt.MemStateManager, *RegistryLogic) {
	t.Helper()
	sm := actorrt.NewMemStateManager()
	a := NewProcessRegistryActor(Options{
		Clock:          clock,
		Now:            clock,
		SchedulerAlg:   wontonsched.ScoringSpread,
		SuspectTimeout: 15 * time.Second,
		ProbeInterval:  3 * time.Second,
		DeadThreshold:  3,
	})
	a.SetID(regtypes.GlobalActorID)
	a.SetStateManager(sm)
	logic, ok := a.logic.(*RegistryLogic)
	require.True(t, ok, "generated actor logic must be *RegistryLogic")
	return a, sm, logic
}

func issue147RegisterWorker(t *testing.T, a *ProcessRegistryActor) {
	t.Helper()
	_, err := a.RegisterProcess(context.Background(), &regtypes.RegisterProcessReq{
		ProcessID:              "w1",
		AppID:                  "app-w1",
		MaxConcurrency:         1,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 << 30,
		SupportedExecutors:     []string{"sofa"},
	})
	require.NoError(t, err)
}

func issue147ClaimReq(key, runID, nodeAddr string) *regtypes.ClaimSlotReq {
	return &regtypes.ClaimSlotReq{
		LeaseKey:       key,
		RunID:          runID,
		NodeAddr:       nodeAddr,
		OwnerActorType: regtypes.ActorType,
		OwnerActorID:   "run-test::node.a",
		Executor:       "sofa",
		MilliCPU:       1000,
		MemoryBytes:    1 << 30,
		IssuedAt:       issue147Now(),
	}
}

func issue147ClaimOK(t *testing.T, a *ProcessRegistryActor, key, runID, nodeAddr string) *regtypes.ClaimSlotResp {
	t.Helper()
	resp, err := a.ClaimSlot(context.Background(), issue147ClaimReq(key, runID, nodeAddr))
	require.NoError(t, err)
	require.NotNil(t, resp)
	return resp
}

func issue147LoadEnvelope(t *testing.T, sm *actorrt.MemStateManager) actorrt.PersistedEnvelope[RegistryCtrl, RegistryDomain] {
	t.Helper()
	var env actorrt.PersistedEnvelope[RegistryCtrl, RegistryDomain]
	require.NoError(t, sm.Get(context.Background(), actorrt.KeyActorEnvelope, &env))
	return env
}

func issue147SetupPendingDrain(t *testing.T) (*ProcessRegistryActor, *actorrt.MemStateManager, *RegistryLogic) {
	t.Helper()
	a, sm, logic := issue147RuntimeActor(t)
	issue147RegisterWorker(t, a)
	require.True(t, issue147ClaimOK(t, a, "warm|g1|a0|c1", "run-warm", "node.warm").Granted)
	require.True(t, issue147ClaimOK(t, a, "taskA|g3|a1|c1", "run1", "nodeA").Pending)
	return a, sm, logic
}

func issue147SetupRetargetDrain(t *testing.T) (*ProcessRegistryActor, *actorrt.MemStateManager, *RegistryLogic) {
	t.Helper()
	now := issue147Now()
	clock := func() time.Time { return now }
	a, sm, logic := issue147RuntimeActorAt(t, clock)
	issue147RegisterWorker(t, a)
	require.True(t, issue147ClaimOK(t, a, "warm|g1|a0|c1", "run-warm", "node.warm").Granted)
	require.True(t, issue147ClaimOK(t, a, "taskA|g3|a1|c1", "run1", "nodeA").Pending)
	now = now.Add(time.Second)
	require.True(t, issue147ClaimOK(t, a, "taskB|g1|a1|c1", "run2", "nodeB").Pending)
	now = now.Add(time.Second)
	return a, sm, logic
}

func TestIssue147_RuntimeHook_FirstTransitionNegativeControls(t *testing.T) {
	t.Parallel()

	t.Run("QC-001_retarget_losing_drain_projection", func(t *testing.T) {
		t.Parallel()
		a, sm, logic := issue147SetupRetargetDrain(t)
		before := issue147LoadEnvelope(t, sm)
		require.NotNil(t, before.Domain.ActiveDrain)
		staleHolder := before.Domain.ActiveDrain.LeaseKey
		staleOwner := before.Control.DrainOwner
		staleGen := before.Control.DrainGen
		a.logic = &issue147FaultyLogic{
			RegistryLogic: logic,
			claimFault: func(dom RegistryDomain, proj regtypes.ClaimProjection) (RegistryDomain, regtypes.ClaimProjection) {
				proj.DrainHolderKey = staleHolder
				proj.DrainHolderOwner = staleOwner
				proj.DrainHolderGen = staleGen
				return dom, proj
			},
		}
		_, err := a.ClaimSlot(context.Background(), issue147ClaimReq("taskA|g4|a1|c1", "run1", "nodeA"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "domain parity")
		assert.Contains(t, err.Error(), "disagrees with domain ActiveDrain")
		after := issue147LoadEnvelope(t, sm)
		assert.Equal(t, before.Control, after.Control)
		require.NotNil(t, after.Domain.ActiveDrain)
		assert.Equal(t, staleHolder, after.Domain.ActiveDrain.LeaseKey)
	})

	t.Run("QC-002_leaked_owner_active_gen", func(t *testing.T) {
		t.Parallel()
		a, sm, logic := issue147RuntimeActor(t)
		issue147RegisterWorker(t, a)
		before := issue147LoadEnvelope(t, sm)
		a.logic = &issue147FaultyLogic{
			RegistryLogic: logic,
			claimFault: func(dom RegistryDomain, proj regtypes.ClaimProjection) (RegistryDomain, regtypes.ClaimProjection) {
				if proj.Outcome() == regtypes.ClaimGranted {
					proj.OwnerKey = "4:ghost:nodeX"
				}
				return dom, proj
			},
		}
		_, err := a.ClaimSlot(context.Background(), issue147ClaimReq("taskA|g1|a1|c1", "run1", "nodeA"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "domain parity")
		assert.Contains(t, err.Error(), "leaked owner")
		after := issue147LoadEnvelope(t, sm)
		assert.Equal(t, before.Control, after.Control)
		assert.Empty(t, after.Domain.Leases)
	})

	t.Run("QC-004_sweep_clears_live_drain", func(t *testing.T) {
		t.Parallel()
		a, sm, logic := issue147SetupPendingDrain(t)
		before := issue147LoadEnvelope(t, sm)
		require.NotNil(t, before.Domain.ActiveDrain)
		drainKey := before.Domain.ActiveDrain.LeaseKey
		a.logic = &issue147FaultyLogic{
			RegistryLogic: logic,
			sweepFault: func(dom RegistryDomain, _ regtypes.SweepProjection) (RegistryDomain, regtypes.SweepProjection) {
				return dom, regtypes.SweepProjection{Outcome: regtypes.SweepApplied}
			},
		}
		_, err := a.LivenessSweep(context.Background(), LivenessSweepRequest{Epoch: 1})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "domain parity")
		assert.Contains(t, err.Error(), "disagrees with domain ActiveDrain")
		after := issue147LoadEnvelope(t, sm)
		assert.Equal(t, before.Control, after.Control)
		assert.True(t, after.Control.DrainActive)
		require.NotNil(t, after.Domain.ActiveDrain)
		assert.Equal(t, drainKey, after.Domain.ActiveDrain.LeaseKey)
	})
}

func issue147RegisterWorkerWithID(t *testing.T, a *ProcessRegistryActor, id string, maxConcurrency int) {
	t.Helper()
	_, err := a.RegisterProcess(context.Background(), &regtypes.RegisterProcessReq{
		ProcessID:              id,
		AppID:                  "app-" + id,
		MaxConcurrency:         maxConcurrency,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 << 30,
		SupportedExecutors:     []string{"sofa"},
	})
	require.NoError(t, err)
}

func issue147ClaimReqAt(key, runID, nodeAddr string, issuedAt time.Time) *regtypes.ClaimSlotReq {
	req := issue147ClaimReq(key, runID, nodeAddr)
	req.IssuedAt = issuedAt
	return req
}

func issue147RuntimeActorWithThreshold(t *testing.T, clock func() time.Time, deadThreshold int) (*ProcessRegistryActor, *actorrt.MemStateManager, *RegistryLogic) {
	t.Helper()
	sm := actorrt.NewMemStateManager()
	a := NewProcessRegistryActor(Options{
		Clock:          clock,
		Now:            clock,
		SchedulerAlg:   wontonsched.ScoringSpread,
		SuspectTimeout: 15 * time.Second,
		ProbeInterval:  3 * time.Second,
		DeadThreshold:  deadThreshold,
	})
	a.SetID(regtypes.GlobalActorID)
	a.SetStateManager(sm)
	logic, ok := a.logic.(*RegistryLogic)
	require.True(t, ok, "generated actor logic must be *RegistryLogic")
	return a, sm, logic
}

func TestIssue147_RealSweep_IssuanceGCWithLiveDrain(t *testing.T) {
	t.Parallel()
	now := issue147Now()
	clock := func() time.Time { return now }
	a, sm, _ := issue147RuntimeActorAt(t, clock)
	issue147RegisterWorker(t, a)

	oldReq := issue147ClaimReqAt("old|g1|a0|c1", "run-old", "node-old", now)
	oldResp, err := a.ClaimSlot(context.Background(), oldReq)
	require.NoError(t, err)
	require.True(t, oldResp.Granted)
	_, err = a.ReleaseSlot(context.Background(), &regtypes.ReleaseSlotReq{LeaseID: oldResp.LeaseID})
	require.NoError(t, err)
	require.True(t, issue147ClaimOK(t, a, "warm|g1|a0|c1", "run-warm", "node.warm").Granted)
	require.True(t, issue147ClaimOK(t, a, "taskA|g3|a1|c1", "run1", "nodeA").Pending)
	liveBefore := issue147LoadEnvelope(t, sm)
	require.NotNil(t, liveBefore.Domain.ActiveDrain)
	drainKey := liveBefore.Domain.ActiveDrain.LeaseKey
	require.Contains(t, liveBefore.Domain.ClaimIssuances, "old|g1|a0|c1")

	now = now.Add(regtypes.ClaimIssuanceRetention + time.Minute)
	_, err = a.Heartbeat(context.Background(), &regtypes.HeartbeatReq{ProcessID: "w1"})
	require.NoError(t, err)
	retry, err := a.ClaimSlot(context.Background(), issue147ClaimReqAt("taskA|g3|a1|c1", "run1", "nodeA", now))
	require.NoError(t, err)
	require.True(t, retry.Pending)

	ack, err := a.LivenessSweep(context.Background(), LivenessSweepRequest{Epoch: 1})
	require.NoError(t, err, "issuance-only GC must not be rejected by parity while an unrelated drain is live")
	require.NotNil(t, ack)
	assert.True(t, ack.Swept)

	after := issue147LoadEnvelope(t, sm)
	assert.NotContains(t, after.Domain.ClaimIssuances, "old|g1|a0|c1")
	require.NotNil(t, after.Domain.ActiveDrain)
	assert.Equal(t, drainKey, after.Domain.ActiveDrain.LeaseKey)
	assert.True(t, after.Control.DrainActive)
	assert.Equal(t, "RESERVED", after.Control.DrainPhase)
	assert.Equal(t, drainKey, after.Control.DrainHolder)
}

func TestIssue147_RealProbe_UnrelatedWorkerDeathPreservesDrain(t *testing.T) {
	t.Parallel()
	now := issue147Now()
	clock := func() time.Time { return now }
	a, sm, _ := issue147RuntimeActorWithThreshold(t, clock, 3)
	issue147RegisterWorkerWithID(t, a, "w1", 1)
	issue147RegisterWorkerWithID(t, a, "w2", 1)
	require.True(t, issue147ClaimOK(t, a, "warmA|g1|a0|c1", "run-warm-a", "node.warm-a").Granted)
	require.True(t, issue147ClaimOK(t, a, "warmB|g1|a0|c1", "run-warm-b", "node.warm-b").Granted)
	require.True(t, issue147ClaimOK(t, a, "taskA|g3|a1|c1", "run1", "nodeA").Pending)
	before := issue147LoadEnvelope(t, sm)
	require.NotNil(t, before.Domain.ActiveDrain)
	require.Equal(t, "w1", before.Domain.ActiveDrain.TargetProcessID)
	drainKey := before.Domain.ActiveDrain.LeaseKey

	now = now.Add(20 * time.Second)
	_, err := a.Heartbeat(context.Background(), &regtypes.HeartbeatReq{ProcessID: "w1"})
	require.NoError(t, err)
	retry, err := a.ClaimSlot(context.Background(), issue147ClaimReqAt("taskA|g3|a1|c1", "run1", "nodeA", now))
	require.NoError(t, err)
	require.True(t, retry.Pending)

	var target regtypes.ProbeTargetSnapshot
	suspectEnv := issue147LoadEnvelope(t, sm)
	for i := 0; i < 3; i++ {
		_, err = a.LivenessSweep(context.Background(), LivenessSweepRequest{Epoch: 1})
		require.NoError(t, err)
		suspectEnv = issue147LoadEnvelope(t, sm)
		require.Len(t, suspectEnv.Domain.ProbeTargets, 1)
		target = suspectEnv.Domain.ProbeTargets[0]
		require.Equal(t, "w2", target.ProcessID)
		resp, probeErr := a.ReportProbeResults(context.Background(), &regtypes.ReportProbeResultsReq{
			Results: []regtypes.ProbeResultItem{{
				ProcessID:           "w2",
				ProbeNonce:          target.ProbeNonce,
				SnapshotHeartbeated: target.SnapshotHeartbeated,
				Healthy:             false,
				ErrorMessage:        "connection refused",
			}},
		})
		require.NoError(t, probeErr)
		require.NotNil(t, resp)
		if i < 2 {
			require.Equal(t, 0, resp.DeadProcesses)
		} else {
			require.Equal(t, 1, resp.DeadProcesses)
		}
	}
	after := issue147LoadEnvelope(t, sm)
	assert.Equal(t, regtypes.StatusDead, after.Domain.Processes["w2"].Status)
	require.NotNil(t, after.Domain.ActiveDrain)
	assert.Equal(t, drainKey, after.Domain.ActiveDrain.LeaseKey)
	assert.True(t, after.Control.DrainActive)
	assert.Equal(t, drainKey, after.Control.DrainHolder)
}

func TestIssue147_RealSweep_RetiredFenceExpiryCollectsOwner(t *testing.T) {
	t.Parallel()
	now := issue147Now()
	clock := func() time.Time { return now }
	a, sm, _ := issue147RuntimeActorWithThreshold(t, clock, 1)
	issue147RegisterWorker(t, a)
	require.True(t, issue147ClaimOK(t, a, "taskA|g3|a1|c1", "run1", "nodeA").Granted)
	owner := registrydomain.OwnerScopeKey("run1", "nodeA")
	denv := issue147LoadEnvelope(t, sm)
	require.NotZero(t, denv.Control.OwnerActiveGen[owner])

	now = now.Add(20 * time.Second)
	_, err := a.LivenessSweep(context.Background(), LivenessSweepRequest{Epoch: 1})
	require.NoError(t, err)
	dispatched := issue147LoadEnvelope(t, sm)
	require.Len(t, dispatched.Domain.ProbeTargets, 1)
	target := dispatched.Domain.ProbeTargets[0]
	resp, err := a.ReportProbeResults(context.Background(), &regtypes.ReportProbeResultsReq{
		Results: []regtypes.ProbeResultItem{{
			ProcessID:           "w1",
			ProbeNonce:          target.ProbeNonce,
			SnapshotHeartbeated: target.SnapshotHeartbeated,
			Healthy:             false,
			ErrorMessage:        "connection refused",
		}},
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, 1, resp.DeadProcesses)
	deadEnv := issue147LoadEnvelope(t, sm)
	require.Contains(t, deadEnv.Domain.ClaimIssuances, "taskA|g3|a1|c1")
	require.NotZero(t, deadEnv.Domain.ClaimIssuances["taskA|g3|a1|c1"].RetiredAt)
	require.NotZero(t, deadEnv.Control.OwnerActiveGen[owner])

	now = now.Add(regtypes.ClaimIssuanceRetention + time.Minute)
	ack, err := a.LivenessSweep(context.Background(), LivenessSweepRequest{Epoch: 1})
	require.NoError(t, err, "retired fence expiry must collect the matching owner in the same transition")
	require.NotNil(t, ack)
	assert.True(t, ack.Swept)
	after := issue147LoadEnvelope(t, sm)
	assert.NotContains(t, after.Domain.ClaimIssuances, "taskA|g3|a1|c1")
	assert.NotContains(t, after.Control.OwnerActiveGen, owner)
}

func TestIssue147_VerifyDomainParity_StrictMetadataControls(t *testing.T) {
	t.Parallel()
	logic := NewRegistryLogic()
	cases := []struct {
		name   string
		mutate func(*RegistryCtrl, *RegistryDomain)
		want   string
	}{
		{
			name: "missing_owner_active_entry",
			mutate: func(ctrl *RegistryCtrl, _ *RegistryDomain) {
				ctrl.OwnerActiveGen = map[string]uint64{}
			},
			want: "missing owner",
		},
		{
			name: "missing_owner_pending_entry",
			mutate: func(ctrl *RegistryCtrl, _ *RegistryDomain) {
				ctrl.OwnerPendingGen = map[string]uint64{}
			},
			want: "missing owner",
		},
		{
			name: "stale_drain_for_nil_domain",
			mutate: func(_ *RegistryCtrl, dom *RegistryDomain) {
				dom.ActiveDrain = nil
			},
			want: "stale for nil domain ActiveDrain",
		},
		{
			name: "drain_epoch_mismatch",
			mutate: func(ctrl *RegistryCtrl, _ *RegistryDomain) {
				ctrl.DrainEpoch++
			},
			want: "DrainEpoch",
		},
		{
			name: "drain_generation_mismatch",
			mutate: func(ctrl *RegistryCtrl, _ *RegistryDomain) {
				ctrl.DrainGen++
			},
			want: "DrainGen",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := issue147ValidCtrl()
			dom := issue147ValidDomain()
			tc.mutate(&ctrl, &dom)
			err := logic.VerifyDomainParity(ctrl, dom)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestIssue147_CheckInvariants_CapacitySparseReadyWorker(t *testing.T) {
	t.Parallel()
	ctrl := issue147ValidCtrl()
	ctrl.ReadyWorkers = []string{"w1", "w-sparse"}
	err := CheckInvariants(ctrl)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Inv_NoOversubscription")
}

func TestIssue147_MemHarness_ProductionRegistryEnforcesGeneratedChecks(t *testing.T) {
	t.Parallel()
	h := actorrt.NewMemHarness()
	now := issue147Now()
	clock := func() time.Time { return now }
	a := NewProcessRegistryActor(Options{
		Clock:          clock,
		Now:            clock,
		SchedulerAlg:   wontonsched.ScoringSpread,
		SuspectTimeout: 15 * time.Second,
		ProbeInterval:  3 * time.Second,
		DeadThreshold:  3,
	})
	a.SetID(regtypes.GlobalActorID)
	a.SetStateManager(h.StateManager())
	issue147RegisterWorkerWithID(t, a, "worker-real-9f2c4b1e", 4)
	issue147RegisterWorkerWithID(t, a, "worker-real-second", 4)

	realLeaseKey := "task-real-7d1e5c|g4|a1|c1"
	resp, err := a.ClaimSlot(context.Background(), issue147ClaimReqAt(realLeaseKey, "run-real-55", "node.real", issue147Now()))
	require.NoError(t, err)
	require.True(t, resp.Granted)

	env := issue147LoadEnvelope(t, h.StateManager())
	require.NoError(t, CheckInvariants(env.Control))
	logic, ok := a.logic.(*RegistryLogic)
	require.True(t, ok)
	require.NoError(t, logic.VerifyDomainParity(env.Control, env.Domain))

	before := issue147LoadEnvelope(t, h.StateManager())
	a.logic = &issue147FaultyLogic{
		RegistryLogic: logic,
		claimFault: func(dom RegistryDomain, proj regtypes.ClaimProjection) (RegistryDomain, regtypes.ClaimProjection) {
			if proj.Outcome() == regtypes.ClaimGranted {
				proj.OwnerKey = "4:ghost:nodeX"
			}
			return dom, proj
		},
	}
	_, err = a.ClaimSlot(context.Background(), issue147ClaimReqAt("task-real-second|g4|a1|c1", "run-real-56", "node.real", issue147Now()))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "domain parity")
	assert.Contains(t, err.Error(), "leaked owner")
	after := issue147LoadEnvelope(t, h.StateManager())
	assert.Equal(t, before.Control, after.Control)
	assert.Equal(t, before.Domain, after.Domain)
}
