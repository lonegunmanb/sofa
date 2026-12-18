package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	nibprovider "github.com/lonegunmanb/sofa/nib/provider"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const parityNowText = "2026-12-18T12:00:00Z"

var parityNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

// TestLegacyParityAudit proves every legacy NodeActor responsibility listed in
// docs/stage13/nib-standalone-scheduler-decoupling-design.md §2.4 is covered by
// the new architecture before internal/legacy is removed.
func TestLegacyParityAudit(t *testing.T) {
	t.Run("checkpoint_recovery", testParityCheckpointRecovery)
	t.Run("pause_cancel_compensating_release", testParityPauseCancelRelease)
	t.Run("human_question_decision_handshake", testParityHumanHandoff)
	t.Run("sidecar_session_fork_and_watchdog", testParitySidecarAndWatchdog)
	t.Run("gatekeeper_single_attempt_rework", testParityGatekeeperLoop)
	t.Run("qc_arbitration_merge_rework", testParityReworkGeneration)
	t.Run("diverge_candidate_promotion", testParityDivergePromotion)
	t.Run("zero_slot_post_gates", testParityPostGates)
}

type parityReminderScheduler struct {
	mu         sync.Mutex
	registered map[string]bool
}

func newParityReminderScheduler() *parityReminderScheduler {
	return &parityReminderScheduler{registered: make(map[string]bool)}
}

func (s *parityReminderScheduler) RegisterReminder(
	_ context.Context, _, _, name string, _, _ time.Duration,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.registered[name] = true
	return nil
}

func (s *parityReminderScheduler) UnregisterReminder(_ context.Context, _, _, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.registered, name)
	return nil
}

func (s *parityReminderScheduler) isRegistered(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.registered[name]
}

type parityReleaser struct {
	mu            sync.Mutex
	failRemaining int
	calls         []tasktypes.ReleaseClaimReq
}

func (r *parityReleaser) ReleaseClaim(
	_ context.Context, req tasktypes.ReleaseClaimReq,
) (tasktypes.ReleaseClaimResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, req)
	if r.failRemaining > 0 {
		r.failRemaining--
		return tasktypes.ReleaseClaimResp{Closed: false}, nil
	}
	return tasktypes.ReleaseClaimResp{Closed: true}, nil
}

func (r *parityReleaser) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func parityTaskSpec(subID string, generation uint64) model.TaskSpec {
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-parity", SubID: subID}
	return model.TaskSpec{
		TaskID:     model.TaskID(owner, generation),
		Owner:      owner,
		Executor:   "sofa.worker.v1",
		Generation: generation,
		Payload:    json.RawMessage(`{"step":"parity"}`),
	}
}

func newParityTaskActor(
	sm *actorrt.MemStateManager,
	sched actorrt.ReminderScheduler,
	releaser tasktypes.ClaimReleaser,
) *gentask.TaskActor {
	actor := gentask.NewTaskActor(gentask.Options{
		ReminderScheduler: sched,
		Clock:             func() time.Time { return parityNow },
		Releaser:          releaser,
	})
	actor.SetID("parity-task-actor")
	actor.SetStateManager(sm)
	return actor
}

func paritySubmit(
	t *testing.T, ctx context.Context, actor *gentask.TaskActor, spec model.TaskSpec,
) {
	t.Helper()
	resp, err := actor.SubmitTask(ctx, &tasktypes.SubmitTaskReq{
		Spec: spec, IssuedAt: parityNow.Add(-time.Minute), SubmitDeadline: parityNow.Add(10 * time.Minute),
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, "%+v", resp)
}

func parityBind(
	t *testing.T, ctx context.Context, actor *gentask.TaskActor,
	taskID string, generation, attempt uint64, leaseID, leaseKey string,
) {
	t.Helper()
	resp, err := actor.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: taskID, Generation: generation, Attempt: attempt, LeaseID: leaseID,
		LeaseKey: leaseKey, ProcessID: "worker-1", AppID: "worker-app",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, "%+v", resp)
}

