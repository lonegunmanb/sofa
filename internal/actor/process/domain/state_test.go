package domain_test

import (
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/process/domain"
)

const gib = int64(1) << 30

func register(t *testing.T, state domain.State, processID string, slots int) domain.State {
	t.Helper()
	next, verdict := state.Register(domain.RegisterRequest{
		ProcessID:      processID,
		MaxConcurrency: slots,
		Allocatable:    domain.Resources{MilliCPU: 4000, MemoryBytes: 8 * gib, GPUCount: 1},
		Architecture:   "arm64",
	}, 100)
	if verdict != domain.RegisterAccepted {
		t.Fatalf("Register(%s) = %q, want %q", processID, verdict, domain.RegisterAccepted)
	}
	return next
}

func TestDeadProcessCannotReRegister(t *testing.T) {
	state := register(t, domain.NewState(), "w1", 2)
	state, verdict := state.Suspect("w1", "heartbeat_timeout", 200)
	if verdict != domain.SuspectMarked {
		t.Fatalf("Suspect = %q, want %q", verdict, domain.SuspectMarked)
	}
	nonce := state.Processes["w1"].ProbeNonce
	state, verdict = state.Probe(domain.ProbeRequest{ProcessID: "w1", Nonce: nonce, Healthy: false}, 300)
	if verdict != domain.ProbeFailed {
		t.Fatalf("Probe = %q, want %q", verdict, domain.ProbeFailed)
	}
	if state.Processes["w1"].Status != domain.StatusDead {
		t.Fatalf("status = %q, want DEAD", state.Processes["w1"].Status)
	}

	before := state.Clone()
	after, verdict := state.Register(domain.RegisterRequest{ProcessID: "w1", MaxConcurrency: 4}, 400)
	if verdict != domain.RegisterDeadRejected {
		t.Fatalf("re-Register = %q, want %q", verdict, domain.RegisterDeadRejected)
	}
	if len(after.Processes) != len(before.Processes) {
		t.Fatal("DEAD re-register must not create a new process record")
	}
	if after.Processes["w1"].MaxConcurrency != before.Processes["w1"].MaxConcurrency {
		t.Fatal("DEAD re-register must leave the process capacity untouched")
	}
	if after.Processes["w1"].Status != domain.StatusDead {
		t.Fatal("DEAD re-register must not revive the process")
	}
	if _, verdict := state.Heartbeat("w1", 500); verdict != domain.HeartbeatDeadRejected {
		t.Fatalf("Heartbeat(DEAD) = %q, want %q", verdict, domain.HeartbeatDeadRejected)
	}
}

func TestHeartbeatRotatesProbeFence(t *testing.T) {
	state := register(t, domain.NewState(), "w1", 1)
	if got := state.Processes["w1"].ProbeNonce; got != 0 {
		t.Fatalf("initial ProbeNonce = %d, want 0", got)
	}
	state, verdict := state.Heartbeat("w1", 200)
	if verdict != domain.HeartbeatAccepted {
		t.Fatalf("Heartbeat = %q", verdict)
	}
	if got := state.Processes["w1"].ProbeNonce; got != 1 {
		t.Fatalf("ProbeNonce after heartbeat = %d, want 1", got)
	}
	if state.Processes["w1"].HeartbeatAtUnixNano != 200 {
		t.Fatal("heartbeat timestamp not recorded")
	}
}

func TestWorkerMaxSlotsIsDynamic(t *testing.T) {
	state := register(t, domain.NewState(), "w1", 3)
	if got := state.Processes["w1"].MaxConcurrency; got != 3 {
		t.Fatalf("MaxConcurrency = %d, want 3", got)
	}
	for i, claim := range []string{"c1", "c2", "c3"} {
		next, verdict := state.Claim(domain.ClaimRequest{ClaimKey: claim, ProcessID: "w1"}, int64(10+i))
		if verdict != domain.ClaimGranted {
			t.Fatalf("Claim(%s) = %q, want granted", claim, verdict)
		}
		state = next
	}
	if _, verdict := state.Claim(domain.ClaimRequest{ClaimKey: "c4", ProcessID: "w1"}, 20); verdict != domain.ClaimRejected {
		t.Fatalf("Claim over capacity = %q, want rejected", verdict)
	}

	state, verdict := state.Register(domain.RegisterRequest{ProcessID: "w1", MaxConcurrency: 1}, 30)
	if verdict != domain.RegisterRefreshed {
		t.Fatalf("refresh = %q, want %q", verdict, domain.RegisterRefreshed)
	}
	if _, verdict := state.Claim(domain.ClaimRequest{ClaimKey: "c5", ProcessID: "w1"}, 40); verdict != domain.ClaimRejected {
		t.Fatalf("Claim after shrink = %q, want rejected", verdict)
	}
	if got := state.Processes["w1"].MaxConcurrency; got != 1 {
		t.Fatalf("refreshed MaxConcurrency = %d, want 1", got)
	}
	// A shrink stops admitting new claims but never evicts the leases that were
	// already granted: the worker keeps draining work it has already accepted.
	if got := state.SlotCount("w1"); got != 3 {
		t.Fatalf("SlotCount after shrink = %d, want the 3 surviving leases", got)
	}
	if got := len(state.LeasesOf("w1")); got != 3 {
		t.Fatalf("LeasesOf after shrink = %d, want 3", got)
	}
	if _, verdict := state.Release(domain.ReleaseRequest{ClaimKey: "c1", ProcessID: "w1"}, 50); verdict != domain.ReleaseFreed {
		t.Fatalf("Release after shrink = %q, want %q", verdict, domain.ReleaseFreed)
	}
}

