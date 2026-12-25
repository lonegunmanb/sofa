package domain

import (
	"fmt"
	"slices"
	"testing"
	"time"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/stretchr/testify/require"
)

const shutdownWorker = "worker-shutting-down"

func TestShutdownArchiveAdversarial_TaintMutation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		req     regtypes.UpdateTaintsReq
		regular []string
	}{
		{name: "replace", req: regtypes.UpdateTaintsReq{Mode: regtypes.TaintUpdateModeSet, Taints: []string{"new"}}, regular: []string{"new"}},
		{name: "remove", req: regtypes.UpdateTaintsReq{Mode: regtypes.TaintUpdateModeRemove, Remove: []string{regtypes.TaintShuttingDown}}, regular: []string{"old"}},
		{name: "untaint_all", req: regtypes.UpdateTaintsReq{Mode: regtypes.TaintUpdateModeSet}},
		{name: "internal_remove", req: regtypes.UpdateTaintsReq{Mode: regtypes.TaintUpdateModeRemove,
			Remove: []string{regtypes.TaintShuttingDown}, AllowSystemTaintMutation: true}, regular: []string{"old"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkShutdownTaintUpdate(t, tc.req, tc.regular)
		})
	}
}

func checkShutdownTaintUpdate(t *testing.T, req regtypes.UpdateTaintsReq, regular []string) {
	t.Helper()
	now, pol := testClock(), Policy{}.Normalized()
	st := newShutdownState(t, pol, false)
	mutateShutdownWorker(&st, func(proc *regtypes.ProcessRecord) { proc.Taints = append(proc.Taints, "old") })
	before := st.Processes["sibling"]
	req.ProcessID = shutdownWorker
	_, resp, err := UpdateTaints(&st, pol, &req, now)
	require.NoError(t, err)
	require.Equal(t, before, st.Processes["sibling"], "another worker's taints must remain unchanged")
	require.Equal(t, shutdownWorker, resp.ProcessID)
	require.Equal(t, st.Processes[shutdownWorker].Taints, resp.Taints)
	var ordinary []string
	for _, taint := range resp.Taints {
		if taint != regtypes.TaintShuttingDown {
			ordinary = append(ordinary, taint)
		}
	}
	require.ElementsMatch(t, regular, ordinary)
	if req.AllowSystemTaintMutation {
		require.NotContains(t, resp.Taints, regtypes.TaintShuttingDown)
		return
	}
	t.Logf("external update returned taints %v", resp.Taints)
	require.Contains(t, resp.Taints, regtypes.TaintShuttingDown)
	require.True(t, resp.Tainted)
}

func TestShutdownArchive_SweepIdle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		status   regtypes.ProcessStatus
		inFlight bool
	}{
		{name: "HEALTHY", status: regtypes.StatusHealthy},
		{name: "SUSPECT", status: regtypes.StatusSuspect},
		{name: "SUSPECT_with_in_flight_probe", status: regtypes.StatusSuspect, inFlight: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pol := Policy{SuspectTimeout: 10 * time.Second}.Normalized()
			st := newShutdownState(t, pol, false)
			mutateShutdownWorker(&st, func(proc *regtypes.ProcessRecord) {
				proc.Status = tc.status
				if tc.inFlight {
					proc.ProbeNonce = 4
					proc.ProbeDispatchedAt = testClock().Add(-time.Second)
				}
			})
			st.ActiveDrain = &regtypes.DrainReservation{TargetProcessID: shutdownWorker, LeaseKey: "drain", ReservedAt: testClock()}
			before := st.Processes["sibling"]
			_, hasProbes := Sweep(&st, pol, 0, testClock())
			require.Equal(t, before, st.Processes["sibling"])
			t.Logf("sweep left worker present=%t, probes=%v", st.Processes[shutdownWorker].ProcessID != "", st.ProbeTargets)
			require.False(t, hasProbes)
			require.Empty(t, st.ProbeTargets)
			requireSilentShutdownArchive(t, &st)
		})
	}
}