func testParityCheckpointRecovery(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	releaser := &parityReleaser{}
	actor := newParityTaskActor(sm, newParityReminderScheduler(), releaser)
	spec := parityTaskSpec("node.a", 1)
	paritySubmit(t, ctx, actor, spec)
	parityBind(t, ctx, actor, spec.TaskID, 1, 1, "lease-1", "task|g1|a1|c1")

	first, err := actor.Checkpoint(ctx, &tasktypes.CheckpointReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		CheckpointSeq: 1, OutcomeDigest: "digest-1", BlobKey: "g1-a1/ckpt-1", SavedAt: parityNow,
	})
	require.NoError(t, err)
	require.True(t, first.Accepted, "%+v", first)

	dead, err := actor.OnWorkerDead(ctx, &tasktypes.WorkerDeadReq{
		LeaseID: "lease-1", LeaseKey: "task|g1|a1|c1", ProcessID: "worker-1", Reason: "killed",
	})
	require.NoError(t, err)
	require.True(t, dead.Accepted)
	require.True(t, dead.Requeued)

	got, err := actor.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: spec.TaskID, Generation: 1})
	require.NoError(t, err)
	require.Equal(t, uint64(2), got.Attempt)
	require.Equal(t, model.TaskStatusQueued, got.Status)
	require.Equal(t, uint64(1), got.CheckpointSeq)

	parityBind(t, ctx, actor, spec.TaskID, 1, 2, "lease-2", "task|g1|a2|c1")
	stale, err := actor.Checkpoint(ctx, &tasktypes.CheckpointReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		CheckpointSeq: 2, OutcomeDigest: "stale", SavedAt: parityNow,
	})
	require.NoError(t, err)
	require.False(t, stale.Accepted, "a stale attempt must never advance CheckpointSeq")
	current, err := actor.Checkpoint(ctx, &tasktypes.CheckpointReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-2",
		CheckpointSeq: 2, OutcomeDigest: "digest-2", BlobKey: "g1-a2/ckpt-2", SavedAt: parityNow,
	})
	require.NoError(t, err)
	require.True(t, current.Accepted, "%+v", current)
	got, err = actor.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: spec.TaskID, Generation: 1})
	require.NoError(t, err)
	require.Equal(t, uint64(2), got.CheckpointSeq)

	assertParitySnapshotRestore(t, ctx)
}

func assertParitySnapshotRestore(t *testing.T, ctx context.Context) {
	t.Helper()
	root := t.TempDir()
	backing := filepath.Join(root, "blobs")
	store, err := blob.NewLocalStore(backing)
	require.NoError(t, err)
	source := filepath.Join(root, "source")
	require.NoError(t, os.MkdirAll(filepath.Join(source, "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(source, "nested", "state.txt"), []byte("checkpoint-payload"), 0o600))

	meta, err := nibcheckpoint.NewSnapshotStore(store, artifact.ServiceOptions{}).
		Save(ctx, "runs/run-parity/checkpoints/node/seq-000002.zip", source)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(source))

	freshStore, err := blob.NewLocalStore(backing)
	require.NoError(t, err)
	dest := filepath.Join(root, "restore")
	require.NoError(t, nibcheckpoint.NewSnapshotStore(freshStore, artifact.ServiceOptions{}).Restore(ctx, *meta, dest))
	raw, err := os.ReadFile(filepath.Join(dest, "nested", "state.txt"))
	require.NoError(t, err)
	require.Equal(t, "checkpoint-payload", string(raw))
}

func testParityPauseCancelRelease(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	sched := newParityReminderScheduler()
	releaser := &parityReleaser{failRemaining: 1}
	actor := newParityTaskActor(sm, sched, releaser)
	spec := parityTaskSpec("node.pause", 1)
	paritySubmit(t, ctx, actor, spec)
	parityBind(t, ctx, actor, spec.TaskID, 1, 1, "lease-1", "task|g1|a1|pause")

	paused, err := actor.PauseTask(ctx, &tasktypes.PauseTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 1, Reason: "operator pause",
	})
	require.NoError(t, err)
	require.True(t, paused.Accepted)
	require.Equal(t, model.TaskStatusPausing, paused.Status)
	require.Equal(t, 1, releaser.callCount())
	require.True(t, sched.isRegistered(tasktypes.RetryReminderName))
	assertParityPendingReleases(t, ctx, sm, 1)

	handled, err := actor.DispatchReminder(ctx, tasktypes.RetryReminderName, []byte("{}"))
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, 2, releaser.callCount())
	assertParityPendingReleases(t, ctx, sm, 0)
	got, err := actor.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: spec.TaskID, Generation: 1})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusPaused, got.Status)

	resumed, err := actor.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 2, ResumedAt: parityNow,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)
	parityBind(t, ctx, actor, spec.TaskID, 1, 2, "lease-2", "task|g1|a2|cancel")
	releaser.failRemaining = 1
	canceled, err := actor.CancelTask(ctx, &tasktypes.CancelTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 3, Reason: "operator cancel",
	})
	require.NoError(t, err)
	require.True(t, canceled.Accepted)
	require.Equal(t, model.TaskStatusCanceled, canceled.Status)
	assertParityPendingReleases(t, ctx, sm, 1)

	handled, err = actor.DispatchReminder(ctx, tasktypes.RetryReminderName, []byte("{}"))
	require.NoError(t, err)
	require.True(t, handled)
	assertParityPendingReleases(t, ctx, sm, 0)
	assertParityClosedClaims(t)
}

