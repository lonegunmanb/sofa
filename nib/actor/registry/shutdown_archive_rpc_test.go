package registry_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	actorerr "github.com/dapr/go-sdk/actor/error"
	"github.com/dapr/go-sdk/actor/manager"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/stretchr/testify/require"
)

const (
	archiveRPCWorker   = "shutdown:worker/雪"
	archiveRPCSibling  = "sibling"
	archiveRPCDrainKey = "queued-sibling-claim"
)

type archiveRPCEnvelope = actorrt.PersistedEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain] //nolint:tmgocheck // test alias for actorrt.PersistedEnvelope whose Outbox uses omitempty

// ShutdownArchiveActorWithMemStore changes only SDK state manager injection. All
// RPC methods, turn logic and serialization are the real production path.
type ShutdownArchiveActorWithMemStore struct {
	*genregistry.ProcessRegistryActor
	store *actorrt.MemStateManager
}

func (a *ShutdownArchiveActorWithMemStore) SetStateManager(actor.StateManagerContext) {
	a.ProcessRegistryActor.SetStateManager(a.store)
}

func TestArchiveShutdownWorker_RPCAdversarial(t *testing.T) {
	// Avoid the SDK sidecar dial; this test injects the actor state manager.
	t.Setenv("DAPR_GRPC_ENDPOINT", "")
	for _, tc := range []struct {
		name                 string
		slots                int
		lease, tainted, dead bool
		reason               string
		drainTarget          string
	}{
		{name: "idle", tainted: true, drainTarget: archiveRPCWorker},
		{name: "idle_with_sibling_drain", tainted: true, drainTarget: archiveRPCSibling},
		{name: "busy", slots: 1, lease: true, tainted: true, reason: registry.ArchiveRejectedActiveSlots},
		{name: "occupied_counter_only", slots: 1, tainted: true, reason: registry.ArchiveRejectedActiveSlots},
		{name: "live_lease_with_zero_counter", lease: true, tainted: true, reason: registry.ArchiveRejectedActiveSlots},
		{name: "missing_shutdown_taint", reason: registry.ArchiveRejectedNotShuttingDown},
		{name: "already_dead", tainted: true, dead: true, reason: registry.ArchiveRejectedDead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := actorrt.NewMemStateManager()
			rpc := newShutdownArchiveRPC(t, store)
			registerShutdownArchiveRPCFixture(t, rpc, tc.lease, tc.tainted)
			if tc.drainTarget == archiveRPCSibling {
				queueSiblingArchiveDrain(t, rpc)
			}
			env := readArchiveRPCEnvelope(t, store)
			proc := env.Domain.Processes[archiveRPCWorker]
			require.Equal(t, tc.tainted, slices.Contains(proc.Taints, registry.TaintShuttingDown))
			if tc.dead {
				// Persist a retained tombstone, not a missing process or a stale heartbeat.
				proc.Status = registry.StatusDead
				proc.DeadAt = &proc.LastHeartbeatAt
				env.Control.WorkerStatus[archiveRPCWorker] = string(registry.StatusDead)
				env.Control.ReadyWorkers = slices.DeleteFunc(env.Control.ReadyWorkers, func(id string) bool { return id == archiveRPCWorker })
			}
			proc.ActiveSlots = tc.slots
			env.Domain.Processes[archiveRPCWorker] = proc
			if tc.drainTarget == archiveRPCWorker {
				env.Domain.ActiveDrain = &registry.DrainReservation{TargetProcessID: archiveRPCWorker, LeaseKey: "drain", ReservedAt: proc.LastHeartbeatAt}
				env.Control.DrainActive, env.Control.DrainPhase, env.Control.DrainHolder = true, "RESERVED", "drain"
			}
			storeArchiveRPCEnvelope(t, store, env)
			verifyArchiveRPC(t, store.SimulateDeactivate(), tc.reason, tc.drainTarget)
		})
	}
}

