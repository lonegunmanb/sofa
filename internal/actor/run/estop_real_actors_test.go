package run

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
)

type estopNoopReminderScheduler struct{}

func (estopNoopReminderScheduler) RegisterReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

func (estopNoopReminderScheduler) UnregisterReminder(context.Context, string, string, string) error {
	return nil
}

// estopRegistryReleaser adapts TaskActor PendingRelease obligations straight to
// the real ProcessRegistryActor ReleaseSlot RPC, mirroring the production
// InvokerClaimReleaser boundary without a fake lease bookkeeping layer.
type estopRegistryReleaser struct {
	reg *genregistry.ProcessRegistryActor
}

func (r estopRegistryReleaser) ReleaseClaim(ctx context.Context, req tasktypes.ReleaseClaimReq) (tasktypes.ReleaseClaimResp, error) {
	resp, err := r.reg.ReleaseSlot(ctx, &regtypes.ReleaseSlotReq{LeaseID: req.LeaseID, LeaseKey: req.LeaseKey})
	if err != nil {
		return tasktypes.ReleaseClaimResp{}, err
	}
	return tasktypes.ReleaseClaimResp{Closed: resp != nil && resp.Released}, nil
}

// estopTaskHTTPServer exposes the real TaskActor over the production nib HTTP
// API shape consumed by NibTaskBridge / nibclient.
type estopTaskHTTPServer struct {
	actor     *gentask.TaskActor
	mu        sync.Mutex
	pauseReqs []tasktypes.PauseTaskReq
}

func (s *estopTaskHTTPServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && path == "/api/v1/tasks":
		var req tasktypes.SubmitTaskReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp, err := s.actor.SubmitTask(r.Context(), &req)
		writeEstopJSON(w, resp, err)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/pause"):
		var req tasktypes.PauseTaskReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req.TaskID = estopTaskIDFromPath(path, "/pause")
		s.mu.Lock()
		s.pauseReqs = append(s.pauseReqs, req)
		s.mu.Unlock()
		resp, err := s.actor.PauseTask(r.Context(), &req)
		writeEstopJSON(w, resp, err)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/resume"):
		var req tasktypes.ResumeTaskReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req.TaskID = estopTaskIDFromPath(path, "/resume")
		resp, err := s.actor.ResumeTask(r.Context(), &req)
		writeEstopJSON(w, resp, err)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/api/v1/tasks/"):
		id, _, _ := strings.Cut(strings.TrimPrefix(path, "/api/v1/tasks/"), "/")
		gen, _ := strconv.ParseUint(r.URL.Query().Get("generation"), 10, 64)
		resp, err := s.actor.GetTask(r.Context(), &tasktypes.GetTaskReq{TaskID: id, Generation: gen})
		writeEstopJSON(w, resp, err)
	default:
		http.NotFound(w, r)
	}
}

func (s *estopTaskHTTPServer) recordedPauseReqs() []tasktypes.PauseTaskReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]tasktypes.PauseTaskReq(nil), s.pauseReqs...)
}

func estopTaskIDFromPath(path, suffix string) string {
	trimmed := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/tasks/"), suffix)
	return strings.TrimSuffix(trimmed, "/")
}