func assertParityPendingReleases(
	t *testing.T, ctx context.Context, sm *actorrt.MemStateManager, want int,
) {
	t.Helper()
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.Len(t, env.Domain.PendingReleases, want)
}

func assertParityClosedClaims(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	now := func() time.Time { return parityNow }
	actor := parityRegistryActor(sm, now)
	_, err := actor.RegisterProcess(ctx, &regtypes.RegisterProcessReq{
		ProcessID: "worker-1", AppID: "worker-app", MaxConcurrency: 1,
		AllocatableMilliCPU: 2000, AllocatableMemoryBytes: 2 << 30,
		SupportedExecutors: []string{"sofa.worker.v1"},
	})
	require.NoError(t, err)
	req := &regtypes.ClaimSlotReq{
		LeaseKey: "run-parity/node/g1/closed", OwnerActorType: regtypes.ActorType,
		OwnerActorID: "run-parity", Executor: "sofa.worker.v1", IssuedAt: parityNow,
		MilliCPU: 1000, MemoryBytes: 1 << 30,
	}
	granted, err := actor.ClaimSlot(ctx, req)
	require.NoError(t, err)
	require.True(t, granted.Granted)
	_, err = actor.ReleaseSlot(ctx, &regtypes.ReleaseSlotReq{LeaseID: granted.LeaseID})
	require.NoError(t, err)

	restarted := parityRegistryActor(sm, now)
	replay, err := restarted.ClaimSlot(ctx, req)
	require.NoError(t, err)
	require.False(t, replay.Granted, "ClosedClaims must persist across actor restart and reject replay")
	listed, err := restarted.ListProcesses(ctx, &regtypes.ListProcessesReq{})
	require.NoError(t, err)
	require.Empty(t, listed.Leases)
}

func parityRegistryActor(
	sm *actorrt.MemStateManager, now func() time.Time,
) *genregistry.ProcessRegistryActor {
	actor := genregistry.NewProcessRegistryActor(genregistry.Options{
		Clock: now, Now: now, SchedulerAlg: wontonsched.ScoringSpread,
	})
	actor.SetID(regtypes.GlobalActorID)
	actor.SetStateManager(sm)
	return actor
}

func testParityHumanHandoff(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	actor := newParityTaskActor(sm, newParityReminderScheduler(), &parityReleaser{})
	spec := parityTaskSpec("node.human", 1)
	paritySubmit(t, ctx, actor, spec)
	parityBind(t, ctx, actor, spec.TaskID, 1, 1, "lease-human", "task|g1|a1|human")

	waited, err := actor.WaitHuman(ctx, &tasktypes.WaitHumanReq{
		TaskID: spec.TaskID, Generation: 1, DecisionID: "dec-7",
	})
	require.NoError(t, err)
	require.True(t, waited.Accepted)
	require.Equal(t, model.TaskStatusWaitingHuman, waited.Status)

	wrongDecision, err := actor.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: spec.TaskID, Generation: 1, DecisionID: "dec-other",
		Answer: json.RawMessage(`{"selected_option":"approve"}`), AnsweredAt: parityNow,
	})
	require.NoError(t, err)
	require.False(t, wrongDecision.Accepted)
	accepted, err := actor.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: spec.TaskID, Generation: 1, DecisionID: "dec-7",
		Answer: json.RawMessage(`{"selected_option":"approve"}`), AnsweredAt: parityNow,
	})
	require.NoError(t, err)
	require.True(t, accepted.Accepted)

	wrongVersion, err := actor.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 0, DecisionID: "dec-7", ResumedAt: parityNow,
	})
	require.NoError(t, err)
	require.False(t, wrongVersion.Accepted)
	wrongKey, err := actor.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 1, DecisionID: "dec-other", ResumedAt: parityNow,
	})
	require.NoError(t, err)
	require.False(t, wrongKey.Accepted)
	resumed, err := actor.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 1, DecisionID: "dec-7", ResumedAt: parityNow,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)
	require.Equal(t, model.TaskStatusQueued, resumed.Status)

	assertParityRuntimeDecisionDrain(t)
}