func TestShutdownArchive_LivenessActorProjection(t *testing.T) {
	t.Setenv("DAPR_GRPC_ENDPOINT", "")
	for _, status := range []registry.ProcessStatus{registry.StatusHealthy, registry.StatusSuspect} {
		t.Run(string(status), func(t *testing.T) {
			store := actorrt.NewMemStateManager()
			rpc := newShutdownArchiveRPC(t, store)
			registerShutdownArchiveRPCFixture(t, rpc, false, true)
			before := seedShutdownLivenessEnvelope(t, store, status)

			cold := store.SimulateDeactivate()
			rpc = newShutdownArchiveRPC(t, cold)
			var probeResp registry.ReportProbeResultsResp
			if status == registry.StatusHealthy {
				raw := invokeArchiveFixture(t, rpc, "LivenessSweep", genregistry.LivenessSweepRequest{Epoch: before.Control.DrainEpoch})
				var ack genregistry.LivenessSweepAck
				require.NoError(t, json.Unmarshal(raw, &ack))
			} else {
				proc := before.Domain.Processes[archiveRPCWorker]
				raw := invokeArchiveFixture(t, rpc, "ReportProbeResults", registry.ReportProbeResultsReq{
					Results: []registry.ProbeResultItem{{ProcessID: archiveRPCWorker, ProbeNonce: proc.ProbeNonce,
						SnapshotHeartbeated: proc.LastHeartbeatAt, ErrorMessage: "worker unreachable"}},
				})
				require.Contains(t, string(raw), `"dead_processes":`)
				require.NoError(t, json.Unmarshal(raw, &probeResp))
			}
			after := readArchiveRPCEnvelope(t, cold.SimulateDeactivate())
			require.Equal(t, before.Domain.Processes[archiveRPCSibling], after.Domain.Processes[archiveRPCSibling])
			require.Equal(t, before.Domain.Leases, after.Domain.Leases)
			t.Logf("committed domain status=%q control status=%q deaths=%d",
				after.Domain.Processes[archiveRPCWorker].Status, after.Control.WorkerStatus[archiveRPCWorker], probeResp.DeadProcesses)
			requireArchiveRPCWorkerAbsent(t, after)
			require.Zero(t, probeResp.DeadProcesses)
			require.Empty(t, after.Domain.PendingDeadAcks)
			require.Empty(t, after.Outbox)
			require.Equal(t, before.Domain.NextEventSeq, after.Domain.NextEventSeq)
			require.Empty(t, after.Domain.ProbeTargets)
		})
	}
}

func seedShutdownLivenessEnvelope(t *testing.T, store *actorrt.MemStateManager, status registry.ProcessStatus) archiveRPCEnvelope {
	t.Helper()
	env := readArchiveRPCEnvelope(t, store)
	proc := env.Domain.Processes[archiveRPCWorker]
	require.Equal(t, registry.StatusHealthy, proc.Status)
	require.Zero(t, proc.ActiveSlots)
	require.Contains(t, proc.Taints, registry.TaintShuttingDown)
	require.Equal(t, string(registry.StatusHealthy), env.Control.WorkerStatus[archiveRPCWorker])
	proc.LastHeartbeatAt = proc.LastHeartbeatAt.Add(-time.Minute)
	if status == registry.StatusSuspect {
		proc.Status = registry.StatusSuspect
		proc.ProbeNonce = 4
		proc.ProbeDispatchedAt = env.Domain.Processes[archiveRPCSibling].LastHeartbeatAt.Add(-time.Second)
		env.Control.WorkerStatus[archiveRPCWorker] = string(registry.StatusSuspect)
		if env.Control.ProbeNonce == nil {
			env.Control.ProbeNonce = make(map[string]uint64)
		}
		env.Control.ProbeNonce[archiveRPCWorker] = proc.ProbeNonce
		env.Control.ReadyWorkers = slices.DeleteFunc(env.Control.ReadyWorkers, func(id string) bool { return id == archiveRPCWorker })
		env.Control.SuspectWorkers = append(env.Control.SuspectWorkers, archiveRPCWorker)
	}
	env.Domain.Processes[archiveRPCWorker] = proc
	storeArchiveRPCEnvelope(t, store, env)
	return env
}