func writeEstopJSON(w http.ResponseWriter, resp any, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// TestGlobalEstopRealActorsRetireTaskLeaseAndResumeRecovers drives the real
// RunActor, generated TaskActor and generated ProcessRegistryActor together:
// E-Stop parks the authoritative RunActor, fences the live TaskActor attempt
// through EstopGeneration, retires the registry lease so the single worker slot
// frees up, rejects late checkpoints, and Resume issues ResumeTask so the task
// requeues with the stop fence cleared and its checkpoint intact.
func TestGlobalEstopRealActorsRetireTaskLeaseAndResumeRecovers(t *testing.T) {
	ctx := context.Background()
	now := func() time.Time { return time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC) }
	const (
		runID    = "run-estop-real-actors"
		nodeAddr = "worker.w1"
		workerID = "w1"
	)

	regSM := actorrt.NewMemStateManager()
	reg := genregistry.NewProcessRegistryActor(genregistry.Options{
		Clock:        now,
		Now:          now,
		SchedulerAlg: wontonsched.ScoringSpread,
	})
	reg.SetID(regtypes.GlobalActorID)
	reg.SetStateManager(regSM)
	_, err := reg.RegisterProcess(ctx, &regtypes.RegisterProcessReq{
		ProcessID:          workerID,
		AppID:              "worker-" + workerID,
		MaxConcurrency:     1,
		Arch:               "linux/amd64",
		SupportedExecutors: []string{"sofa.worker.v1"},
	})
	require.NoError(t, err)

	taskSM := actorrt.NewMemStateManager()
	taskActor := gentask.NewTaskActor(gentask.Options{
		ReminderScheduler: estopNoopReminderScheduler{},
		Clock:             now,
		Releaser:          estopRegistryReleaser{reg: reg},
	})
	taskActor.SetID("task-actor-estop")
	taskActor.SetStateManager(taskSM)

	owner := nibTaskOwner(runID, nodeAddr, NibTaskRoleWorker)
	taskID := nibTaskID(runID, nodeAddr, NibTaskRoleWorker, 1)
	submitResp, err := taskActor.SubmitTask(ctx, &tasktypes.SubmitTaskReq{
		Spec: model.TaskSpec{
			TaskID:     taskID,
			Owner:      owner,
			Executor:   "sofa.worker.v1",
			Generation: 1,
			Payload:    []byte(`{"step":"one"}`),
		},
		IssuedAt:       now().Add(-time.Minute),
		SubmitDeadline: now().Add(10 * time.Minute),
	})
	require.NoError(t, err)
	require.True(t, submitResp.Accepted, "submit rejected: %+v", submitResp)

	claimReq := &regtypes.ClaimSlotReq{
		LeaseKey:       "run-estop-real-actors/worker.w1/g1",
		OwnerActorType: tasktypes.ActorType,
		OwnerActorID:   taskID,
		OwnerNamespace: owner.Namespace,
		OwnerKind:      owner.Kind,
		RunID:          runID,
		NodeAddr:       nodeAddr,
		RequiredArch:   "linux/amd64",
		Executor:       "sofa.worker.v1",
		IssuedAt:       now(),
		MilliCPU:       100,
	}
	claim, err := reg.ClaimSlot(ctx, claimReq)
	require.NoError(t, err)
	require.True(t, claim.Granted, "initial worker slot must be grantable")
	require.Equal(t, workerID, claim.ProcessID)

	// With the single slot occupied, another claim must be refused: the E-Stop
	// test proves the task's lease really owned the worker slot.
	busyClaim, err := reg.ClaimSlot(ctx, &regtypes.ClaimSlotReq{
		LeaseKey: "run-estop-real-actors/other/g1", OwnerActorType: tasktypes.ActorType,
		OwnerActorID: "other-task", Executor: "sofa.worker.v1", IssuedAt: now(), MilliCPU: 100, NoQueue: true,
	})
	require.NoError(t, err)
	assert.False(t, busyClaim.Granted, "only slot is occupied before E-Stop")

	bindResp, err := taskActor.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: taskID, Generation: 1, Attempt: 1,
		LeaseID: claim.LeaseID, LeaseKey: claimReq.LeaseKey, ProcessID: claim.ProcessID, AppID: claim.AppID,
	})
	require.NoError(t, err)
	require.True(t, bindResp.Accepted)
	startResp, err := taskActor.StartExecution(ctx, &tasktypes.StartExecutionReq{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: claim.LeaseID,
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted)
	ckpt, err := taskActor.Checkpoint(ctx, &tasktypes.CheckpointReq{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: claim.LeaseID,
		CheckpointSeq: 1, SavedAt: now(),
	})
	require.NoError(t, err)
	require.True(t, ckpt.Accepted)

	taskSrv := &estopTaskHTTPServer{actor: taskActor}
	httpSrv := httptest.NewServer(taskSrv)
	t.Cleanup(httpSrv.Close)
	client := nibclient.New(httpSrv.URL, "")

	rootDir := t.TempDir()
	configDir := filepath.Join(rootDir, "config")
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	planned, err := plan.New(plan.Args{
		Directory:  rootDir,
		BundlePath: "config",
		Nodes: []plan.NodeSpec{{
			Address:          nodeAddr,
			CanonicalAddress: nodeAddr,
			Kind:             "worker",
			Config:           cty.EmptyObjectVal,
		}},
		Outputs:          map[string]plan.OutputSpec{},
		Context:          map[string]cty.Value{},
		LocalExpressions: map[string]string{},
		Tools:            map[string]plan.ToolSpec{},
	})
	require.NoError(t, err)
	archivePath := filepath.Join(rootDir, "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{ConfigDir: configDir}))
	archiveFile, err := os.Open(archivePath)
	require.NoError(t, err)
	blobStore, err := blob.NewLocalStore(filepath.Join(rootDir, "blobs"))
	require.NoError(t, err)
	planMeta, err := blobStore.Put(ctx, "runs/"+runID+"/plan/plan.sofaplan", archiveFile, "")
	require.NoError(t, err)
	require.NoError(t, archiveFile.Close())

	runSM := newProbeStateManager()
	runSM.seed(t, runStateKey, persistedRunState{
		RunID:        runID,
		Status:       RunStatusRunning,
		PlanBlobKey:  planMeta.Key,
		PlanSHA256:   planMeta.SHA256,
		SeedsApplied: true,
		Nodes: map[string]*nodeStateRecord{
			nodeAddr: {
				Address:          nodeAddr,
				CanonicalAddress: nodeAddr,
				Kind:             "worker",
				Status:           StatusRunning,
				CurrentEpoch:     1,
				TaskID:           taskID,
				Generation:       1,
			},
		},
	})
	runActor := newProbeRunActor(t, runID, runSM, RunOptions{
		NibClient:       client,
		Clock:           now,
		BlobStore:       blobStore,
		BundleCacheRoot: filepath.Join(rootDir, "bundles"),
	})

	// E-Stop: park the authoritative RunActor with the durable E-Stop generation.
	_, err = runActor.PauseRun(ctx, &PauseRunReq{
		PauseSource: PauseSourceEstop,
		Generation:  5,
		Reason:      "operator estop",
	})
	require.NoError(t, err)

	pauses := taskSrv.recordedPauseReqs()
	require.NotEmpty(t, pauses, "E-Stop must issue a fenced PauseTask to nib")
	assert.Equal(t, taskID, pauses[0].TaskID)
	assert.Equal(t, uint64(5), pauses[0].EstopGeneration)

	require.Eventually(t, func() bool {
		env, lErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, taskSM)
		return lErr == nil && env.Domain.Task != nil && env.Domain.Task.Status == model.TaskStatusPaused
	}, 2*time.Second, 10*time.Millisecond, "real TaskActor must pause and retire its lease")

	taskEnv, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, taskSM)
	require.NoError(t, err)
	assert.Equal(t, uint64(5), taskEnv.Domain.Task.EstopGeneration)
	assert.Equal(t, uint64(1), taskEnv.Control.CheckpointSeq)

	// A late checkpoint arriving after the durable stop commits must be rejected.
	lateCkpt, err := taskActor.Checkpoint(ctx, &tasktypes.CheckpointReq{
		TaskID: taskID, Generation: 1, Attempt: 1, LeaseID: claim.LeaseID,
		CheckpointSeq: 2, SavedAt: now(),
	})
	require.NoError(t, err)
	assert.False(t, lateCkpt.Accepted)
	assert.Equal(t, uint64(1), taskEnv.Control.CheckpointSeq)

	// The real registry lease was retired, so the single worker slot is free.
	processes, err := reg.ListProcesses(ctx, &regtypes.ListProcessesReq{})
	require.NoError(t, err)
	assert.Empty(t, processes.Leases, "E-Stop must retire the active registry lease")
	freeClaim, err := reg.ClaimSlot(ctx, &regtypes.ClaimSlotReq{
		LeaseKey: "run-estop-real-actors/reclaim/g1", OwnerActorType: tasktypes.ActorType,
		OwnerActorID: "reclaim-task", Executor: "sofa.worker.v1", IssuedAt: now(), NoQueue: true,
	})
	require.NoError(t, err)
	assert.True(t, freeClaim.Granted, "retired lease must free the worker slot: %+v", freeClaim)
	if freeClaim.Granted {
		_, err = reg.ReleaseSlot(ctx, &regtypes.ReleaseSlotReq{LeaseID: freeClaim.LeaseID, LeaseKey: freeClaim.LeaseKey})
		require.NoError(t, err)
	}

	// The RunActor is durably parked as an E-Stop pause, not left RUNNING.
	runState, ok, err := runActor.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, runState.ManualPaused)
	assert.Equal(t, PauseSourceEstop, runState.PauseSource)
	assert.Equal(t, RunStatusPausing, runState.Status)

	// Reconcile resends the pause, observes the now-PAUSED nib task, and settles.
	_, err = runActor.Reconcile(ctx, &ReconcileReq{})
	require.NoError(t, err)
	runState, ok, err = runActor.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, RunStatusPaused, runState.Status, "node=%+v", runState.Nodes[nodeAddr])
	assert.True(t, runState.Nodes[nodeAddr].NibPaused)

	// Global Resume with a newer Operator generation clears the stop and
	// requeues the real TaskActor from its last checkpoint.
	_, err = runActor.ResumeRun(ctx, &ResumeRunReq{Source: PauseSourceGlobal, Generation: 6})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		env, lErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, taskSM)
		return lErr == nil && env.Domain.Task != nil && env.Domain.Task.Status == model.TaskStatusQueued
	}, 2*time.Second, 10*time.Millisecond, "Resume must requeue the fenced nib task")
	taskEnv, err = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, taskSM)
	require.NoError(t, err)
	assert.Equal(t, uint64(0), taskEnv.Domain.Task.EstopGeneration)
	assert.Equal(t, uint64(1), taskEnv.Control.CheckpointSeq, "checkpoint survives E-Stop/Resume recovery")
	assert.Equal(t, uint64(2), taskEnv.Domain.Task.Attempt, "Resume advances the attempt for fresh execution")

	runState, ok, err = runActor.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.False(t, runState.ManualPaused)
	assert.NotEqual(t, StatusRunning, runState.Nodes[nodeAddr].Status, "stopped task must not remain stuck RUNNING")
	assert.False(t, runState.Nodes[nodeAddr].NibPaused)
}