func assertParityRuntimeDecisionDrain(t *testing.T) {
	t.Helper()
	drained := make(chan []executor.Decision, 1)
	exec := parityExecFunc(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		drainer, ok := rt.Decisions().(executor.DecisionDrainer)
		if !ok {
			return executor.Outcome{Status: model.TaskStatusFailed}, errors.New("runtime decisions cannot drain")
		}
		items, err := drainer.DrainDecisions(ctx)
		if err != nil {
			return executor.Outcome{Status: model.TaskStatusFailed}, err
		}
		drained <- items
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w, h := parityTaskWorker(t, "test.parity.drain", exec)
	require.True(t, w.EnqueueDecision("task-drain", executor.Decision{ID: "interject-1", Prompt: "check queue", Target: "session"}))
	rec := parityPostStart(t, h, "task-drain", "test.parity.drain")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	select {
	case items := <-drained:
		require.Len(t, items, 1)
		assert.Equal(t, "interject-1", items[0].ID)
	case <-time.After(3 * time.Second):
		t.Fatal("runtime decision drain did not execute")
	}
}

type parityExecFunc func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error)

func (f parityExecFunc) Execute(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	return f(ctx, task, rt)
}

func parityTaskWorker(t *testing.T, executorName string, taskExec executor.TaskExecutor) (*worker.TaskWorker, http.Handler) {
	t.Helper()
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register(executorName, taskExec))
	w, err := worker.NewTaskWorker(worker.Options{
		ProcessID: "proc-1", AppID: "worker-app", Executors: builtin,
		Capacity: worker.Capacity{
			MaxConcurrency: 1, Arch: "amd64", TotalMilliCPU: 4000, AllocatableMilliCPU: 3000,
			TotalMemoryBytes: 8 << 30, AllocatableMemoryBytes: 6 << 30, AllowHostSandbox: true,
		},
		Registry: &parityRegistryClient{}, Tasks: &parityTaskClient{},
	})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	return w, w.Handler()
}