func newShutdownArchiveRPC(t *testing.T, store *actorrt.MemStateManager) manager.ActorManagerContext {
	t.Helper()
	rpc, status := manager.NewDefaultActorManagerContext("json")
	require.Equal(t, actorerr.Success, status)
	clock := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	rpc.RegisterActorImplFactory(func() actor.ServerContext {
		return &ShutdownArchiveActorWithMemStore{
			ProcessRegistryActor: genregistry.NewProcessRegistryActor(genregistry.Options{
				Clock: clock, Now: clock, SuspectTimeout: 10 * time.Second, DeadThreshold: 1,
			}),
			store: store,
		}
	})
	return rpc
}

func registerShutdownArchiveRPCFixture(t *testing.T, rpc manager.ActorManagerContext, leased, tainted bool) {
	t.Helper()
	register := func(id, arch string, slots int) {
		invokeArchiveFixture(t, rpc, "RegisterProcess", registry.RegisterProcessReq{
			ProcessID: id, AppID: "same-worker-app", Arch: arch, MaxConcurrency: slots,
			TotalMilliCPU: 8000, AllocatableMilliCPU: 8000, TotalMemoryBytes: 16 << 30, AllocatableMemoryBytes: 16 << 30,
		})
	}
	claim := func(key, arch, processID string) {
		raw := invokeArchiveFixture(t, rpc, "ClaimSlot", registry.ClaimSlotReq{
			LeaseKey: key, RequiredArch: arch, OwnerActorType: "TaskActor", OwnerActorID: key,
		})
		var resp registry.ClaimSlotResp
		require.NoError(t, json.Unmarshal(raw, &resp))
		require.True(t, resp.Granted)
		require.Equal(t, processID, resp.ProcessID)
	}
	register(archiveRPCWorker, "arm64", 2)
	register(archiveRPCSibling, "amd64", 1)
	claim("sibling-lease", "amd64", archiveRPCSibling)
	if leased {
		claim("worker-lease", "arm64", archiveRPCWorker)
	}
	if tainted {
		raw := invokeArchiveFixture(t, rpc, "UpdateTaints", registry.UpdateTaintsReq{ProcessID: archiveRPCWorker,
			Mode: registry.TaintUpdateModeAdd, Add: []string{registry.TaintShuttingDown}, AllowSystemTaintMutation: true})
		require.Contains(t, string(raw), `"taints":["nib.system/shutting-down"]`)
	}
}

func queueSiblingArchiveDrain(t *testing.T, rpc manager.ActorManagerContext) {
	t.Helper()
	raw := invokeArchiveFixture(t, rpc, "ClaimSlot", registry.ClaimSlotReq{
		LeaseKey: archiveRPCDrainKey, RequiredArch: "amd64", OwnerActorType: "TaskActor", OwnerActorID: "queued-sibling-task",
	})
	var resp registry.ClaimSlotResp
	require.NoError(t, json.Unmarshal(raw, &resp))
	require.False(t, resp.Granted)
	require.True(t, resp.Pending)
}

func invokeArchiveFixture(t *testing.T, rpc manager.ActorManagerContext, method string, req any) []byte {
	t.Helper()
	payload, err := json.Marshal(req)
	require.NoError(t, err)
	raw, status := rpc.InvokeMethod(t.Context(), registry.GlobalActorID, method, payload)
	require.Equal(t, actorerr.Success, status, "fixture RPC %s", method)
	return raw
}

func readArchiveRPCEnvelope(t *testing.T, store *actorrt.MemStateManager) archiveRPCEnvelope {
	t.Helper()
	var env archiveRPCEnvelope
	require.NoError(t, store.Get(t.Context(), actorrt.KeyActorEnvelope, &env))
	return env
}

func storeArchiveRPCEnvelope(t *testing.T, store *actorrt.MemStateManager, env archiveRPCEnvelope) {
	t.Helper()
	require.NoError(t, store.Set(t.Context(), actorrt.KeyActorEnvelope, env))
	require.NoError(t, store.Save(t.Context()))
}