// TestWorkerMaxSlotsGrowsOnRefresh proves the other half of the dynamic
// capacity contract: a later advertisement with a larger number immediately
// admits claims that were rejected against the previous, smaller capacity.
func TestWorkerMaxSlotsGrowsOnRefresh(t *testing.T) {
	state := register(t, domain.NewState(), "w1", 1)
	next, verdict := state.Claim(domain.ClaimRequest{ClaimKey: "c1", ProcessID: "w1"}, 10)
	if verdict != domain.ClaimGranted {
		t.Fatalf("Claim(c1) = %q, want granted", verdict)
	}
	state = next
	if _, verdict := state.Claim(domain.ClaimRequest{ClaimKey: "c2", ProcessID: "w1"}, 11); verdict != domain.ClaimRejected {
		t.Fatalf("Claim(c2) at capacity 1 = %q, want rejected", verdict)
	}

	state, verdict = state.Register(domain.RegisterRequest{ProcessID: "w1", MaxConcurrency: 4}, 20)
	if verdict != domain.RegisterRefreshed {
		t.Fatalf("growing refresh = %q, want %q", verdict, domain.RegisterRefreshed)
	}
	if got := state.Processes["w1"].MaxConcurrency; got != 4 {
		t.Fatalf("MaxConcurrency after growth = %d, want 4", got)
	}
	// c2 was refused a moment ago; the larger capacity must now admit it along
	// with the two extra slots.
	for i, claim := range []string{"c2", "c3", "c4"} {
		next, verdict := state.Claim(domain.ClaimRequest{ClaimKey: claim, ProcessID: "w1"}, int64(30+i))
		if verdict != domain.ClaimGranted {
			t.Fatalf("Claim(%s) after growth = %q, want granted", claim, verdict)
		}
		state = next
	}
	if got := state.SlotCount("w1"); got != 4 {
		t.Fatalf("SlotCount after growth = %d, want 4", got)
	}
	if _, verdict := state.Claim(domain.ClaimRequest{ClaimKey: "c5", ProcessID: "w1"}, 40); verdict != domain.ClaimRejected {
		t.Fatalf("Claim(c5) beyond grown capacity = %q, want rejected", verdict)
	}
}

func TestClaimIsIdempotentPerOwner(t *testing.T) {
	state := register(t, domain.NewState(), "w1", 2)
	state, verdict := state.Claim(domain.ClaimRequest{ClaimKey: "c1", ProcessID: "w1", OwnerType: "RunActor", OwnerID: "run-1"}, 10)
	if verdict != domain.ClaimGranted {
		t.Fatalf("first Claim = %q", verdict)
	}
	state, verdict = state.Claim(domain.ClaimRequest{ClaimKey: "c1", ProcessID: "w1"}, 20)
	if verdict != domain.ClaimIdempotent {
		t.Fatalf("replay Claim = %q, want %q", verdict, domain.ClaimIdempotent)
	}
	if got := state.Used("w1").MilliCPU; got != 0 {
		t.Fatalf("idempotent replay double-counted resources: %d", got)
	}
	state = register(t, state, "w2", 2)
	if _, verdict := state.Claim(domain.ClaimRequest{ClaimKey: "c1", ProcessID: "w2"}, 30); verdict != domain.ClaimRejected {
		t.Fatalf("cross-owner Claim = %q, want rejected", verdict)
	}
}

