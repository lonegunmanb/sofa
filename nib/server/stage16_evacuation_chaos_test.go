package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/stretchr/testify/require"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
)

// TestStage16EvacuationChaos exercises the authenticated PubSub entrypoint, production Dapr
// adapters, durable registry actor, and coordinator recovery across a fresh server instance.
func TestStage16EvacuationChaos(t *testing.T) {
	// Probe 1: fresh-server recovery is interleaved with repeated shutdown delivery.
	// Probe 2: task IDs and process IDs share one app but retain separate leases and provenance.
	// Probe 3: assert persisted registry/task JSON outcomes and independent dispatcher wake state.
	// Probe 4: duplicate and out-of-order deliveries must be idempotent and retryable.
	// Probe 5: authenticated CloudEvent JSON crosses the real server handler and Dapr adapters.
	t.Run("multi_worker_restart_and_duplicate_delivery", testStage16MultiWorkerRestartAndDuplicateDelivery)
	t.Run("out_of_order_completion_retries_until_pause_settles", testStage16OutOfOrderCompletionRetries)
	t.Run("registry_restart_preserves_shutdown_taint_and_global_resume_latch", testStage16RegistryRestartPreservesShutdownLatch)
}

func testStage16MultiWorkerRestartAndDuplicateDelivery(t *testing.T) {
	reg := newEvac269Registry(t)
	ref := evac269Claim(t, reg, evac269Task, "arm64", evac269Process)
	unrelated := evac269Claim(t, reg, "independent-task", "amd64", evac269Sibling)
	states := evac269RecoveryStates()
	states[ref.TaskID] = json.RawMessage(`{"found":true,"status":"PAUSED","generation":17,"attempt":2,"pause_source":"evacuation","evacuation_process_id":"draining-process"}`)
	rpc := &evac269RPC{states: states, worker: func(context.Context, string, string, string, *daprclient.DataContent) ([]byte, error) {
		return []byte(`{"found":true,"accepted":true}`), nil
	}}
	first, _ := newEvac269Server(t, reg, rpc)
	requested := evac269Payload(t, registry.WorkerEventShutdownRequested)
	requireEvac269Ack(t, evac269Callback(first, t.Context(), requested), "SUCCESS")
	_, err := reg.ReleaseSlot(t.Context(), &registry.ReleaseSlotReq{LeaseID: ref.LeaseID, LeaseKey: ref.LeaseKey})
	require.NoError(t, err)
	// A new coordinator has no process-local requested-event state. Completion carries
	// the durable task snapshot, so recovery must still resume only the evacuated task.
	restarted, dispatcher := newEvac269Server(t, reg, rpc)
	completed := evac269Payload(t, registry.WorkerEventShutdownCompleted, ref)
	requireEvac269Ack(t, evac269Callback(restarted, t.Context(), completed), "SUCCESS")
	requireEvac269Ack(t, evac269Callback(restarted, t.Context(), completed), "SUCCESS")
	requireEvac269Resume(t, rpc, dispatcher)
	view := evac269Processes(t, reg)
	require.Len(t, view.Processes, 1)
	require.Equal(t, evac269Sibling, view.Processes[0].ProcessID)
	require.Len(t, view.Leases, 1)
	require.Equal(t, unrelated.LeaseID, view.Leases[0].LeaseID)
	require.Len(t, rpc.writes(), 1, "duplicate PubSub completion must not replay ResumeTask")
}

func testStage16OutOfOrderCompletionRetries(t *testing.T) {
	reg := newEvac269Registry(t)
	ref := evac269Claim(t, reg, evac269Task, "arm64", evac269Process)
	rpc := &evac269RPC{states: evac269RecoveryStates()}
	srv, dispatcher := newEvac269Server(t, reg, rpc)
	completed := evac269Payload(t, registry.WorkerEventShutdownCompleted, ref)
	retry, err := srv.HandleWorkerShutdownEvent(t.Context(), completed)
	require.Error(t, err)
	require.True(t, retry, "completion arriving before shutdown_requested must ask Dapr for redelivery")
	require.Empty(t, rpc.writes())
	require.Empty(t, dispatcher.wakeChannel())
	requested := evac269Payload(t, registry.WorkerEventShutdownRequested)
	requireEvac269Ack(t, evac269Callback(srv, t.Context(), requested), "SUCCESS")
	released, err := reg.ReleaseSlot(t.Context(), &registry.ReleaseSlotReq{LeaseID: ref.LeaseID, LeaseKey: ref.LeaseKey})
	require.NoError(t, err)
	require.True(t, released.Released)
	requireEvac269Ack(t, evac269Callback(srv, t.Context(), completed), "SUCCESS")
	requireEvac269Resume(t, rpc, dispatcher)
}

func testStage16RegistryRestartPreservesShutdownLatch(t *testing.T) {
	ctx := t.Context()
	sm := actorrt.NewMemStateManager()
	clock := func() time.Time { return time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC) }
	activate := func() *genregistry.ProcessRegistryActor {
		a := genregistry.NewProcessRegistryActor(genregistry.Options{Clock: clock, Now: clock})
		a.SetID(registry.GlobalActorID)
		a.SetStateManager(sm)
		return a
	}
	reg := activate()
	_, err := reg.RegisterProcess(ctx, &registry.RegisterProcessReq{ProcessID: "crash-mid-drain", AppID: "worker", Arch: "amd64", MaxConcurrency: 1})
	require.NoError(t, err)
	claim, err := reg.ClaimSlot(ctx, &registry.ClaimSlotReq{LeaseKey: "crash-lease", OwnerActorType: task.ActorType, OwnerActorID: "crash-task"})
	require.NoError(t, err)
	require.True(t, claim.Granted)
	_, err = reg.UpdateTaints(ctx, &registry.UpdateTaintsReq{ProcessID: claim.ProcessID, Mode: registry.TaintUpdateModeAdd, Add: []string{registry.TaintShuttingDown}, AllowSystemTaintMutation: true})
	require.NoError(t, err)
	_, err = reg.SetAutoResumeBlocked(ctx, &registry.SetAutoResumeBlockedReq{Blocked: true})
	require.NoError(t, err)
	reg = activate()
	blocked, err := reg.GetAutoResumeBlocked(ctx, &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	require.True(t, blocked.Blocked)
	view, err := reg.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, view.Processes, 1)
	require.Contains(t, view.Processes[0].Taints, registry.TaintShuttingDown)
	require.Equal(t, 1, view.Processes[0].ActiveSlots, "an in-flight crash must remain eligible for ordinary DEAD fallback")
}