func verifyArchiveRPC(t *testing.T, store *actorrt.MemStateManager, reason, drainTarget string) {
	t.Helper()
	rpc := newShutdownArchiveRPC(t, store)
	before := readArchiveRPCEnvelope(t, store)
	rawList := invokeArchiveFixture(t, rpc, "ListProcesses", registry.ListProcessesReq{})
	require.Contains(t, string(rawList), archiveRPCWorker, "cold activation must load the target fixture")
	if drainTarget == archiveRPCSibling {
		requireSiblingDrainFixture(t, before)
	}
	request := []byte(`{"process_id":"shutdown:worker/雪"}`)
	raw, status := rpc.InvokeMethod(t.Context(), registry.GlobalActorID, "ArchiveShutdownWorker", request)
	require.Equal(t, actorerr.Success, status, "archive rejections must survive RPC as reason payloads")
	requireArchiveRPCResponse(t, raw, reason == "", false, reason)
	after := readArchiveRPCEnvelope(t, store.SimulateDeactivate())
	require.Equal(t, before.Domain.Leases, after.Domain.Leases)
	require.Equal(t, before.Domain.LeaseKeys, after.Domain.LeaseKeys)
	require.Equal(t, before.Domain.NextEventSeq, after.Domain.NextEventSeq)
	require.Equal(t, before.Domain.PendingDeadAcks, after.Domain.PendingDeadAcks)
	require.Equal(t, before.Outbox, after.Outbox)
	require.Equal(t, before.Domain.Processes[archiveRPCSibling], after.Domain.Processes[archiveRPCSibling])
	if reason != "" {
		require.Equal(t, before.Domain.Processes[archiveRPCWorker], after.Domain.Processes[archiveRPCWorker])
		require.Equal(t, before.Domain.ActiveDrain, after.Domain.ActiveDrain)
		return
	}
	requireArchiveRPCWorkerAbsent(t, after)
	verifyArchiveRPCDrain(t, before, after, drainTarget)
	reopened := newShutdownArchiveRPC(t, store.SimulateDeactivate())
	retry, status := reopened.InvokeMethod(t.Context(), registry.GlobalActorID, "ArchiveShutdownWorker", request)
	require.Equal(t, actorerr.Success, status)
	requireArchiveRPCResponse(t, retry, false, true, registry.ArchiveAlreadyGone)
	require.Equal(t, after, readArchiveRPCEnvelope(t, store.SimulateDeactivate()), "a duplicate after cold activation must be a no-op")
}

func requireSiblingDrainFixture(t *testing.T, env archiveRPCEnvelope) {
	t.Helper()
	require.NotNil(t, env.Domain.ActiveDrain)
	require.Equal(t, archiveRPCSibling, env.Domain.ActiveDrain.TargetProcessID)
	require.Equal(t, archiveRPCDrainKey, env.Domain.ActiveDrain.LeaseKey)
	require.Equal(t, archiveRPCDrainKey, env.Control.DrainHolder)
	require.Equal(t, "RESERVED", env.Control.DrainPhase)
	require.True(t, env.Control.DrainActive)
	require.NotZero(t, env.Control.DrainEpoch)
	require.Equal(t, env.Control.DrainEpoch, env.Domain.DrainEpoch)
}

func verifyArchiveRPCDrain(t *testing.T, before, after archiveRPCEnvelope, drainTarget string) {
	t.Helper()
	if drainTarget == archiveRPCWorker {
		require.Nil(t, after.Domain.ActiveDrain)
		require.False(t, after.Control.DrainActive)
		require.Equal(t, "IDLE", after.Control.DrainPhase)
		return
	}
	require.Equal(t, before.Domain.ActiveDrain, after.Domain.ActiveDrain)
	require.Equal(t, before.Domain.DrainEpoch, after.Domain.DrainEpoch)
	require.Equal(t, before.Domain.PendingQueue, after.Domain.PendingQueue)
	require.Equal(t, before.Control.DrainActive, after.Control.DrainActive)
	require.Equal(t, before.Control.DrainHolder, after.Control.DrainHolder)
	require.Equal(t, before.Control.DrainPhase, after.Control.DrainPhase)
	require.Equal(t, before.Control.DrainEpoch, after.Control.DrainEpoch)
	require.Equal(t, before.Control.DrainOwner, after.Control.DrainOwner)
	require.Equal(t, before.Control.DrainGen, after.Control.DrainGen)
}

