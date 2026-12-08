package process_test

import (
	"context"
	"testing"

	"github.com/dapr/go-sdk/actor"

	"github.com/lonegunmanb/sofa/internal/actor/process"
	"github.com/lonegunmanb/sofa/internal/actorrt"
)

func newActor(t *testing.T) (*process.ProcessRegistryActor, actor.StateManagerContext) {
	t.Helper()
	h := actorrt.NewMemHarness()
	sm := h.StateManager()
	cfg := process.Config{ActorType: process.ActorType}
	a := process.NewRegistryActor(process.GlobalActorID, cfg)
	a.SetStateManager(sm)
	return a, sm
}

func envelope(t *testing.T, sm actor.StateManagerContext) actorrt.PersistedEnvelope[process.RegistryCtrl, process.RegistryDomain] {
	t.Helper()
	env, err := actorrt.LoadEnvelope[process.RegistryCtrl, process.RegistryDomain](context.Background(), sm)
	if err != nil {
		t.Fatalf("LoadEnvelope: %v", err)
	}
	return env
}

// assertLockstep is the guard that keeps the finite TLA projection and the rich
// domain from drifting, which is what makes the generated BranchRequire guards
// safe.
func assertLockstep(t *testing.T, sm actor.StateManagerContext) {
	t.Helper()
	env := envelope(t, sm)
	for id, record := range env.Domain.Processes {
		if got := env.Control.WorkerStatus[id]; got != string(record.Status) {
			t.Fatalf("%s status drift: ctrl=%q dom=%q", id, got, record.Status)
		}
		if got := env.Control.WorkerMaxSlots[id]; got != record.MaxConcurrency {
			t.Fatalf("%s capacity drift: ctrl=%d dom=%d", id, got, record.MaxConcurrency)
		}
		if got := env.Control.WorkerSlots[id]; got != env.Domain.SlotCount(id) {
			t.Fatalf("%s slot drift: ctrl=%d dom=%d", id, got, env.Domain.SlotCount(id))
		}
		if got := env.Control.ProbeNonce[id]; got != record.ProbeNonce {
			t.Fatalf("%s nonce drift: ctrl=%d dom=%d", id, got, record.ProbeNonce)
		}
	}
	if env.Control.DrainEpoch != env.Domain.DrainEpoch {
		t.Fatalf("drain epoch drift: ctrl=%d dom=%d", env.Control.DrainEpoch, env.Domain.DrainEpoch)
	}
	if (env.Control.DrainPhase == "RESERVED") != (env.Domain.Drain.ClaimKey != "") {
		t.Fatalf("drain phase drift: ctrl=%q dom=%+v", env.Control.DrainPhase, env.Domain.Drain)
	}
}

func register(t *testing.T, a *process.ProcessRegistryActor, workerID string, slots int) {
	t.Helper()
	ack, err := a.OnRegisterProcess(context.Background(), process.RegisterProcessRequest{
		WorkerID:       workerID,
		MaxConcurrency: slots,
		MilliCPU:       4000,
		MemoryBytes:    8 << 30,
	})
	if err != nil {
		t.Fatalf("OnRegisterProcess(%s): %v", workerID, err)
	}
	if !ack.Accepted {
		t.Fatalf("OnRegisterProcess(%s) rejected: %+v", workerID, ack)
	}
}

func TestActorGrantsUpToDynamicCapacity(t *testing.T) {
	a, sm := newActor(t)
	register(t, a, "w1", 2)
	ctx := context.Background()
	ack, err := a.OnClaimSlot(ctx, process.ClaimSlotRequest{Claim: "c1", WorkerID: "w1"})
	if err != nil || !ack.Granted {
		t.Fatalf("claim c1 = %+v, %v", ack, err)
	}
	ack, err = a.OnClaimSlot(ctx, process.ClaimSlotRequest{Claim: "c2", WorkerID: "w1"})
	if err != nil || !ack.Granted {
		t.Fatalf("claim c2 = %+v, %v", ack, err)
	}
	ack, err = a.OnClaimSlot(ctx, process.ClaimSlotRequest{Claim: "c1", WorkerID: "w1"})
	if err != nil || !ack.Idempotent {
		t.Fatalf("replay c1 = %+v, %v", ack, err)
	}
	ack, err = a.OnClaimSlot(ctx, process.ClaimSlotRequest{Claim: "c3", WorkerID: "w1"})
	if err != nil {
		t.Fatalf("claim over capacity: %v", err)
	}
	if ack.Granted || ack.Reason != "no_capacity" {
		t.Fatalf("claim over capacity = %+v", ack)
	}
	assertLockstep(t, sm)
}