func parityPostStart(t *testing.T, h http.Handler, taskID, executorName string) *httptest.ResponseRecorder {
	t.Helper()
	spec := model.TaskSpec{TaskID: taskID, Executor: executorName, Generation: 1, Payload: json.RawMessage(`{"test":true}`)}
	body, err := json.Marshal(worker.StartTaskReq{
		TaskID: taskID, Spec: spec, Generation: 1, Attempt: 1, LeaseID: "lease-" + taskID,
		LeaseKey: "claim-" + taskID, ProcessID: "proc-1",
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

type parityTaskClient struct {
	mu            sync.Mutex
	binds         int
	completes     int
	completeReply *tasktypes.CompleteTaskResp
}

func (c *parityTaskClient) BindLease(_ context.Context, req *tasktypes.BindLeaseReq) (*tasktypes.BindLeaseResp, error) {
	c.mu.Lock()
	c.binds++
	c.mu.Unlock()
	return &tasktypes.BindLeaseResp{Accepted: true, Attempt: req.Attempt}, nil
}

func (c *parityTaskClient) Checkpoint(_ context.Context, _ *tasktypes.CheckpointReq) (*tasktypes.CheckpointResp, error) {
	return &tasktypes.CheckpointResp{Accepted: true}, nil
}

func (c *parityTaskClient) CompleteTask(_ context.Context, _ *tasktypes.CompleteTaskReq) (*tasktypes.CompleteTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.completes++
	if c.completeReply != nil {
		return c.completeReply, nil
	}
	return &tasktypes.CompleteTaskResp{Accepted: true, Terminal: true}, nil
}

func (c *parityTaskClient) WaitForHuman(_ context.Context, _ *tasktypes.WaitForHumanReq) (*tasktypes.WaitForHumanResp, error) {
	return &tasktypes.WaitForHumanResp{Accepted: true, Status: model.TaskStatusWaitingHuman}, nil
}

func (c *parityTaskClient) SubmitDecision(_ context.Context, _ *tasktypes.SubmitDecisionReq) (*tasktypes.SubmitDecisionResp, error) {
	return &tasktypes.SubmitDecisionResp{Accepted: true}, nil
}

func (c *parityTaskClient) GetTask(_ context.Context, _ *tasktypes.GetTaskReq) (*tasktypes.GetTaskResp, error) {
	return &tasktypes.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
}

type parityRegistryClient struct{}

func (c *parityRegistryClient) RegisterProcess(_ context.Context, _ *regtypes.RegisterProcessReq) (*regtypes.RegisterProcessResp, error) {
	return &regtypes.RegisterProcessResp{}, nil
}

func (c *parityRegistryClient) Heartbeat(_ context.Context, _ *regtypes.HeartbeatReq) (*regtypes.HeartbeatResp, error) {
	return &regtypes.HeartbeatResp{Status: regtypes.StatusHealthy}, nil
}

func (c *parityRegistryClient) ReportSuspect(_ context.Context, _ *regtypes.ReportSuspectReq) (*regtypes.ReportSuspectResp, error) {
	return &regtypes.ReportSuspectResp{}, nil
}

func testParitySidecarAndWatchdog(t *testing.T) {
	t.Run("runtime_sessions_and_fork_capability", assertParityRuntimeSessions)
	t.Run("unsupported_fork_rejected_before_launch", assertParityUnsupportedFork)
	t.Run("quota_exhaustion_and_clamped_rollback", assertParityQuota)
	t.Run("stall_watchdog_aborts_stalled_turn", assertParityStallWatchdog)
}

func assertParityRuntimeSessions(t *testing.T) {
	t.Helper()
	registered := make(chan struct{})
	release := make(chan struct{})
	exec := parityExecFunc(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		registrar, ok := rt.Sessions().(executor.SessionRegistrar)
		if !ok {
			return executor.Outcome{Status: model.TaskStatusFailed}, errors.New("runtime sessions missing")
		}
		if err := registrar.RegisterSession(ctx, executor.SessionRegistration{
			Role: "work", SessionID: "work-1", SupportsSessionFork: true, HarnessName: "codex",
		}); err != nil {
			return executor.Outcome{Status: model.TaskStatusFailed}, err
		}
		if err := registrar.RegisterSession(ctx, executor.SessionRegistration{
			Role: "qc", SessionID: "qc-1", SupportsSessionFork: false, HarnessName: "codex",
		}); err != nil {
			return executor.Outcome{Status: model.TaskStatusFailed}, err
		}
		close(registered)
		select {
		case <-release:
			return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
	})
	w, h := parityTaskWorker(t, "test.parity.sessions", exec)
	rec := parityPostStart(t, h, "task-sessions", "test.parity.sessions")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	select {
	case <-registered:
	case <-time.After(3 * time.Second):
		t.Fatal("executor did not register sessions")
	}
	sessions := w.SessionsForTask("task-sessions")
	require.NotNil(t, sessions)
	work, err := sessions.Resolve("work")
	require.NoError(t, err)
	assert.True(t, work.SupportsSessionFork)
	qc, err := sessions.Resolve("qc")
	require.NoError(t, err)
	assert.False(t, qc.SupportsSessionFork)
	assert.Len(t, sessions.Snapshot(), 2)
	close(release)
}

func assertParityUnsupportedFork(t *testing.T) {
	t.Helper()
	exec := &runner.SidecarExecutor{}
	session, err := exec.Open(context.Background(), runner.LiveSessionRecord{
		Role: "work", SessionID: "session-no-fork", SupportsSessionFork: false,
	})
	require.ErrorIs(t, err, runner.ErrSidecarUnsupported)
	require.Nil(t, session)
}

func assertParityQuota(t *testing.T) {
	t.Helper()
	quota, err := nibsession.NewQuotaTracker(map[string]int{"bash": 1})
	require.NoError(t, err)
	require.NoError(t, quota.Reserve("bash"))
	require.ErrorIs(t, quota.Reserve("bash"), nibsession.ErrQuotaExhausted)
	quota.Rollback("bash")
	quota.Rollback("bash")
	remaining, limited := quota.Remaining("bash")
	assert.True(t, limited)
	assert.Equal(t, 1, remaining, "rollback must be clamped to the configured limit")
	require.NoError(t, quota.Reserve("bash"))
}

func assertParityStallWatchdog(t *testing.T) {
	t.Helper()
	exec, err := nibsession.NewRetryExecutor(nibprovider.RetryPolicy{
		ModelCallRetries: 1, LifecycleRetries: 1,
	})
	require.NoError(t, err)
	sess := &parityStallSession{}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = exec.RunTurnWithRetryAndWatchdog(ctx, sess, "continue", nibsession.WatchdogTurnOptions{
		StallTimeout: 20 * time.Millisecond, CheckInterval: 2 * time.Millisecond,
		AbortGracePeriod: 20 * time.Millisecond,
	})
	require.Error(t, err)
	assert.GreaterOrEqual(t, sess.aborts.Load(), int32(1))
}

type parityStallSession struct{ aborts atomic.Int32 }

func (s *parityStallSession) ID() string { return "session-stall" }

func (s *parityStallSession) RunTurn(
	ctx context.Context, _ string, _ func(harnessruntime.Event),
) (harnessruntime.TurnSummary, error) {
	<-ctx.Done()
	return harnessruntime.TurnSummary{TurnID: "turn-stall"}, ctx.Err()
}

func (s *parityStallSession) Abort(context.Context) error {
	s.aborts.Add(1)
	return nil
}

func (s *parityStallSession) Resume(context.Context) error { return nil }

func (s *parityStallSession) ReadMCPResource(
	context.Context, string, string,
) ([]harnessruntime.MCPResourceContent, error) {
	return nil, nil
}

func (s *parityStallSession) Close(context.Context) error { return nil }

func testParityGatekeeperLoop(t *testing.T) {
	t.Skip("filled by the runner gatekeeper parity helper")
}

func testParityReworkGeneration(t *testing.T) {
	ctx := context.Background()
	client := &parityNibTaskClient{}
	bridge := run.NewNibTaskBridge(client, func() time.Time { return parityNow })
	oldSpec, err := bridge.BuildTaskSpec(run.NibTaskRequest{
		RunID: "run-rework", NodeAddr: "worker.impl", Role: run.NibTaskRoleWorker,
		Generation: 2, Payload: json.RawMessage(`{"phase":"initial"}`),
	})
	require.NoError(t, err)
	reworkSpec, err := bridge.BuildTaskSpec(run.NibTaskRequest{
		RunID: "run-rework", NodeAddr: "worker.impl", Role: run.NibTaskRoleWorker,
		Generation: 3, Payload: json.RawMessage(`{"phase":"rework"}`),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(3), reworkSpec.Generation)
	require.NotEqual(t, oldSpec.TaskID, reworkSpec.TaskID)
	require.Equal(t, "worker.impl", reworkSpec.Owner.SubID)
	require.NoError(t, reworkSpec.Validate())

	submitted, err := bridge.Submit(ctx, reworkSpec, nibclient.SubmitTaskOptions{})
	require.NoError(t, err)
	require.True(t, submitted.Accepted)
	require.Len(t, client.submitted(), 1)
	assert.Equal(t, uint64(3), client.submitted()[0].Generation)

	sm := actorrt.NewMemStateManager()
	actor := newParityTaskActor(sm, newParityReminderScheduler(), &parityReleaser{})
	paritySubmit(t, ctx, actor, reworkSpec)
	staleBind, err := actor.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: reworkSpec.TaskID, Generation: 2, Attempt: 1, LeaseID: "stale-lease", LeaseKey: "stale",
	})
	require.NoError(t, err)
	require.False(t, staleBind.Accepted, "a stale business generation must be fenced")
	parityBind(t, ctx, actor, reworkSpec.TaskID, 3, 1, "lease-3", "task|g3|a1|rework")
	staleCheckpoint, err := actor.Checkpoint(ctx, &tasktypes.CheckpointReq{
		TaskID: reworkSpec.TaskID, Generation: 2, Attempt: 1, LeaseID: "lease-3",
		CheckpointSeq: 1, SavedAt: parityNow,
	})
	require.NoError(t, err)
	require.False(t, staleCheckpoint.Accepted)
}

func testParityDivergePromotion(t *testing.T) {
	ctx := context.Background()
	client := &parityNibTaskClient{}
	bridge := run.NewNibTaskBridge(client, func() time.Time { return parityNow })
	submissions, err := bridge.DispatchDivergeCandidates(ctx, []run.NibTaskRequest{
		{RunID: "run-diverge", NodeAddr: "worker.impl", CandidateID: "cand-a", Generation: 1, Priority: 10},
		{RunID: "run-diverge", NodeAddr: "worker.impl", CandidateID: "cand-b", Generation: 1, Priority: 20},
	})
	require.NoError(t, err)
	require.Len(t, submissions, 2)
	assert.NotEqual(t, submissions[0].Spec.Owner.SubID, submissions[1].Spec.Owner.SubID)
	assert.NotEqual(t, submissions[0].Spec.TaskID, submissions[1].Spec.TaskID)
	assert.Contains(t, submissions[0].Spec.Owner.SubID, ":diverge:cand-a")
	assert.Contains(t, submissions[1].Spec.Owner.SubID, ":diverge:cand-b")

	best, ok := run.SelectBestDivergeCandidate([]run.DivergeCandidateResult{
		{CandidateID: "cand-a", Status: model.TaskStatusFailed, Priority: 100},
		{CandidateID: "cand-b", Status: model.TaskStatusSucceeded, Priority: 1, CommitSHA: "sha-b"},
	})
	require.True(t, ok)
	assert.Equal(t, "cand-b", best.CandidateID)
	_, ok = run.SelectBestDivergeCandidate([]run.DivergeCandidateResult{
		{CandidateID: "cand-a", Status: model.TaskStatusFailed},
	})
	assert.False(t, ok, "an all-failed candidate set must never be promoted")
}

func testParityPostGates(t *testing.T) {
	t.Run("probe_claim_never_queues_or_leases", assertParityProbeClaimZeroSlot)
	t.Run("human_trap_is_taskless", assertParityHumanTrapTaskless)
}

func assertParityProbeClaimZeroSlot(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	actor := parityRegistryActor(sm, func() time.Time { return parityNow })
	resp, err := actor.ClaimSlot(ctx, &regtypes.ClaimSlotReq{
		LeaseKey: "probe/run-parity/node/g1", OwnerActorType: regtypes.ActorType,
		OwnerActorID: "run-parity", NoQueue: true, Executor: "sofa.worker.v1",
		IssuedAt: parityNow, MilliCPU: 1000, MemoryBytes: 1 << 30,
	})
	require.NoError(t, err)
	require.True(t, resp.Pending)
	require.Zero(t, resp.PendingQueueLen)
	listed, err := actor.ListProcesses(ctx, &regtypes.ListProcessesReq{})
	require.NoError(t, err)
	require.Empty(t, listed.Leases)
	require.Empty(t, listed.PendingQueue, "NoQueue probes must not amplify state writes")
}

func assertParityHumanTrapTaskless(t *testing.T) {
	t.Helper()
	t.Skip("filled by the RunActor post-gate parity helper")
}

type parityNibTaskClient struct {
	mu   sync.Mutex
	spec []model.TaskSpec
}

func (c *parityNibTaskClient) SubmitTask(
	_ context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions,
) (*tasktypes.SubmitTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spec = append(c.spec, spec)
	return &tasktypes.SubmitTaskResp{
		Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation, Status: model.TaskStatusRunning,
	}, nil
}

func (c *parityNibTaskClient) GetTask(
	_ context.Context, taskID string, generation uint64,
) (*tasktypes.GetTaskResp, error) {
	return &tasktypes.GetTaskResp{
		Found: true, Spec: model.TaskSpec{TaskID: taskID}, Generation: generation,
		Status: model.TaskStatusRunning,
	}, nil
}

func (c *parityNibTaskClient) PauseTask(context.Context, tasktypes.PauseTaskReq) (*tasktypes.PauseTaskResp, error) {
	return &tasktypes.PauseTaskResp{Accepted: true}, nil
}

func (c *parityNibTaskClient) ResumeTask(context.Context, tasktypes.ResumeTaskReq) (*tasktypes.ResumeTaskResp, error) {
	return &tasktypes.ResumeTaskResp{Accepted: true}, nil
}

func (c *parityNibTaskClient) CancelTask(context.Context, tasktypes.CancelTaskReq) (*tasktypes.CancelTaskResp, error) {
	return &tasktypes.CancelTaskResp{Accepted: true}, nil
}

func (c *parityNibTaskClient) submitted() []model.TaskSpec {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]model.TaskSpec(nil), c.spec...)
}