func TestShutdownArchive_ProbeIdle(t *testing.T) {
	t.Parallel()
	for _, status := range []regtypes.ProcessStatus{regtypes.StatusHealthy, regtypes.StatusSuspect} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			pol := Policy{DeadThreshold: 1}.Normalized()
			st, item := shutdownProbeFixture(t, pol, status)
			if status == regtypes.StatusSuspect {
				requireIdleShutdownProbeFences(t, &st, pol, item)
			}
			before := st.Processes["sibling"]
			mutated, dead := applyProbeOutcome(&st, pol, item, true, testClock())
			require.Equal(t, before, st.Processes["sibling"])
			t.Logf("probe outcome: mutated=%t, becameDead=%t, status=%s", mutated, dead, st.Processes[shutdownWorker].Status)
			require.True(t, mutated)
			require.False(t, dead)
			requireSilentShutdownArchive(t, &st)
			mutated, dead = applyProbeOutcome(&st, pol, item, true, testClock())
			require.False(t, mutated, "retry of an archived worker's probe must not recreate it")
			require.False(t, dead)
			requireSilentShutdownArchive(t, &st)
		})
	}
}

func requireIdleShutdownProbeFences(t *testing.T, st *State, pol Policy, matching regtypes.ProbeResultItem) {
	t.Helper()
	before := st.Clone()
	proc := before.Processes[shutdownWorker]
	require.Zero(t, proc.ActiveSlots)
	require.Equal(t, uint64(4), proc.ProbeNonce)
	require.False(t, proc.ProbeDispatchedAt.IsZero())
	wrongNonce := matching
	wrongNonce.ProbeNonce = 3
	staleHeartbeat := matching
	staleHeartbeat.SnapshotHeartbeated = matching.SnapshotHeartbeated.Add(-time.Second)
	for _, tc := range []struct {
		name string
		item regtypes.ProbeResultItem
	}{
		{name: "older_nonce", item: wrongNonce},
		{name: "older_heartbeat", item: staleHeartbeat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated, dead := applyProbeOutcome(st, pol, tc.item, true, testClock())
			require.False(t, mutated)
			require.False(t, dead)
			require.Equal(t, proc, st.Processes[shutdownWorker], "stale result cannot consume the active probe")
			require.Equal(t, before.ActiveDrain, st.ActiveDrain)
			require.Equal(t, before.NextEventSeq, st.NextEventSeq)
			require.Empty(t, st.PendingDeadAcks)
			require.Empty(t, st.PendingEvents)
		})
	}
}

func TestShutdownArchive_BusyWorkerStillDies(t *testing.T) {
	t.Parallel()
	now := testClock()
	pol := Policy{DeadThreshold: 1, SuspectTimeout: 10 * time.Second}.Normalized()
	st := newShutdownState(t, pol, true)
	require.Equal(t, 1, st.Processes[shutdownWorker].ActiveSlots)
	leaseID := st.LeaseKeys["live-claim"]
	require.NotEmpty(t, leaseID)

	_, hasProbes := Sweep(&st, pol, 0, now)
	require.True(t, hasProbes)
	require.Len(t, st.ProbeTargets, 1)
	probe := st.ProbeTargets[0]
	require.Equal(t, shutdownWorker, probe.ProcessID)
	require.Equal(t, regtypes.StatusSuspect, st.Processes[shutdownWorker].Status)
	require.Contains(t, st.Leases, leaseID)

	item := regtypes.ProbeResultItem{ProcessID: probe.ProcessID, ProbeNonce: probe.ProbeNonce,
		SnapshotHeartbeated: probe.SnapshotHeartbeated, ErrorMessage: "worker unreachable"}
	wrongNonce := item
	wrongNonce.ProbeNonce++
	mutated, dead := applyProbeOutcome(&st, pol, wrongNonce, true, now)
	require.False(t, mutated)
	require.False(t, dead)
	stale := item
	stale.SnapshotHeartbeated = stale.SnapshotHeartbeated.Add(-time.Second)
	mutated, dead = applyProbeOutcome(&st, pol, stale, true, now)
	require.False(t, mutated)
	require.False(t, dead)
	require.Contains(t, st.Leases, leaseID)

	mutated, dead = applyProbeOutcome(&st, pol, item, true, now)
	require.True(t, mutated)
	require.True(t, dead)
	require.Equal(t, regtypes.StatusDead, st.Processes[shutdownWorker].Status)
	require.Zero(t, st.Processes[shutdownWorker].ActiveSlots)
	require.NotContains(t, st.Leases, leaseID)
	require.NotContains(t, st.LeaseKeys, "live-claim")
	require.Len(t, st.PendingDeadAcks, 1)
	require.Equal(t, leaseID, st.PendingDeadAcks[0].Notice.LeaseID)
	require.Equal(t, shutdownWorker, st.PendingDeadAcks[0].Notice.ProcessID)
	require.Equal(t, "task-1", st.PendingDeadAcks[0].OwnerActorID)
	require.Equal(t, regtypes.WorkerEventLivenessChanged, st.PendingEvents[len(st.PendingEvents)-1].Kind)
	require.Equal(t, string(regtypes.StatusDead), st.PendingEvents[len(st.PendingEvents)-1].Status)

	mutated, dead = applyProbeOutcome(&st, pol, item, true, now)
	require.False(t, mutated)
	require.False(t, dead)
	require.Len(t, st.PendingDeadAcks, 1, "the duplicate result cannot enqueue a second notice")
}