func TestActorNeverReRegistersDeadWorker(t *testing.T) {
	a, sm := newActor(t)
	ctx := context.Background()
	register(t, a, "w1", 1)

	if _, err := a.OnReportSuspect(ctx, process.ReportSuspectRequest{WorkerID: "w1", Reason: "missed_heartbeat"}); err != nil {
		t.Fatalf("OnReportSuspect: %v", err)
	}
	staleNonce := envelope(t, sm).Control.ProbeNonce["w1"] - 1
	stale, err := a.OnReportProbeResults(ctx, process.ProbeResultRequest{WorkerID: "w1", Nonce: staleNonce, Healthy: false})
	if err != nil {
		t.Fatalf("stale probe: %v", err)
	}
	if stale.Accepted || stale.Status != "SUSPECT" {
		t.Fatalf("stale probe mutated the worker: %+v", stale)
	}

	nonce := envelope(t, sm).Control.ProbeNonce["w1"]
	dead, err := a.OnReportProbeResults(ctx, process.ProbeResultRequest{WorkerID: "w1", Nonce: nonce, Healthy: false})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !dead.Accepted || dead.Status != "DEAD" {
		t.Fatalf("probe = %+v", dead)
	}

	ack, err := a.OnRegisterProcess(ctx, process.RegisterProcessRequest{WorkerID: "w1", MaxConcurrency: 8})
	if err != nil {
		t.Fatalf("re-register: %v", err)
	}
	if ack.Accepted || ack.Code != "dead" {
		t.Fatalf("re-register = %+v, want the DEAD rejection", ack)
	}
	hb, err := a.OnHeartbeat(ctx, process.HeartbeatRequest{WorkerID: "w1"})
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if hb.Accepted {
		t.Fatal("heartbeat revived a DEAD worker")
	}
	assertLockstep(t, sm)
}

func TestActorDrainFenceBlocksClaimsAndSweepsByEpoch(t *testing.T) {
	a, sm := newActor(t)
	ctx := context.Background()
	register(t, a, "w1", 2)

	ack, err := a.OnReserveDrain(ctx, process.DrainRequest{Claim: "c1", WorkerID: "w1"})
	if err != nil || !ack.Reserved {
		t.Fatalf("OnReserveDrain = %+v, %v", ack, err)
	}
	blocked, err := a.OnClaimSlot(ctx, process.ClaimSlotRequest{Claim: "c2", WorkerID: "w1"})
	if err != nil {
		t.Fatalf("claim during drain: %v", err)
	}
	if blocked.Granted || blocked.Reason != "drain_reserved" {
		t.Fatalf("claim during drain = %+v", blocked)
	}

	epoch := envelope(t, sm).Control.DrainEpoch
	swept, err := a.OnLivenessSweep(ctx, process.LivenessSweepRequest{Epoch: epoch})
	if err != nil {
		t.Fatalf("OnLivenessSweep: %v", err)
	}
	if !swept.Swept {
		t.Fatal("the liveness reminder did not close the reservation")
	}
	again, err := a.OnLivenessSweep(ctx, process.LivenessSweepRequest{Epoch: epoch})
	if err != nil {
		t.Fatalf("replayed OnLivenessSweep: %v", err)
	}
	if again.Swept {
		t.Fatal("a stale reminder must not sweep a fresh reservation generation")
	}
	granted, err := a.OnClaimSlot(ctx, process.ClaimSlotRequest{Claim: "c2", WorkerID: "w1"})
	if err != nil || !granted.Granted {
		t.Fatalf("claim after sweep = %+v, %v", granted, err)
	}
	assertLockstep(t, sm)
}