func requireArchiveRPCWorkerAbsent(t *testing.T, env archiveRPCEnvelope) {
	t.Helper()
	require.NotContains(t, env.Domain.Processes, archiveRPCWorker)
	require.NotContains(t, env.Control.ReadyWorkers, archiveRPCWorker)
	require.NotContains(t, env.Control.SuspectWorkers, archiveRPCWorker)
	status := env.Control.WorkerStatus[archiveRPCWorker]
	require.NotContains(t, []string{string(registry.StatusHealthy), string(registry.StatusSuspect), string(registry.StatusDead)}, status)
}

func requireArchiveRPCResponse(t *testing.T, raw []byte, archived, gone bool, reason string) {
	t.Helper()
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	require.Equal(t, archived, fields["archived"])
	if gone {
		require.Equal(t, true, fields["already_gone"])
	} else {
		require.NotEqual(t, true, fields["already_gone"])
	}
	if reason != "" {
		require.Equal(t, reason, fields["reason"])
	}
}

func TestShutdownArchive_LegacySiblingClaim(t *testing.T) {
	t.Setenv("DAPR_GRPC_ENDPOINT", "")
	store := actorrt.NewMemStateManager()
	rpc := newShutdownArchiveRPC(t, store)
	registerShutdownArchiveRPCFixture(t, rpc, false, true)
	env := readArchiveRPCEnvelope(t, store)
	// Earlier projections used the first ready worker, even when the scheduler
	// actually granted a different worker. The domain lease remains authoritative.
	env.Control.ClaimWorker["sibling-lease"] = archiveRPCWorker
	env.Control.WorkerShuttingDown = nil
	storeArchiveRPCEnvelope(t, store, env)
	cold := store.SimulateDeactivate()
	verifyArchiveRPC(t, cold, "", "")
	after := readArchiveRPCEnvelope(t, cold)
	require.Equal(t, archiveRPCSibling, after.Control.ClaimWorker["sibling-lease"])
	require.True(t, after.Control.ClaimHeld["sibling-lease"])
}

func TestShutdownArchive_MixedProbeBatch(t *testing.T) {
	t.Setenv("DAPR_GRPC_ENDPOINT", "")
	store := actorrt.NewMemStateManager()
	rpc := newShutdownArchiveRPC(t, store)
	registerShutdownArchiveRPCFixture(t, rpc, false, true)
	env := seedShutdownLivenessEnvelope(t, store, registry.StatusSuspect)
	other := env.Domain.Processes[archiveRPCWorker]
	other.ProcessID = "also-drained"
	env.Domain.Processes[other.ProcessID] = other
	env.Control.WorkerStatus[other.ProcessID] = string(registry.StatusSuspect)
	env.Control.WorkerMaxSlots[other.ProcessID] = other.MaxConcurrency
	env.Control.WorkerShuttingDown[other.ProcessID] = true
	env.Control.WorkerTainted[other.ProcessID] = true
	busy := env.Domain.Processes[archiveRPCSibling]
	busy.Status, busy.ProbeDispatchedAt, busy.ProbeNonce = registry.StatusSuspect, busy.LastHeartbeatAt, 2
	env.Domain.Processes[archiveRPCSibling] = busy
	env.Control.WorkerStatus[archiveRPCSibling] = string(registry.StatusSuspect)
	env.Control.SuspectWorkers = []string{other.ProcessID, archiveRPCSibling, archiveRPCWorker}
	env.Control.ReadyWorkers = nil
	storeArchiveRPCEnvelope(t, store, env)
	var req registry.ReportProbeResultsReq
	for _, id := range env.Control.SuspectWorkers {
		proc := env.Domain.Processes[id]
		req.Results = append(req.Results, registry.ProbeResultItem{ProcessID: id, ProbeNonce: proc.ProbeNonce, SnapshotHeartbeated: proc.LastHeartbeatAt, ErrorMessage: "unreachable"})
	}
	cold := store.SimulateDeactivate()
	raw := invokeArchiveFixture(t, newShutdownArchiveRPC(t, cold), "ReportProbeResults", req)
	var resp registry.ReportProbeResultsResp
	require.NoError(t, json.Unmarshal(raw, &resp))
	require.Equal(t, 1, resp.DeadProcesses)
	after := readArchiveRPCEnvelope(t, cold.SimulateDeactivate())
	requireArchiveRPCWorkerAbsent(t, after)
	require.NotContains(t, after.Domain.Processes, other.ProcessID)
	require.NotContains(t, after.Control.WorkerStatus, other.ProcessID)
	require.Empty(t, after.Control.WorkerShuttingDown)
	require.Empty(t, after.Control.SuspectWorkers)
	require.Empty(t, after.Control.ClaimHeld)
	require.Equal(t, string(registry.StatusDead), after.Control.WorkerStatus[archiveRPCSibling])
	require.Len(t, after.Domain.PendingDeadAcks, 1)
}

