package integration_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
)

// TestStage16WorkerShutdownMigrationWireRecovery validates the cross-process wire and
// persistence contract used by the OperatorActor/RunActor control plane and nib worker plane.
// The owner actors remain in their existing actor integration suites; this seam verifies that
// a replacement nib server can consume the exact serialized completion after a restart.
func TestStage16WorkerShutdownMigrationWireRecovery(t *testing.T) {
	ctx := t.Context()
	now := func() time.Time { return time.Date(2026, 12, 25, 1, 2, 3, 0, time.UTC) }
	sm := actorrt.NewMemStateManager()
	newRegistry := func() *genregistry.ProcessRegistryActor {
		a := genregistry.NewProcessRegistryActor(genregistry.Options{Clock: now, Now: now})
		a.SetID(registry.GlobalActorID)
		a.SetStateManager(sm)
		return a
	}
	reg := newRegistry()
	for _, id := range []string{"shutdown-worker", "healthy-worker"} {
		_, err := reg.RegisterProcess(ctx, &registry.RegisterProcessReq{ProcessID: id, AppID: "worker-app", Arch: "amd64", MaxConcurrency: 1})
		require.NoError(t, err)
	}
	claim, err := reg.ClaimSlot(ctx, &registry.ClaimSlotReq{LeaseKey: "run/node/lease", OwnerActorType: task.ActorType, OwnerActorID: "task/雪"})
	require.NoError(t, err)
	require.True(t, claim.Granted)
	_, err = reg.UpdateTaints(ctx, &registry.UpdateTaintsReq{ProcessID: claim.ProcessID, Mode: registry.TaintUpdateModeAdd, Add: []string{registry.TaintShuttingDown}, AllowSystemTaintMutation: true})
	require.NoError(t, err)
	_, err = reg.SetAutoResumeBlocked(ctx, &registry.SetAutoResumeBlockedReq{Blocked: true})
	require.NoError(t, err)

	wire, err := json.Marshal(registry.WorkerShutdownEvent{
		EventID: "completed/雪", Kind: registry.WorkerEventShutdownCompleted, ProcessID: claim.ProcessID,
		AppID: "worker-app", ActiveTasks: []registry.ShutdownTaskRef{{TaskID: "task/雪", Generation: 9, Attempt: 3, LeaseID: claim.LeaseID, LeaseKey: claim.LeaseKey}}, Timestamp: now(),
	})
	require.NoError(t, err)
	reg = newRegistry() // models a fresh control-plane process after persisted actor state reload
	var completed registry.WorkerShutdownEvent
	require.NoError(t, json.Unmarshal(wire, &completed))
	require.Equal(t, "task/雪", completed.ActiveTasks[0].TaskID)
	blocked, err := reg.GetAutoResumeBlocked(ctx, &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	require.True(t, blocked.Blocked, "#149 global SystemPause latch must survive process restart")
	view, err := reg.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, view.Processes, 2)
	var shuttingDown registry.ProcessRecord
	for _, proc := range view.Processes {
		if proc.ProcessID == completed.ProcessID {
			shuttingDown = proc
		}
	}
	require.Contains(t, shuttingDown.Taints, registry.TaintShuttingDown)
	require.Equal(t, 1, shuttingDown.ActiveSlots)
	// Exercise the actual OperatorActor over the authenticated nib REST seam, then let a
	// real RunActor consult that same actor before it admits a new run.
	const token = "stage16-migration-token"
	nib, err := nibserver.New(nibserver.Config{DevMode: true, APIToken: token, Registry: reg})
	require.NoError(t, err)
	endpoint := httptest.NewServer(nib.PublicHandler())
	t.Cleanup(endpoint.Close)
	operator := run.NewOperatorActor(run.OperatorOptions{Clock: now, NibClient: nibclient.New(endpoint.URL, token)})
	operator.SetID(run.GlobalOperatorActorID)
	operator.SetStateManager(sm)
	paused, err := operator.SystemPause(ctx, &run.SystemPauseReq{Reason: "hold evacuation resume"})
	require.NoError(t, err)
	require.True(t, paused.Paused)
	gate := stage16OperatorGate{operator: operator}
	runActor := run.NewRunActor(run.RunOptions{OperatorIndex: gate})
	runActor.SetID("new-run")
	runActor.SetStateManager(actorrt.NewMemStateManager())
	start, err := runActor.StartRun(ctx, &run.StartRunReq{RunID: "new-run"})
	require.NoError(t, err)
	require.False(t, start.Accepted)
	require.Equal(t, run.ErrCodeSystemPaused, start.ErrorCode)
	// #150 is independent of the global pause record and remains asserted on the work plane.
	_, err = reg.SetEmergencyStop(ctx, &registry.SetEmergencyStopReq{Enabled: true, Generation: 2})
	require.NoError(t, err)
	latches, err := reg.GetAutoResumeBlocked(ctx, &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	require.True(t, latches.Blocked)
	require.True(t, latches.EmergencyStop)
}

type stage16OperatorGate struct {
	run.OperatorIndex
	operator *run.OperatorActor
}

func (g stage16OperatorGate) GetSystemPauseStatus(ctx context.Context) (*run.SystemPauseResp, error) {
	return g.operator.GetSystemPause(ctx, &run.GetSystemPauseReq{})
}