func TestProbeFailureClearsLoadAndPublishesDeadNotice(t *testing.T) {
	state := register(t, domain.NewState(), "w1", 2)
	state, _ = state.Claim(domain.ClaimRequest{ClaimKey: "c1", ProcessID: "w1", OwnerType: "RunActor", OwnerID: "run-1", Resources: domain.Resources{MilliCPU: 500}}, 10)
	state, _ = state.Suspect("w1", "observer", 20)
	nonce := state.Processes["w1"].ProbeNonce

	stale, verdict := state.Probe(domain.ProbeRequest{ProcessID: "w1", Nonce: nonce - 1, Healthy: false}, 30)
	if verdict != domain.ProbeStale {
		t.Fatalf("stale Probe = %q, want %q", verdict, domain.ProbeStale)
	}
	if stale.Processes["w1"].Status != domain.StatusSuspect {
		t.Fatal("stale probe must not mutate the worker status")
	}

	state, verdict = state.Probe(domain.ProbeRequest{ProcessID: "w1", Nonce: nonce, Healthy: false}, 40)
	if verdict != domain.ProbeFailed {
		t.Fatalf("Probe = %q, want %q", verdict, domain.ProbeFailed)
	}
	if got := state.Used("w1"); got != (domain.Resources{}) {
		t.Fatalf("DEAD worker still holds %+v", got)
	}
	if len(state.Leases) != 0 {
		t.Fatalf("DEAD worker still owns %d leases", len(state.Leases))
	}
	if len(state.DeadNotices) != 1 {
		t.Fatalf("dead notices = %d, want 1", len(state.DeadNotices))
	}
	notice := state.DeadNotices[0]
	if notice.MessageID != domain.DeadNoticeID("RunActor", "run-1", "w1", notice.LeaseID) {
		t.Fatalf("MessageID = %q, want the deterministic owner notice id", notice.MessageID)
	}
	if !strings.HasPrefix(notice.MessageID, "dead|RunActor|run-1|w1|") {
		t.Fatalf("MessageID %q must start with dead|OwnerType|OwnerID|ProcessID|", notice.MessageID)
	}

	state, verdict = state.AckNotice(notice.MessageID)
	if verdict != domain.AckDelivered {
		t.Fatalf("AckNotice = %q, want %q", verdict, domain.AckDelivered)
	}
	if _, verdict := state.AckNotice(notice.MessageID); verdict != domain.AckStale {
		t.Fatalf("second AckNotice = %q, want %q", verdict, domain.AckStale)
	}
}

func TestDrainReservationBlocksClaimsUntilReleased(t *testing.T) {
	state := register(t, domain.NewState(), "w1", 2)
	state, verdict := state.ReserveDrain(domain.DrainRequest{ClaimKey: "c1", ProcessID: "w1"}, 10)
	if verdict != domain.DrainReserved {
		t.Fatalf("ReserveDrain = %q, want %q", verdict, domain.DrainReserved)
	}
	if _, verdict := state.Claim(domain.ClaimRequest{ClaimKey: "c2", ProcessID: "w1"}, 20); verdict != domain.ClaimDrainBlocked {
		t.Fatalf("Claim during drain = %q, want %q", verdict, domain.ClaimDrainBlocked)
	}
	if _, verdict := state.ReserveDrain(domain.DrainRequest{ClaimKey: "c2", ProcessID: "w1"}, 30); verdict != domain.DrainRejected {
		t.Fatalf("second ReserveDrain = %q, want %q", verdict, domain.DrainRejected)
	}
	state = register(t, state, "w2", 1)
	if _, verdict := state.Claim(domain.ClaimRequest{ClaimKey: "c9", ProcessID: "w2"}, 35); verdict != domain.ClaimDrainBlocked {
		t.Fatalf("Claim on another worker during drain = %q, want %q", verdict, domain.ClaimDrainBlocked)
	}

	epoch := state.Drain.Epoch
	state, verdict = state.Release(domain.ReleaseRequest{ClaimKey: "c1", ProcessID: "w1"}, 40)
	if verdict != domain.ReleaseReservation {
		t.Fatalf("Release(reservation) = %q, want %q", verdict, domain.ReleaseReservation)
	}
	if state.Drain.ClaimKey != "" || state.Drain.ProcessID != "" {
		t.Fatalf("reservation not cleared: %+v", state.Drain)
	}
	if state.DrainEpoch != epoch+1 {
		t.Fatalf("DrainEpoch = %d, want %d (closing a reservation advances the generation)", state.DrainEpoch, epoch+1)
	}
	if _, verdict := state.Claim(domain.ClaimRequest{ClaimKey: "c2", ProcessID: "w1"}, 50); verdict != domain.ClaimGranted {
		t.Fatalf("Claim after drain = %q, want granted", verdict)
	}
}