func TestActorReleaseClosesReservation(t *testing.T) {
	a, sm := newActor(t)
	ctx := context.Background()
	register(t, a, "w1", 1)
	if _, err := a.OnReserveDrain(ctx, process.DrainRequest{Claim: "c1", WorkerID: "w1"}); err != nil {
		t.Fatalf("OnReserveDrain: %v", err)
	}
	released, err := a.OnReleaseSlot(ctx, process.ReleaseSlotRequest{Claim: "c1", WorkerID: "w1"})
	if err != nil || !released.Released {
		t.Fatalf("release reservation = %+v, %v", released, err)
	}
	if phase := envelope(t, sm).Control.DrainPhase; phase != "IDLE" {
		t.Fatalf("DrainPhase = %q, want IDLE", phase)
	}
	assertLockstep(t, sm)
}

func TestActorQueriesProjectRegistry(t *testing.T) {
	a, sm := newActor(t)
	ctx := context.Background()
	register(t, a, "w2", 1)
	register(t, a, "w1", 1)

	list, err := a.ListProcesses(ctx, process.ListProcessesRequest{})
	if err != nil {
		t.Fatalf("ListProcesses: %v", err)
	}
	if len(list.WorkerIDs) != 2 || list.WorkerIDs[0] != "w1" || list.WorkerIDs[1] != "w2" {
		t.Fatalf("WorkerIDs = %v, want sorted [w1 w2]", list.WorkerIDs)
	}
	if list.DrainPhase != "IDLE" {
		t.Fatalf("DrainPhase = %q", list.DrainPhase)
	}

	placement, err := a.PlacePlacement(ctx, process.PlacePlacementRequest{ClaimKey: "c1", MilliCPU: 10, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatalf("PlacePlacement: %v", err)
	}
	if !placement.Placed || placement.WorkerID != "w1" {
		t.Fatalf("PlacePlacement = %+v, want the deterministic tie-break on w1", placement)
	}
	notices, err := a.PendingDeadNotices(ctx)
	if err != nil {
		t.Fatalf("PendingDeadNotices: %v", err)
	}
	if len(notices) != 0 {
		t.Fatalf("unexpected dead notices: %+v", notices)
	}
	assertLockstep(t, sm)
}

// TestActorGrowsCapacityOnRegisterRefresh pins the grow half of the dynamic
// capacity contract at the actor boundary: a refresh that advertises a larger
// MaxConcurrency must immediately admit claims that the previous capacity
// rejected, and the generated projection must stay in lockstep with the domain.
func TestActorGrowsCapacityOnRegisterRefresh(t *testing.T) {
	a, sm := newActor(t)
	ctx := context.Background()
	register(t, a, "w1", 1)

	first, err := a.OnClaimSlot(ctx, process.ClaimSlotRequest{Claim: "c1", WorkerID: "w1"})
	if err != nil || !first.Granted {
		t.Fatalf("claim c1 = %+v, %v", first, err)
	}
	refused, err := a.OnClaimSlot(ctx, process.ClaimSlotRequest{Claim: "c2", WorkerID: "w1"})
	if err != nil {
		t.Fatalf("claim c2 at capacity 1: %v", err)
	}
	if refused.Granted || refused.Reason != "no_capacity" {
		t.Fatalf("claim c2 at capacity 1 = %+v, want no_capacity", refused)
	}
	assertLockstep(t, sm)

	register(t, a, "w1", 3)
	if got := envelope(t, sm).Control.WorkerMaxSlots["w1"]; got != 3 {
		t.Fatalf("WorkerMaxSlots after growth = %d, want 3", got)
	}
	for _, claim := range []string{"c2", "c3"} {
		ack, err := a.OnClaimSlot(ctx, process.ClaimSlotRequest{Claim: claim, WorkerID: "w1"})
		if err != nil {
			t.Fatalf("claim %s after growth: %v", claim, err)
		}
		if !ack.Granted {
			t.Fatalf("claim %s after growth = %+v, want granted", claim, ack)
		}
	}
	overflow, err := a.OnClaimSlot(ctx, process.ClaimSlotRequest{Claim: "c4", WorkerID: "w1"})
	if err != nil {
		t.Fatalf("claim c4 beyond grown capacity: %v", err)
	}
	if overflow.Granted || overflow.Reason != "no_capacity" {
		t.Fatalf("claim c4 beyond grown capacity = %+v, want no_capacity", overflow)
	}
	assertLockstep(t, sm)
}