func TestShutdownArchive_SweepKeepsFreshOrOrdinarilyTaintedWorker(t *testing.T) {
	t.Parallel()
	pol := Policy{SuspectTimeout: 10 * time.Second}.Normalized()
	st := newShutdownState(t, pol, false)
	ordinary := st.Processes[shutdownWorker]
	ordinary.ProcessID = "ordinary"
	ordinary.Taints = []string{"maintenance"}
	st.Processes[ordinary.ProcessID] = ordinary
	mutateShutdownWorker(&st, func(proc *regtypes.ProcessRecord) { proc.LastHeartbeatAt = testClock() })
	_, hasProbes := Sweep(&st, pol, 0, testClock())
	require.True(t, hasProbes)
	require.Len(t, st.ProbeTargets, 1)
	require.Equal(t, ordinary.ProcessID, st.ProbeTargets[0].ProcessID)
	require.Equal(t, regtypes.StatusSuspect, st.Processes[ordinary.ProcessID].Status)
	require.Equal(t, regtypes.StatusHealthy, st.Processes[shutdownWorker].Status)
}

func newShutdownState(t *testing.T, pol Policy, busy bool) State {
	t.Helper()
	st := NewState()
	past := testClock().Add(-time.Minute)
	registerTestWorker(t, &st, past, shutdownWorker, 2, "sofa")
	if busy {
		verdict, resp, err := Claim(&st, pol, testClaim("live-claim", "sofa", past), past)
		require.NoError(t, err)
		require.Equal(t, ClaimGranted, verdict)
		require.True(t, resp.Granted)
	}
	registerTestWorker(t, &st, testClock(), "sibling", 2, "sofa")
	for _, pid := range []string{shutdownWorker, "sibling"} {
		_, resp, err := UpdateTaints(&st, pol, &regtypes.UpdateTaintsReq{
			ProcessID: pid, Mode: regtypes.TaintUpdateModeAdd, Add: []string{regtypes.TaintShuttingDown},
			AllowSystemTaintMutation: true,
		}, past)
		require.NoError(t, err)
		require.Equal(t, []string{regtypes.TaintShuttingDown}, resp.Taints)
	}
	DrainPendingEvents(&st)
	return st
}

func mutateShutdownWorker(st *State, change func(*regtypes.ProcessRecord)) {
	proc := st.Processes[shutdownWorker]
	change(&proc)
	st.Processes[shutdownWorker] = proc
}

func shutdownProbeFixture(t *testing.T, pol Policy, status regtypes.ProcessStatus) (State, regtypes.ProbeResultItem) {
	t.Helper()
	st := newShutdownState(t, pol, false)
	// Seed a still-valid in-flight snapshot directly so the idle Sweep
	// fast path cannot preempt the probe outcome path under test.
	mutateShutdownWorker(&st, func(proc *regtypes.ProcessRecord) {
		proc.Status = status
		proc.ProbeNonce = 4
		proc.ProbeDispatchedAt = testClock().Add(-time.Second)
	})
	st.ActiveDrain = &regtypes.DrainReservation{TargetProcessID: shutdownWorker, LeaseKey: "drain"}
	proc := st.Processes[shutdownWorker]
	return st, regtypes.ProbeResultItem{ProcessID: proc.ProcessID, ProbeNonce: proc.ProbeNonce,
		SnapshotHeartbeated: proc.LastHeartbeatAt, ErrorMessage: "worker unreachable"}
}

func requireSilentShutdownArchive(t *testing.T, st *State) {
	t.Helper()
	require.NotContains(t, st.Processes, shutdownWorker, "worker must be deleted, even from retained DEAD records")
	require.Nil(t, st.ActiveDrain)
	require.Empty(t, st.PendingDeadAcks)
	require.Empty(t, st.PendingEvents)
}