func TestSweepClosesOnlyTheRemindedGeneration(t *testing.T) {
	state := register(t, domain.NewState(), "w1", 2)
	state, _ = state.ReserveDrain(domain.DrainRequest{ClaimKey: "c1", ProcessID: "w1"}, 10)
	epoch := state.Drain.Epoch
	if _, verdict := state.SweepDrain(epoch - 1); verdict != domain.SweepSkipped {
		t.Fatalf("SweepDrain(stale) = %q, want %q", verdict, domain.SweepSkipped)
	}
	state, verdict := state.SweepDrain(epoch)
	if verdict != domain.SweepApplied {
		t.Fatalf("SweepDrain = %q, want %q", verdict, domain.SweepApplied)
	}
	if state.Drain.ClaimKey != "" {
		t.Fatal("sweep must clear the reservation")
	}
	if _, verdict := state.SweepDrain(epoch); verdict != domain.SweepSkipped {
		t.Fatalf("second SweepDrain = %q, want %q", verdict, domain.SweepSkipped)
	}
}

func TestPlaceUsesWontonschedBinPack(t *testing.T) {
	state := register(t, domain.NewState(), "w-full", 8)
	state = register(t, state, "w-idle", 8)
	state, _ = state.Claim(domain.ClaimRequest{
		ClaimKey:  "c1",
		ProcessID: "w-full",
		Resources: domain.Resources{MilliCPU: 3500, MemoryBytes: 7 * gib},
	}, 10)

	result := state.Place(domain.PlaceRequest{
		ClaimKey:  "c2",
		Resources: domain.Resources{MilliCPU: 100, MemoryBytes: 128 << 20},
	})
	if !result.Placed || result.ProcessID != "w-full" {
		t.Fatalf("Place = %+v, want bin-pack to keep the fuller worker", result)
	}

	tooLarge := state.Place(domain.PlaceRequest{
		ClaimKey:  "c3",
		Resources: domain.Resources{MilliCPU: 10000},
	})
	if tooLarge.Placed {
		t.Fatalf("Place(too large) = %+v, want unplaced", tooLarge)
	}
	if result := state.Place(domain.PlaceRequest{ClaimKey: "c4", RequireGPU: true, Resources: domain.Resources{MilliCPU: 10}}); !result.Placed {
		t.Fatalf("Place(gpu) = %+v, want placed", result)
	}
}

func TestPlaceSkipsUnhealthyWorkers(t *testing.T) {
	state := register(t, domain.NewState(), "w1", 2)
	state, _ = state.Suspect("w1", "observer", 10)
	result := state.Place(domain.PlaceRequest{ClaimKey: "c1", Resources: domain.Resources{MilliCPU: 10}})
	if result.Placed {
		t.Fatalf("Place = %+v, want no healthy candidate", result)
	}
	if result.Reason != "no_healthy_process" {
		t.Fatalf("Reason = %q, want no_healthy_process", result.Reason)
	}
}

func TestListProcessesIsSortedAndReportsDrain(t *testing.T) {
	state := register(t, domain.NewState(), "w2", 1)
	state = register(t, state, "w1", 1)
	state, _ = state.ReserveDrain(domain.DrainRequest{ClaimKey: "c1", ProcessID: "w1"}, 10)
	result := state.ListProcesses()
	if len(result.ProcessIDs) != 2 || result.ProcessIDs[0] != "w1" || result.ProcessIDs[1] != "w2" {
		t.Fatalf("ProcessIDs = %v, want sorted [w1 w2]", result.ProcessIDs)
	}
	if result.DrainPhase != "RESERVED" || result.DrainEpoch != state.DrainEpoch {
		t.Fatalf("drain projection = %q/%d", result.DrainPhase, result.DrainEpoch)
	}
}

func TestCloneIsDeep(t *testing.T) {
	state := register(t, domain.NewState(), "w1", 1)
	state, _ = state.Claim(domain.ClaimRequest{ClaimKey: "c1", ProcessID: "w1"}, 10)
	state, _ = state.Claim(domain.ClaimRequest{ClaimKey: "c2", ProcessID: "w1", OwnerType: "RunActor", OwnerID: "r"}, 11)
	clone := state.Clone()
	clone.Processes["w1"] = domain.ProcessRecord{ProcessID: "mutated"}
	delete(clone.Leases, "c1")
	if state.Processes["w1"].ProcessID != "w1" {
		t.Fatal("Clone aliased the process map")
	}
	if _, ok := state.Leases["c1"]; !ok {
		t.Fatal("Clone aliased the lease map")
	}
}