func TestShutdownArchive_SchedulingAdversarial(t *testing.T) {
	t.Setenv("DAPR_GRPC_ENDPOINT", "")
	for _, tc := range []struct {
		name                   string
		noQueue, existingDrain bool
	}{
		{name: "short_probe", noQueue: true},
		{name: "queued_claim"},
		{name: "existing_drain", existingDrain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := actorrt.NewMemStateManager()
			rpc := newShutdownArchiveRPC(t, store)
			invokeArchiveFixture(t, rpc, "RegisterProcess", registry.RegisterProcessReq{
				ProcessID: archiveRPCWorker, AppID: "worker", MaxConcurrency: 2,
				TotalMilliCPU: 8000, AllocatableMilliCPU: 8000, TotalMemoryBytes: 16 << 30, AllocatableMemoryBytes: 16 << 30,
			})
			claim := func(req registry.ClaimSlotReq) registry.ClaimSlotResp {
				t.Helper()
				var resp registry.ClaimSlotResp
				require.NoError(t, json.Unmarshal(invokeArchiveFixture(t, rpc, "ClaimSlot", req), &resp))
				return resp
			}
			original := registry.ClaimSlotReq{LeaseKey: "original", OwnerActorID: "original", OwnerActorType: "TaskActor", MilliCPU: 2000}
			granted := claim(original)
			require.True(t, granted.Granted)
			require.NotEmpty(t, granted.LeaseID)
			fresh := registry.ClaimSlotReq{LeaseKey: "fresh", OwnerActorID: "fresh", OwnerActorType: "TaskActor",
				NoQueue: tc.noQueue, Tolerations: []string{registry.TaintShuttingDown}}
			if tc.existingDrain {
				fresh.MilliCPU = 8000
				require.True(t, claim(fresh).Pending)
				drain := readArchiveRPCEnvelope(t, store).Domain.ActiveDrain
				require.NotNil(t, drain)
				require.Equal(t, archiveRPCWorker, drain.TargetProcessID)
			}
			invokeArchiveFixture(t, rpc, "UpdateTaints", registry.UpdateTaintsReq{ProcessID: archiveRPCWorker,
				Mode: registry.TaintUpdateModeAdd, Add: []string{registry.TaintShuttingDown}, AllowSystemTaintMutation: true})
			require.Nil(t, readArchiveRPCEnvelope(t, store).Domain.ActiveDrain)
			replay := claim(original)
			require.True(t, replay.Granted)
			require.Equal(t, granted.LeaseID, replay.LeaseID)
			require.False(t, claim(fresh).Granted)
			env := readArchiveRPCEnvelope(t, store)
			require.Nil(t, env.Domain.ActiveDrain)
			require.False(t, env.Control.DrainActive)
			require.Len(t, env.Domain.Leases, 1)
			require.Equal(t, 1, env.Control.WorkerSlots[archiveRPCWorker])
			raw := invokeArchiveFixture(t, rpc, "ReleaseSlot", registry.ReleaseSlotReq{LeaseID: granted.LeaseID, LeaseKey: original.LeaseKey})
			require.Contains(t, string(raw), `"released":true`)
			raw = invokeArchiveFixture(t, rpc, "ArchiveShutdownWorker", registry.ArchiveShutdownWorkerReq{ProcessID: archiveRPCWorker})
			requireArchiveRPCResponse(t, raw, true, false, "")
			requireArchiveRPCWorkerAbsent(t, readArchiveRPCEnvelope(t, store))
		})
	}
}