func TestArchiveShutdownWorker_Adversarial(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		reason string
		change func(*State)
	}{
		{"success", "", func(*State) {}},
		{"gone", regtypes.ArchiveAlreadyGone, func(st *State) { delete(st.Processes, shutdownWorker) }},
		{"dead", regtypes.ArchiveRejectedDead, func(st *State) {
			mutateShutdownWorker(st, func(p *regtypes.ProcessRecord) { p.Status = regtypes.StatusDead })
		}},
		{"no_taint", regtypes.ArchiveRejectedNotShuttingDown, func(st *State) {
			mutateShutdownWorker(st, func(p *regtypes.ProcessRecord) { p.Taints = nil })
		}},
		{"nonzero_slots", regtypes.ArchiveRejectedActiveSlots, func(st *State) {
			mutateShutdownWorker(st, func(p *regtypes.ProcessRecord) { p.ActiveSlots = 1 })
		}},
		{"unindexed_lease", regtypes.ArchiveRejectedActiveSlots, func(st *State) {
			st.Leases["orphan"] = regtypes.SlotLease{ProcessID: shutdownWorker}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pol := Policy{}.Normalized()
			st := newShutdownState(t, pol, false)
			tc.change(&st)
			st.ActiveDrain = &regtypes.DrainReservation{TargetProcessID: shutdownWorker, LeaseKey: "drain"}
			st.ProbeTargets = []regtypes.ProbeTargetSnapshot{{ProcessID: shutdownWorker}, {ProcessID: "sibling"}}
			before := st.Clone()
			proj, resp, err := ArchiveShutdownWorker(&st, pol, &regtypes.ArchiveShutdownWorkerReq{ProcessID: " " + shutdownWorker + " "}, testClock())
			require.NoError(t, err)
			require.Equal(t, tc.reason, resp.Reason)
			require.Equal(t, tc.reason == "", resp.Archived)
			require.Equal(t, tc.reason == regtypes.ArchiveAlreadyGone, resp.AlreadyGone)
			if tc.reason != "" {
				require.Equal(t, regtypes.ArchiveUnchanged, proj.Outcome)
				require.Equal(t, before, st)
				return
			}
			require.Equal(t, regtypes.ArchiveRemoved, proj.Outcome)
			require.True(t, proj.DrainCleared)
			require.Equal(t, before.DrainEpoch+1, st.DrainEpoch)
			require.Equal(t, before.ProbeTargets[1:], st.ProbeTargets)
			requireSilentShutdownArchive(t, &st)
		})
	}
}

func TestShutdownArchive_TaintCapacity(t *testing.T) {
	t.Parallel()
	st, now, pol := NewState(), testClock(), Policy{}.Normalized()
	ordinary := make([]string, 64)
	for i := range ordinary {
		ordinary[i] = fmt.Sprintf("ordinary-%02d", i)
	}
	req := regtypes.RegisterProcessReq{ProcessID: shutdownWorker, AppID: "app", MaxConcurrency: 1,
		Taints: append(slices.Clone(ordinary), "overflow")}
	_, _, err := Register(&st, &req, now)
	require.ErrorContains(t, err, "65 exceeds maximum of 64")
	require.Empty(t, st.Processes)
	req.Taints = ordinary
	_, _, err = Register(&st, &req, now)
	require.NoError(t, err)
	add := regtypes.UpdateTaintsReq{ProcessID: shutdownWorker, Mode: regtypes.TaintUpdateModeAdd,
		Add: []string{regtypes.TaintShuttingDown}, AllowSystemTaintMutation: true}
	_, resp, err := UpdateTaints(&st, pol, &add, now)
	require.NoError(t, err)
	want := append([]string{regtypes.TaintShuttingDown}, ordinary...)
	require.Equal(t, want, resp.Taints)
	require.Equal(t, want, st.Processes[shutdownWorker].Taints)
	add.Add = []string{"overflow"}
	_, _, err = UpdateTaints(&st, pol, &add, now)
	require.ErrorContains(t, err, "65 exceeds maximum of 64")
	require.Equal(t, want, st.Processes[shutdownWorker].Taints)
	_, resp, err = UpdateTaints(&st, pol, &regtypes.UpdateTaintsReq{ProcessID: shutdownWorker, Mode: regtypes.TaintUpdateModeSet}, now)
	require.NoError(t, err)
	require.Equal(t, []string{regtypes.TaintShuttingDown}, resp.Taints)
	DrainPendingEvents(&st)
	_, archive, err := ArchiveShutdownWorker(&st, pol, &regtypes.ArchiveShutdownWorkerReq{ProcessID: shutdownWorker}, now)
	require.NoError(t, err)
	require.True(t, archive.Archived)
	requireSilentShutdownArchive(t, &st)
}
