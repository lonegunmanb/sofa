package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	appcfg "github.com/lonegunmanb/sofa/internal/config"
	gitpkg "github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	sofases "github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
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
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

var parityNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

const parityHumanTrapPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

trap "human" "review" {
  prompt  = "Ship this slice?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.human.review]
}
`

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
	started := make(chan struct{})
	release := make(chan struct{})
	drained := make(chan []executor.Decision, 1)
	exec := parityExecFunc(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(started)
		<-release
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
	body, err := json.Marshal(worker.StartTaskReq{
		TaskID: "task-drain", Generation: 1, Attempt: 1,
		LeaseID: "lease-task-drain", LeaseKey: "claim-task-drain", ProcessID: "proc-1",
		Spec: model.TaskSpec{
			TaskID: "task-drain", Executor: "test.parity.drain", Generation: 1,
			Payload: json.RawMessage(`{"test":true}`),
		},
	})
	require.NoError(t, err)
	recCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(body)))
		recCh <- rec
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("executor did not start")
	}
	require.True(t, w.EnqueueDecision("task-drain", executor.Decision{ID: "interject-1", Prompt: "check queue", Target: "session"}))
	close(release)
	select {
	case items := <-drained:
		require.Len(t, items, 1)
		assert.Equal(t, "interject-1", items[0].ID)
	case <-time.After(3 * time.Second):
		t.Fatal("runtime decision drain did not execute")
	}
	rec := <-recCh
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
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
	ctx := context.Background()
	launcher := &parityGatekeeperLauncher{}
	engine := &parityGatekeeperEngine{
		failures: []*sandboxruntime.GatekeeperFailure{{
			Name: "unit", Command: []string{"go", "test", "./..."},
			ExitCode: 1, ExpectedExitCode: 0, Stderr: "FAIL: TestFeature",
		}, nil},
	}
	events := &parityEventSink{}
	exec := &runner.SofaWorkerExecutor{
		GitAdapter:      &parityHostGitAdapter{},
		SandboxEngine:   engine,
		SessionLauncher: launcher,
		BlobStore:       mustParityBlobStore(t),
	}
	rt := &parityRunnerRuntime{
		sessions:    runner.NewLiveSessionRegistry(),
		checkpoints: &parityCheckpointStore{},
		events:      events,
		decisions:   parityDecisionClient{},
	}
	outcome, err := exec.Execute(ctx, parityGatekeeperTask(t), rt)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.NoError(t, executor.ValidateOutcome(outcome))
	require.Len(t, launcher.prompts, 2, "the gatekeeper loop must stay inside one attempt with two work sessions")
	assert.Contains(t, launcher.prompts[1], "TestFeature", "the rework prompt must carry the gatekeeper failure")
	require.Equal(t, 2, engine.gatekeeperCalls())
	assertParitySingleOutcomeIdentity(t, events.snapshot(), "task-gatekeeper")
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
	require.False(t, resp.Granted)
	require.False(t, resp.Pending, "a NoQueue probe must never report a pending queue entry: %+v", resp)
	require.Zero(t, resp.PendingQueueLen)
	require.Contains(t, resp.Reason, "no_queue")
	listed, err := actor.ListProcesses(ctx, &regtypes.ListProcessesReq{})
	require.NoError(t, err)
	require.Empty(t, listed.Leases)
	require.Empty(t, listed.PendingQueue, "NoQueue probes must not amplify state writes")
}

func assertParityHumanTrapTaskless(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	const runID = "run-human-trap"
	store := mustParityBlobStore(t)
	taskClient := &parityNibTaskClient{}
	decisions := newParityNibDecisionCenter()
	meta := mustParityPlanArchive(t, ctx, store, runID, parityHumanTrapPlan)
	runActor := run.NewRunActor(run.RunOptions{
		BlobStore:       store,
		BundleCacheRoot: filepath.Join(t.TempDir(), "bundles"),
		GitAdapter:      &parityHostGitAdapter{},
		NibClient:       taskClient,
		DecisionClient:  decisions,
		Clock:           func() time.Time { return parityNow },
		Hooks:           sofahooks.SofaRunHooks{},
	})
	runActor.SetID(runID)
	runActor.SetStateManager(actorrt.NewMemStateManager())

	started, err := runActor.StartRun(ctx, &run.StartRunReq{
		RunID: runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
	})
	require.NoError(t, err)
	require.True(t, started.Accepted)

	submitted := taskClient.submitted()
	require.Len(t, submitted, 1, "only the real worker node may create a Task")
	workerSpec := submitted[0]
	assert.NotEmpty(t, workerSpec.TaskID)
	assert.Equal(t, "worker.w1", workerSpec.Owner.SubID)
	taskClient.complete(workerSpec.TaskID, workerSpec.Generation)
	parityDriveHumanTrap(t, ctx, runActor, decisions)
	require.Equal(t, 1, taskClient.ackCount())

	cardID := assertParityTasklessHumanCard(t, ctx, runActor, runID, decisions)
	_, err = runActor.Reconcile(ctx, &run.ReconcileReq{Reason: "parity_replay"})
	require.NoError(t, err)
	assertParityHumanTrapReplay(t, ctx, runActor, taskClient, decisions, cardID)
}

func mustParityPlanArchive(
	t *testing.T, ctx context.Context, store blob.Store, runID, hcl string,
) blob.ObjectMeta {
	t.Helper()
	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "main.sofa.hcl"), []byte(hcl), 0o600))
	loaded, diags, err := appcfg.LoadDirectoryContext(ctx, configDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context: ctx, Directory: configDir, BundlePath: "config",
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())
	planned, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	archivePath := filepath.Join(t.TempDir(), "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{ConfigDir: configDir}))
	archive, err := os.Open(archivePath)
	require.NoError(t, err)
	defer func() { _ = archive.Close() }()
	meta, err := store.Put(ctx, fmt.Sprintf("runs/%s/plan/plan.sofaplan", runID), archive, "")
	require.NoError(t, err)
	return meta
}

func parityDriveHumanTrap(
	t *testing.T, ctx context.Context, runActor *run.RunActor, decisions *parityNibDecisionCenter,
) {
	t.Helper()
	for range 25 {
		_, err := runActor.Reconcile(ctx, &run.ReconcileReq{Reason: "parity_terminal"})
		require.NoError(t, err)
		if decisions.count() > 0 {
			return
		}
	}
	state, err := runActor.GetRunState(ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	t.Fatalf("taskless human trap card was not created after terminal adoption: %+v", state)
}

func assertParityTasklessHumanCard(
	t *testing.T, ctx context.Context, runActor *run.RunActor, runID string,
	decisions *parityNibDecisionCenter,
) string {
	t.Helper()
	require.Equal(t, 1, decisions.count(), "human trap must create exactly one Decision Center record")
	creates := decisions.createRequests()
	require.NotEmpty(t, creates)
	req := creates[0]
	assert.Empty(t, req.TaskID, "human trap must never create an empty or linked Task")
	assert.Equal(t, "sofa", req.OwnerRef.Namespace)
	assert.Equal(t, "sofa.node", req.OwnerRef.Kind)
	assert.Equal(t, runID, req.OwnerRef.ID)
	assert.Equal(t, "worker.w1", req.OwnerRef.SubID)
	assert.True(t, strings.HasPrefix(req.OwnerRef.CorrelationID, "trap-human:0:"))
	assert.Equal(t, "Ship this slice?", req.Prompt)
	cardID := parityNodeTrapCardID(t, mustParityRunState(t, ctx, runActor), "worker.w1")
	require.NotEmpty(t, cardID)
	assert.Equal(t, cardID, req.ID)
	return cardID
}

func assertParityHumanTrapReplay(
	t *testing.T, ctx context.Context, runActor *run.RunActor, taskClient *parityNibTaskClient,
	decisions *parityNibDecisionCenter, cardID string,
) {
	t.Helper()
	assert.Equal(t, 1, decisions.count(), "replaying Reconcile must not duplicate the Decision Center card")
	submitted := taskClient.submitted()
	assert.Len(t, submitted, 1, "the taskless human trap must not create another Task")
	for _, spec := range submitted {
		assert.NotEmpty(t, spec.TaskID)
		assert.Equal(t, "worker.w1", spec.Owner.SubID)
	}
	for _, req := range decisions.createRequests() {
		assert.Empty(t, req.TaskID, "every trap replay must remain taskless")
		assert.Equal(t, cardID, req.ID, "replaying a parked trap must reuse the same card id")
	}
	assert.Equal(t, cardID, parityNodeTrapCardID(t, mustParityRunState(t, ctx, runActor), "worker.w1"))
}

func mustParityRunState(
	t *testing.T, ctx context.Context, runActor *run.RunActor,
) *run.GetRunStateResp {
	t.Helper()
	state, err := runActor.GetRunState(ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	return state
}

func parityNodeTrapCardID(t *testing.T, state *run.GetRunStateResp, canon string) string {
	t.Helper()
	for _, node := range state.Nodes {
		if node.CanonicalAddress == canon && len(node.AfterSteps) > 0 {
			return strings.TrimSpace(node.AfterSteps[0].TrapCardID)
		}
	}
	t.Fatalf("node %s has no parked trap step in %+v", canon, state.Nodes)
	return ""
}

type parityNibTaskClient struct {
	mu       sync.Mutex
	spec     []model.TaskSpec
	terminal map[string]tasktypes.TerminalReceipt
	acked    map[string]uint64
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
	c.mu.Lock()
	defer c.mu.Unlock()
	resp := &tasktypes.GetTaskResp{
		Found: true, Spec: model.TaskSpec{TaskID: taskID}, Generation: generation,
		Status: model.TaskStatusRunning,
	}
	if receipt, ok := c.terminal[taskID]; ok {
		stored := receipt
		resp.Status = stored.Status
		resp.Terminal = &stored
	}
	return resp, nil
}

func (c *parityNibTaskClient) AckTaskTerminal(
	_ context.Context, req tasktypes.AckTaskTerminalReq,
) (*tasktypes.AckTaskTerminalResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.acked == nil {
		c.acked = make(map[string]uint64)
	}
	c.acked[req.TaskID] = req.Generation
	return &tasktypes.AckTaskTerminalResp{Accepted: true}, nil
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

func (c *parityNibTaskClient) complete(taskID string, generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.terminal == nil {
		c.terminal = make(map[string]tasktypes.TerminalReceipt)
	}
	c.terminal[taskID] = tasktypes.TerminalReceipt{
		TaskID: taskID, Generation: generation, Status: model.TaskStatusSucceeded, FinishedAt: parityNow,
	}
}

func (c *parityNibTaskClient) ackCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.acked)
}

type parityNibDecisionCenter struct {
	mu        sync.Mutex
	decisions map[string]nibclient.Decision
	creates   []nibclient.CreateDecisionRequest
}

func newParityNibDecisionCenter() *parityNibDecisionCenter {
	return &parityNibDecisionCenter{decisions: make(map[string]nibclient.Decision)}
}

func (d *parityNibDecisionCenter) CreateDecision(
	_ context.Context, req nibclient.CreateDecisionRequest,
) (*nibclient.Decision, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.creates = append(d.creates, req)
	if existing, ok := d.decisions[req.ID]; ok {
		return &existing, &nibclient.APIError{
			StatusCode: http.StatusConflict, Code: "DECISION_ALREADY_EXISTS",
		}
	}
	decision := nibclient.Decision{
		ID: req.ID, OwnerRef: req.OwnerRef, TaskID: req.TaskID, Status: "pending",
		Prompt: req.Prompt, CreatedAt: parityNow,
	}
	d.decisions[req.ID] = decision
	return &decision, nil
}

func (d *parityNibDecisionCenter) ListDecisions(
	_ context.Context, filters ...nibclient.DecisionFilter,
) (*nibclient.ListDecisionsResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var filter nibclient.DecisionFilter
	if len(filters) > 0 {
		filter = filters[0]
	}
	out := make([]nibclient.Decision, 0, len(d.decisions))
	for _, decision := range d.decisions {
		if parityDecisionMatches(decision, filter) {
			out = append(out, decision)
		}
	}
	return &nibclient.ListDecisionsResponse{Decisions: out}, nil
}

func parityDecisionMatches(decision nibclient.Decision, filter nibclient.DecisionFilter) bool {
	owner := decision.OwnerRef
	return (filter.OwnerNamespace == "" || owner.Namespace == filter.OwnerNamespace) &&
		(filter.OwnerKind == "" || owner.Kind == filter.OwnerKind) &&
		(filter.OwnerID == "" || owner.ID == filter.OwnerID) &&
		(filter.OwnerSubID == "" || owner.SubID == filter.OwnerSubID) &&
		(filter.TaskID == "" || decision.TaskID == filter.TaskID) &&
		(filter.Status == "" || decision.Status == filter.Status)
}

func (d *parityNibDecisionCenter) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.decisions)
}

func (d *parityNibDecisionCenter) createRequests() []nibclient.CreateDecisionRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]nibclient.CreateDecisionRequest(nil), d.creates...)
}

const (
	parityBaseSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	parityNextSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func parityBlockRef(kind, name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal(kind + "." + name),
		"kind":    cty.StringVal(kind),
		"name":    cty.StringVal(name),
	})
}

func mustParityBlobStore(t *testing.T) blob.Store {
	t.Helper()
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	return store
}

func parityGatekeeperTask(t *testing.T) executor.AssignedTask {
	t.Helper()
	req := runner.NodeExecutionRequest{
		RunID: "run-gatekeeper", NodeAddr: "worker.gatekeeper", Epoch: 1,
		RepoURL: "https://github.com/acme/repo.git", BasedSource: "main", BaseSHA: parityBaseSHA,
		TempRoot: t.TempDir(),
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.work": {Runtime: sandboxspec.HostRuntime},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{
			"harness.copilot": {Name: "copilot"},
		},
		Worker: workerspec.Config{
			Sandbox:      parityBlockRef("sandbox", "work"),
			Harness:      parityBlockRef("harness", "copilot"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       cty.StringVal("build the feature"),
			QC: &workerspec.QCConfig{
				Gatekeepers: []workerspec.GatekeeperConfig{{
					Name: "unit", Command: []string{"go", "test", "./..."},
					WorkingDir: ".", Timeout: "1m", ExpectExitCode: 0,
				}},
			},
		},
	}
	task := executor.AssignedTask{
		TaskID: "task-gatekeeper", Generation: 1, Attempt: 1, LeaseID: "lease-gk",
		Spec: model.TaskSpec{
			TaskID: "task-gatekeeper", Executor: runner.SofaWorkerExecutorName, Generation: 1,
		},
	}
	payload := runner.NewSofaWorkerTaskPayload(task, req)
	raw, err := runner.EncodeSofaWorkerTaskPayload(payload)
	require.NoError(t, err)
	task.Spec.Payload = raw
	return task
}

func assertParitySingleOutcomeIdentity(t *testing.T, events []executor.Event, taskID string) {
	t.Helper()
	var outcomes []map[string]any
	for _, event := range events {
		if event.Type != "sofa.worker.outcome" {
			continue
		}
		var payload map[string]any
		require.NoError(t, json.Unmarshal(event.Payload, &payload))
		outcomes = append(outcomes, payload)
	}
	require.Len(t, outcomes, 1)
	assert.Equal(t, taskID, outcomes[0]["task_id"], "gatekeeper rework must keep the same task identity")
	assert.EqualValues(t, 1, outcomes[0]["generation"])
	assert.EqualValues(t, 1, outcomes[0]["attempt"])
}

type parityHostGitAdapter struct{}

func (parityHostGitAdapter) ResolveBranchSHA(context.Context, string, string, gitpkg.AuthConfig) (string, error) {
	return parityBaseSHA, nil
}

func (parityHostGitAdapter) PrepareWorkspace(_ context.Context, _, _, _, destDir string, _ gitpkg.AuthConfig) error {
	return os.MkdirAll(destDir, 0o755)
}

func (parityHostGitAdapter) HeadSHA(context.Context, string) (string, error) {
	return parityBaseSHA, nil
}

func (parityHostGitAdapter) StatusPaths(context.Context, string) ([]gitpkg.ChangedPath, error) {
	return nil, nil
}

func (parityHostGitAdapter) RevertPaths(context.Context, string, []string) error { return nil }

func (parityHostGitAdapter) CommitAllAndPush(context.Context, string, string, string, string, gitpkg.AuthConfig) (string, bool, error) {
	return parityNextSHA, true, nil
}

func (parityHostGitAdapter) PushCommit(context.Context, string, string, string, string, string, gitpkg.AuthConfig) error {
	return nil
}

func (parityHostGitAdapter) BranchContainsSHA(context.Context, string, string, string, gitpkg.AuthConfig) (string, bool, error) {
	return parityNextSHA, true, nil
}

func (parityHostGitAdapter) SquashCommitsSinceBase(context.Context, string, string, string, string) (string, bool, error) {
	return parityNextSHA, true, nil
}

func (parityHostGitAdapter) DeleteRemoteBranch(context.Context, string, string, gitpkg.AuthConfig) error {
	return nil
}

func (parityHostGitAdapter) AnchorBranchAtCommit(context.Context, string, string, string, string, gitpkg.AuthConfig) error {
	return nil
}

func (parityHostGitAdapter) RebaseCandidate(context.Context, string, string, string, string, gitpkg.AuthConfig) (gitpkg.RebaseOutcome, error) {
	return gitpkg.RebaseOutcome{}, nil
}

func (parityHostGitAdapter) IntegrateCandidate(context.Context, string, string, string, string, gitpkg.MergeStrategy, string, gitpkg.AuthConfig) (gitpkg.RebaseOutcome, error) {
	return gitpkg.RebaseOutcome{}, nil
}

func (parityHostGitAdapter) EnsureSofaExclude(context.Context, string) error { return nil }
func (parityHostGitAdapter) CloneShallowSnapshot(context.Context, string, string) error {
	return nil
}
func (parityHostGitAdapter) SyncWorktreeChanges(context.Context, string, string) error { return nil }

type parityGatekeeperEngine struct {
	mu       sync.Mutex
	failures []*sandboxruntime.GatekeeperFailure
	calls    int
}

func (e *parityGatekeeperEngine) DetectPlatform(context.Context) (sandboxruntime.Platform, error) {
	return sandboxruntime.Platform{OS: "linux", Arch: "amd64"}, nil
}

func (e *parityGatekeeperEngine) Exec(context.Context, string, string, []string, map[string]string, io.Reader) (sandboxruntime.ExecResult, error) {
	return sandboxruntime.ExecResult{}, nil
}

func (e *parityGatekeeperEngine) RunGatekeepers(_ context.Context, _ sandboxruntime.GatekeeperRunSpec, _ []workerspec.GatekeeperConfig) (*sandboxruntime.GatekeeperFailure, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	if len(e.failures) == 0 {
		return nil, nil
	}
	failure := e.failures[0]
	e.failures = e.failures[1:]
	return failure, nil
}

func (e *parityGatekeeperEngine) StartNodeContainer(context.Context, sandboxruntime.NodeContainerSpec) (sandboxruntime.NodeContainerHandle, error) {
	return sandboxruntime.NodeContainerHandle{}, nil
}

func (e *parityGatekeeperEngine) ReapProcesses(context.Context, string) error { return nil }
func (e *parityGatekeeperEngine) StopNodeContainer(context.Context, string) error {
	return nil
}

func (e *parityGatekeeperEngine) gatekeeperCalls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

type parityRunnerRuntime struct {
	sessions    executor.SessionManager
	checkpoints executor.CheckpointStore
	events      executor.EventSink
	decisions   executor.DecisionClient
}

func (r *parityRunnerRuntime) Sandboxes() executor.SandboxManager { return nil }
func (r *parityRunnerRuntime) LLMProxy() executor.LLMProxyManager { return nil }
func (r *parityRunnerRuntime) Sessions() executor.SessionManager  { return r.sessions }
func (r *parityRunnerRuntime) Artifacts() executor.ArtifactStore  { return nil }
func (r *parityRunnerRuntime) Checkpoints() executor.CheckpointStore {
	return r.checkpoints
}
func (r *parityRunnerRuntime) Events() executor.EventSink         { return r.events }
func (r *parityRunnerRuntime) Decisions() executor.DecisionClient { return r.decisions }
func (r *parityRunnerRuntime) PauseRequested() <-chan struct{}    { return nil }

type parityCheckpointStore struct {
	mu    sync.Mutex
	items []executor.Checkpoint
}

func (s *parityCheckpointStore) Save(_ context.Context, item executor.Checkpoint) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append(s.items, item)
	return uint64(len(s.items)), nil
}

type parityEventSink struct {
	mu     sync.Mutex
	events []executor.Event
}

func (s *parityEventSink) Emit(_ context.Context, event executor.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := event
	stored.Payload = append([]byte(nil), event.Payload...)
	s.events = append(s.events, stored)
	return nil
}

func (s *parityEventSink) snapshot() []executor.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]executor.Event(nil), s.events...)
}

type parityDecisionClient struct{}

func (parityDecisionClient) Answer(context.Context, executor.Decision) error { return nil }

type parityGatekeeperLauncher struct {
	mu      sync.Mutex
	prompts []string
	round   int
}

func (l *parityGatekeeperLauncher) Launch(_ context.Context, req runner.SessionLaunchRequest) (runner.SessionHandle, error) {
	l.mu.Lock()
	round := l.round
	l.round++
	l.mu.Unlock()
	return &parityGatekeeperHandle{
		opener:      &parityGatekeeperOpener{round: round, launcher: l},
		containerID: req.Phase + "-ctr",
	}, nil
}

type parityGatekeeperHandle struct {
	opener      harnessruntime.Opener
	containerID string
}

func (h *parityGatekeeperHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *parityGatekeeperHandle) ContainerID() string           { return h.containerID }
func (h *parityGatekeeperHandle) Close() error                  { return nil }

type parityGatekeeperOpener struct {
	round    int
	launcher *parityGatekeeperLauncher
}

func (o *parityGatekeeperOpener) Capabilities(context.Context) (harnessruntime.Capabilities, error) {
	return harnessruntime.Capabilities{HarnessName: "mock", SupportsSessionResume: true}, nil
}

func (o *parityGatekeeperOpener) Open(_ context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	return &parityGatekeeperSession{cfg: cfg, round: o.round, launcher: o.launcher}, nil
}

type parityGatekeeperSession struct {
	cfg      harnessruntime.SessionConfig
	round    int
	launcher *parityGatekeeperLauncher
}

func (s *parityGatekeeperSession) ID() string { return "work-gk" }

func (s *parityGatekeeperSession) RunTurn(
	_ context.Context, prompt string, _ func(harnessruntime.Event),
) (harnessruntime.TurnSummary, error) {
	s.launcher.mu.Lock()
	s.launcher.prompts = append(s.launcher.prompts, prompt)
	s.launcher.mu.Unlock()
	summary := "initial"
	if s.round > 0 {
		summary = "fixed"
	}
	if err := invokeParitySessionTool(s.cfg, sofases.ToolSofaCompleteWork, map[string]any{"summary": summary}); err != nil {
		return harnessruntime.TurnSummary{}, err
	}
	return harnessruntime.TurnSummary{FinalContent: "done"}, nil
}

func (s *parityGatekeeperSession) Abort(context.Context) error  { return nil }
func (s *parityGatekeeperSession) Resume(context.Context) error { return nil }
func (s *parityGatekeeperSession) ReadMCPResource(
	context.Context, string, string,
) ([]harnessruntime.MCPResourceContent, error) {
	return nil, nil
}
func (s *parityGatekeeperSession) Close(context.Context) error { return nil }

func invokeParitySessionTool(cfg harnessruntime.SessionConfig, name string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	handler := cfg.ToolHandlers[name]
	if handler == nil {
		return fmt.Errorf("missing host tool %s", name)
	}
	out, err := handler(context.Background(), harnessruntime.ToolInvocation{
		ToolCallID: "tc-" + name, ToolName: name, ArgumentsJSON: raw,
	})
	if err != nil {
		return err
	}
	if out.HandlerError != "" {
		return errors.New(out.HandlerError)
	}
	return nil
}
