package registry

import (
	"context"
	"testing"
	"time"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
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
		LeaseKey: "taskA|g1|a1|c1",
		RunID:    "run1",
		NodeAddr: "nodeA",
	}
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
	require.NoError(t, logic.VerifyDomainParity(ctrl, dom))
}

type issue147FaultyLogic struct {
	*RegistryLogic
	claimFault func(RegistryDomain, regtypes.ClaimProjection) (RegistryDomain, regtypes.ClaimProjection)
	sweepFault func(RegistryDomain, SweepOutcome) (RegistryDomain, SweepOutcome)
}

func (f *issue147FaultyLogic) ClaimSlot(ctrl RegistryCtrl, dom RegistryDomain, req *regtypes.ClaimSlotReq) (RegistryDomain, regtypes.ClaimProjection, *regtypes.ClaimSlotResp, error) {
	dom, proj, resp, err := f.RegistryLogic.ClaimSlot(ctrl, dom, req)
	if err == nil && f.claimFault != nil {
		dom, proj = f.claimFault(dom, proj)
	}
	return dom, proj, resp, err
}

func (f *issue147FaultyLogic) Sweep(ctrl RegistryCtrl, dom RegistryDomain, req LivenessSweepRequest) (RegistryDomain, SweepOutcome, *LivenessSweepAck, error) {
	dom, outcome, ack, err := f.RegistryLogic.Sweep(ctrl, dom, req)
	if err == nil && f.sweepFault != nil {
		dom, outcome = f.sweepFault(dom, outcome)
	}
	return dom, outcome, ack, err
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
				if proj.Outcome == regtypes.ClaimGranted {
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
			sweepFault: func(dom RegistryDomain, _ SweepOutcome) (RegistryDomain, SweepOutcome) {
				return dom, SweepApplied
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