func TestShutdownArchive_MixedProbePreservesThirdDrain(t *testing.T) {
	t.Setenv("DAPR_GRPC_ENDPOINT", "")
	store := actorrt.NewMemStateManager()
	rpc := newShutdownArchiveRPC(t, store)
	registerShutdownArchiveRPCFixture(t, rpc, false, true)
	const busyID = "crashing-worker"
	invokeArchiveFixture(t, rpc, "RegisterProcess", registry.RegisterProcessReq{
		ProcessID: busyID, AppID: "busy", Arch: "riscv64", MaxConcurrency: 1,
		TotalMilliCPU: 8000, AllocatableMilliCPU: 8000, TotalMemoryBytes: 16 << 30, AllocatableMemoryBytes: 16 << 30,
	})
	raw := invokeArchiveFixture(t, rpc, "ClaimSlot", registry.ClaimSlotReq{
		LeaseKey: "busy-lease", RequiredArch: "riscv64", OwnerActorType: "TaskActor", OwnerActorID: "busy",
	})
	var granted registry.ClaimSlotResp
	require.NoError(t, json.Unmarshal(raw, &granted))
	require.True(t, granted.Granted)
	require.Equal(t, busyID, granted.ProcessID)
	queueSiblingArchiveDrain(t, rpc)
	before := seedShutdownLivenessEnvelope(t, store, registry.StatusSuspect)
	requireSiblingDrainFixture(t, before)
	busy := before.Domain.Processes[busyID]
	require.Equal(t, 1, busy.ActiveSlots)
	busy.Status, busy.ProbeDispatchedAt, busy.ProbeNonce = registry.StatusSuspect, busy.LastHeartbeatAt, 2
	before.Domain.Processes[busyID] = busy
	before.Control.WorkerStatus[busyID] = string(registry.StatusSuspect)
	before.Control.ProbeNonce[busyID] = busy.ProbeNonce
	before.Control.SuspectWorkers = []string{busyID, archiveRPCWorker}
	before.Control.ReadyWorkers = []string{archiveRPCSibling}
	storeArchiveRPCEnvelope(t, store, before)
	var req registry.ReportProbeResultsReq
	for _, id := range before.Control.SuspectWorkers {
		proc := before.Domain.Processes[id]
		req.Results = append(req.Results, registry.ProbeResultItem{ProcessID: id, ProbeNonce: proc.ProbeNonce,
			SnapshotHeartbeated: proc.LastHeartbeatAt, ErrorMessage: "unreachable"})
	}
	cold := store.SimulateDeactivate()
	raw = invokeArchiveFixture(t, newShutdownArchiveRPC(t, cold), "ReportProbeResults", req)
	var resp registry.ReportProbeResultsResp
	require.NoError(t, json.Unmarshal(raw, &resp))
	require.Equal(t, 1, resp.DeadProcesses)
	after := readArchiveRPCEnvelope(t, cold.SimulateDeactivate())
	requireArchiveRPCWorkerAbsent(t, after)
	require.Len(t, after.Domain.Processes, 2)
	require.Equal(t, registry.StatusDead, after.Domain.Processes[busyID].Status)
	require.Equal(t, string(registry.StatusDead), after.Control.WorkerStatus[busyID])
	require.Len(t, after.Domain.PendingDeadAcks, 1)
	require.Equal(t, before.Domain.Processes[archiveRPCSibling], after.Domain.Processes[archiveRPCSibling])
	requireSiblingDrainFixture(t, after)
	verifyArchiveRPCDrain(t, before, after, archiveRPCSibling)
}
