package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	appconfig "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

const issue167QC003Plan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "default" {
  runtime = "podman"
  image   = "example.invalid/go:1.27"
}
harness "copilot" {}
worker "docs" {
  upstream       = source.project
  model          = "gpt-5"
  system_prompt  = "Edit the docs."
  writable_paths = ["src/"]
}
worker "sibling" {
  upstream       = source.project
  model          = "gpt-5"
  system_prompt  = "Edit the code."
  writable_paths = ["src/"]
}
`

const issue167QC003SiblingNode = "worker.sibling"

type qc003Task struct {
	spec              model.TaskSpec
	nodeAddr          string
	status            model.TaskStatus
	generation        uint64
	controlVersion    uint64
	attempt           uint64
	leaseID           string
	checkpointSeq     uint64
	checkpointDigest  string
	checkpointBlobKey string
}

type qc003RefreshClient struct {
	issue117FakeNibClient
	mu                        sync.Mutex
	tasks                     map[string]*qc003Task
	submitted                 []model.TaskSpec
	pauses                    []task.PauseTaskReq
	resumes                   []task.ResumeTaskReq
	cancels                   []task.CancelTaskReq
	canceled                  []string
	effects                   []string
	failNextCancelBeforeApply bool
	loseNextCancelReply       bool
}

func (c *qc003RefreshClient) SubmitTask(_ context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.effects = append(c.effects, "submit")
	c.submitted = append(c.submitted, spec)
	nodeAddr := ""
	if decoded, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload); err == nil {
		nodeAddr = decoded.NodeAddr
	}
	c.tasks[spec.TaskID] = &qc003Task{
		spec: spec, nodeAddr: nodeAddr, status: model.TaskStatusQueued,
		generation: spec.Generation, attempt: 1,
	}
	return &task.SubmitTaskResp{Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation, Status: model.TaskStatusQueued}, nil
}

func (c *qc003RefreshClient) GetTask(_ context.Context, id string, generation uint64) (*task.GetTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok := c.tasks[id]
	if !ok || cur.generation != generation {
		return &task.GetTaskResp{Found: false}, nil
	}
	resp := &task.GetTaskResp{
		Found: true, Generation: cur.generation, Status: cur.status, Spec: cur.spec,
		Attempt: cur.attempt, LeaseID: cur.leaseID, ControlVersion: cur.controlVersion,
		CheckpointSeq: cur.checkpointSeq, CheckpointDigest: cur.checkpointDigest, CheckpointBlobKey: cur.checkpointBlobKey,
	}
	return resp, nil
}

func (c *qc003RefreshClient) PauseTask(_ context.Context, req task.PauseTaskReq) (*task.PauseTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pauses = append(c.pauses, req)
	cur, ok := c.tasks[req.TaskID]
	if !ok || cur.generation != req.Generation || req.EstopGeneration != 0 {
		return &task.PauseTaskResp{Accepted: false, Reason: "wrong task or non-cooperative pause"}, nil
	}
	switch cur.status {
	case model.TaskStatusRunning:
		cur.status = model.TaskStatusPausing
		cur.leaseID = ""
		c.effects = append(c.effects, "pause accepted")
	case model.TaskStatusQueued, model.TaskStatusClaiming, model.TaskStatusLaunching:
		// Mirrors nib applyPause: an unleased active task pauses immediately.
		cur.status = model.TaskStatusPaused
		cur.leaseID = ""
		c.effects = append(c.effects, "pause settled")
	}
	cur.controlVersion = req.ControlVersion
	return &task.PauseTaskResp{Accepted: true, Status: cur.status}, nil
}

func (c *qc003RefreshClient) ResumeTask(_ context.Context, req task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resumes = append(c.resumes, req)
	c.effects = append(c.effects, "resume")
	cur, ok := c.tasks[req.TaskID]
	if !ok || cur.generation != req.Generation {
		return &task.ResumeTaskResp{Accepted: false, Reason: "wrong task"}, nil
	}
	cur.controlVersion = req.ControlVersion
	cur.status = model.TaskStatusQueued
	return &task.ResumeTaskResp{Accepted: true, Status: cur.status}, nil
}

func (c *qc003RefreshClient) CancelTask(_ context.Context, req task.CancelTaskReq) (*task.CancelTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancels = append(c.cancels, req)
	if c.failNextCancelBeforeApply {
		c.failNextCancelBeforeApply = false
		return nil, errors.New("cancel transport unavailable")
	}
	c.canceled = append(c.canceled, req.TaskID)
	c.effects = append(c.effects, "cancel")
	if cur, ok := c.tasks[req.TaskID]; ok && cur.generation == req.Generation {
		cur.controlVersion = req.ControlVersion
		cur.status = model.TaskStatusCanceled
	}
	if c.loseNextCancelReply {
		c.loseNextCancelReply = false
		return nil, errors.New("cancel reply lost")
	}
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (c *qc003RefreshClient) settleTask(t *testing.T, taskID string, seq uint64, meta blob.ObjectMeta) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok := c.tasks[taskID]
	require.True(t, ok, "task %s", taskID)
	require.Equal(t, model.TaskStatusPausing, cur.status, "task %s must be cooperatively pausing", taskID)
	cur.status = model.TaskStatusPaused
	cur.checkpointSeq = seq
	cur.checkpointDigest = meta.SHA256
	cur.checkpointBlobKey = meta.Key
	c.effects = append(c.effects, "checkpoint handed in")
}

func (c *qc003RefreshClient) taskStatus(taskID string) model.TaskStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok := c.tasks[taskID]
	if !ok {
		return ""
	}
	return cur.status
}

func (c *qc003RefreshClient) submittedSpecs() []model.TaskSpec {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]model.TaskSpec(nil), c.submitted...)
}

func (c *qc003RefreshClient) canceledTaskIDs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.canceled...)
}

func (c *qc003RefreshClient) cancelRequests() []task.CancelTaskReq {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]task.CancelTaskReq(nil), c.cancels...)
}

type qc003PersistedState struct {
	PendingSupersededNibCancels []struct {
		NodeAddr      string `json:"node_addr"`
		NibTaskID     string `json:"nib_task_id"`
		NibGeneration uint64 `json:"nib_generation"`
	} `json:"pending_superseded_nib_cancels"`
}

type qc003ReminderScheduler struct {
	mu         sync.Mutex
	registered map[string]bool
}

func newQC003ReminderScheduler() *qc003ReminderScheduler {
	return &qc003ReminderScheduler{registered: map[string]bool{}}
}

func (r *qc003ReminderScheduler) EnsureReconcileReminder(_ context.Context, _, _, reminderName string, _, _ time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registered[reminderName] = true
	return nil
}

func (r *qc003ReminderScheduler) UnregisterReconcileReminder(_ context.Context, _, _, reminderName string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.registered, reminderName)
	return nil
}

func (r *qc003ReminderScheduler) EnsureStepReminder(context.Context, string, string, string, time.Duration) error {
	return nil
}

func (r *qc003ReminderScheduler) UnregisterStepReminder(context.Context, string, string, string) error {
	return nil
}

func (r *qc003ReminderScheduler) EnsurePeriodicStepReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

func (r *qc003ReminderScheduler) EnsureDeleteReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

func (r *qc003ReminderScheduler) UnregisterDeleteReminder(context.Context, string, string, string) error {
	return nil
}

func (r *qc003ReminderScheduler) isRegistered(reminderName string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registered[reminderName]
}

func issue167QC003Bundle(t *testing.T, store blob.Store) blob.ObjectMeta {
	t.Helper()
	cfgDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "main.sofa.hcl"), []byte(issue167QC003Plan), 0o600))
	loaded, diags, err := appconfig.LoadDirectoryContext(t.Context(), cfgDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: t.Context(), Directory: cfgDir, BundlePath: "config"})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())
	compiled, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	archive := filepath.Join(t.TempDir(), "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archive, compiled, plan.ArchiveSource{ConfigDir: cfgDir}))
	data, err := os.ReadFile(archive)
	require.NoError(t, err)
	meta, err := store.Put(t.Context(), "runs/"+issue167Run+"/plan/plan.sofaplan", bytes.NewReader(data), "")
	require.NoError(t, err)
	return meta
}

func issue167QC003StartTwoWorkers(
	t *testing.T,
	actor *run.RunActor,
	client *qc003RefreshClient,
	bundle, oldMeta blob.ObjectMeta,
) (model.TaskSpec, model.TaskSpec) {
	t.Helper()
	started, err := actor.StartRun(t.Context(), &run.StartRunReq{RunID: issue167Run, PlanBlobKey: bundle.Key, PlanSHA256: bundle.SHA256})
	require.NoError(t, err)
	require.True(t, started.Accepted, "%+v", started)

	submitted := client.submittedSpecs()
	require.Len(t, submitted, 2, "both independent workers must dispatch")
	nodeSpecs := map[string]model.TaskSpec{}
	for _, spec := range submitted {
		decoded, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
		require.NoError(t, err)
		nodeSpecs[decoded.NodeAddr] = spec
	}
	docsSpec, ok := nodeSpecs[issue167RefreshNode]
	require.True(t, ok)
	siblingSpec, ok := nodeSpecs[issue167QC003SiblingNode]
	require.True(t, ok)

	client.mu.Lock()
	for _, spec := range nodeSpecs {
		cur := client.tasks[spec.TaskID]
		cur.status = model.TaskStatusRunning
		cur.attempt = 1
		cur.leaseID = "lease-running"
		cur.checkpointSeq = 8
		cur.checkpointDigest = oldMeta.SHA256
		cur.checkpointBlobKey = oldMeta.Key
	}
	client.mu.Unlock()

	state, err := actor.GetRunState(t.Context(), &run.GetRunStateReq{})
	require.NoError(t, err)
	for _, addr := range []string{issue167RefreshNode, issue167QC003SiblingNode} {
		node := findNodeSummary(state, addr)
		require.NotNil(t, node, addr)
		_, err = actor.OnNodeEvent(t.Context(), &run.NodeEventNotification{
			RunID: issue167Run, NodeAddr: addr, Epoch: node.CurrentEpoch, Status: run.StatusRunning,
		})
		require.NoError(t, err)
	}
	state, err = actor.GetRunState(t.Context(), &run.GetRunStateReq{})
	require.NoError(t, err)
	require.Equal(t, run.StatusRunning, findNodeSummary(state, issue167RefreshNode).Status)
	require.Equal(t, run.StatusRunning, findNodeSummary(state, issue167QC003SiblingNode).Status)
	return docsSpec, siblingSpec
}

func TestIssue167QC003_ReminderRetiresSupersededPausedTaskAfterColdReload(t *testing.T) {
	t.Parallel()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	bundle := issue167QC003Bundle(t, store)
	check := func(seq uint64, key string) blob.ObjectMeta {
		t.Helper()
		raw, err := json.Marshal(checkpoint.CheckpointRecord{Seq: seq, Status: checkpoint.StatusComplete})
		require.NoError(t, err)
		meta, err := store.Put(t.Context(), key, bytes.NewReader(raw), "")
		require.NoError(t, err)
		return meta
	}
	oldMeta := check(8, "checkpoints/old.json")
	handIn := check(9, "checkpoints/cooperative-reminder.json")
	client := &qc003RefreshClient{tasks: map[string]*qc003Task{}}
	sm := actorrt.NewMemStateManager()
	reminders := newQC003ReminderScheduler()
	bundleCacheRoot := t.TempDir()
	newActor := func(manager *actorrt.MemStateManager) *run.RunActor {
		a := run.NewRunActor(run.RunOptions{
			Hooks: sofahooks.SofaRunHooks{}, BlobStore: store, BundleCacheRoot: bundleCacheRoot,
			GitAdapter: issue167RefreshGit{}, NibClient: client,
			ReminderScheduler: reminders,
			ReconcileReminder: run.DefaultReconcileReminderName,
			ReconcileInterval: time.Second,
		})
		a.SetID(issue167Run)
		a.SetStateManager(manager)
		return a
	}
	actor := newActor(sm)
	docsSpec, siblingSpec := issue167QC003StartTwoWorkers(t, actor, client, bundle, oldMeta)

	backend := issue167LifecycleBackend{&issue167APIBackend{actor: actor}}
	srv, err := New(Config{APIToken: issue167Token, Backend: backend, NibClient: client, BlobStore: store})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, srv.Stop(context.Background())) })
	h := srv.PublicHandler()

	rec := issue167Request(t, h, http.MethodPost, issue167NodeURL+issue167RefreshNode+"/writable-paths", issue167Token,
		map[string]any{"paths": []string{"docs/"}, "reason": "Widen the docs mounts"})
	require.Contains(t, []int{http.StatusOK, http.StatusAccepted}, rec.Code, rec.Body.String())

	client.settleTask(t, docsSpec.TaskID, 9, handIn)
	client.settleTask(t, siblingSpec.TaskID, 8, oldMeta)
	client.mu.Lock()
	client.failNextCancelBeforeApply = true
	client.mu.Unlock()

	// The queued refresh must drain its superseded-task obligation before dispatching any
	// replacement. The first cancel fails at the transport, so the obligation stays durable.
	blockedResp, err := actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test queued refresh drain failure"})
	require.NoError(t, err)
	require.NotEmpty(t, blockedResp.ErrorMessage, "failed retirement must block dispatch")
	assert.Equal(t, model.TaskStatusPaused, client.taskStatus(docsSpec.TaskID))
	assert.Len(t, client.submittedSpecs(), 2, "no replacement may dispatch before retirement drains")
	var raw qc003PersistedState
	require.NoError(t, sm.Get(context.Background(), "run_actor_v1", &raw))
	require.Len(t, raw.PendingSupersededNibCancels, 1)
	assert.True(t, reminders.isRegistered(run.DefaultReconcileReminderName), "retry reminder must stay armed")

	// Manually park the run before the next tick, then cold reload the actor. Only the configured
	// reconcile reminder may drive retirement; it must not dispatch a replacement while parked.
	pauseResp, err := actor.PauseRun(t.Context(), &run.PauseRunReq{})
	require.NoError(t, err)
	require.NotNil(t, pauseResp)
	assert.True(t, pauseResp.Paused)
	assert.Contains(t, []run.RunStatus{run.RunStatusPaused, run.RunStatusPausing}, pauseResp.Status)

	sm = sm.SimulateDeactivate()
	actor = newActor(sm)
	actor.ReminderCall(run.DefaultReconcileReminderName, nil, "", "")

	assert.Equal(t, model.TaskStatusCanceled, client.taskStatus(docsSpec.TaskID), "reminder must retire the old paused task")
	raw = qc003PersistedState{}
	require.NoError(t, sm.Get(context.Background(), "run_actor_v1", &raw))
	assert.Empty(t, raw.PendingSupersededNibCancels, "retirement obligation must clear after cancel")
	state, err := actor.GetRunState(t.Context(), &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, state.Status, "run must stay parked after retirement")
	assert.Len(t, client.submittedSpecs(), 2, "no replacement may dispatch while parked")
	assert.False(t, reminders.isRegistered(run.DefaultReconcileReminderName), "reminder must unregister once the parked obligation clears")

	// Explicit resume submits at most one replacement using the settled checkpoint 9 and leaves
	// the unflagged sibling task uncanceled.
	_, err = actor.ResumeRun(t.Context(), &run.ResumeRunReq{})
	require.NoError(t, err)
	_, err = actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test explicit resume after retirement"})
	require.NoError(t, err)
	submitted := client.submittedSpecs()
	require.Len(t, submitted, 3, "exactly one replacement generation must be dispatched after explicit resume")
	next := submitted[2]
	assert.Greater(t, next.Generation, docsSpec.Generation)
	decoded, err := runner.DecodeSofaWorkerTaskPayload(next.Payload)
	require.NoError(t, err)
	assert.Equal(t, issue167RefreshNode, decoded.NodeAddr)
	assert.Equal(t, uint64(9), decoded.ResumeCheckpointSeq)
	assert.Equal(t, handIn.Key, decoded.ResumeCheckpointBlobKey)
	assert.Equal(t, handIn.SHA256, decoded.ResumeCheckpointDigest)
	assert.Equal(t, model.TaskStatusCanceled, client.taskStatus(docsSpec.TaskID))
	assert.NotEqual(t, model.TaskStatusCanceled, client.taskStatus(siblingSpec.TaskID), "unflagged sibling must not be canceled")
	assert.NotContains(t, client.canceledTaskIDs(), siblingSpec.TaskID)
}

func TestIssue167QC003_SupersededPausedTaskRetiredAfterLostReplyAndReload(t *testing.T) {
	t.Parallel()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	bundle := issue167QC003Bundle(t, store)
	check := func(seq uint64, key string) blob.ObjectMeta {
		t.Helper()
		raw, err := json.Marshal(checkpoint.CheckpointRecord{Seq: seq, Status: checkpoint.StatusComplete})
		require.NoError(t, err)
		meta, err := store.Put(t.Context(), key, bytes.NewReader(raw), "")
		require.NoError(t, err)
		return meta
	}
	oldMeta := check(8, "checkpoints/old.json")
	handIn := check(9, "checkpoints/cooperative.json")
	client := &qc003RefreshClient{tasks: map[string]*qc003Task{}}
	sm := actorrt.NewMemStateManager()
	bundleCacheRoot := t.TempDir()
	newActor := func(manager *actorrt.MemStateManager) *run.RunActor {
		a := run.NewRunActor(run.RunOptions{
			Hooks: sofahooks.SofaRunHooks{}, BlobStore: store, BundleCacheRoot: bundleCacheRoot,
			GitAdapter: issue167RefreshGit{}, NibClient: client,
		})
		a.SetID(issue167Run)
		a.SetStateManager(manager)
		return a
	}
	actor := newActor(sm)
	started, err := actor.StartRun(t.Context(), &run.StartRunReq{RunID: issue167Run, PlanBlobKey: bundle.Key, PlanSHA256: bundle.SHA256})
	require.NoError(t, err)
	require.True(t, started.Accepted, "%+v", started)

	_, err = actor.GetRunState(t.Context(), &run.GetRunStateReq{})
	require.NoError(t, err)
	submitted := client.submittedSpecs()
	require.Len(t, submitted, 2, "both independent workers must dispatch")
	nodeSpecs := map[string]model.TaskSpec{}
	for _, spec := range submitted {
		decoded, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
		require.NoError(t, err)
		nodeSpecs[decoded.NodeAddr] = spec
	}
	docsSpec, ok := nodeSpecs[issue167RefreshNode]
	require.True(t, ok)
	siblingSpec, ok := nodeSpecs[issue167QC003SiblingNode]
	require.True(t, ok)

	client.mu.Lock()
	for _, spec := range nodeSpecs {
		cur := client.tasks[spec.TaskID]
		cur.status = model.TaskStatusRunning
		cur.attempt = 1
		cur.leaseID = "lease-running"
		cur.checkpointSeq = 8
		cur.checkpointDigest = oldMeta.SHA256
		cur.checkpointBlobKey = oldMeta.Key
	}
	client.mu.Unlock()

	state, err := actor.GetRunState(t.Context(), &run.GetRunStateReq{})
	require.NoError(t, err)
	for _, addr := range []string{issue167RefreshNode, issue167QC003SiblingNode} {
		node := findNodeSummary(state, addr)
		require.NotNil(t, node, addr)
		_, err = actor.OnNodeEvent(t.Context(), &run.NodeEventNotification{
			RunID: issue167Run, NodeAddr: addr, Epoch: node.CurrentEpoch, Status: run.StatusRunning,
		})
		require.NoError(t, err)
	}
	state, err = actor.GetRunState(t.Context(), &run.GetRunStateReq{})
	require.NoError(t, err)
	require.Equal(t, run.StatusRunning, findNodeSummary(state, issue167RefreshNode).Status)
	require.Equal(t, run.StatusRunning, findNodeSummary(state, issue167QC003SiblingNode).Status)

	backend := issue167LifecycleBackend{&issue167APIBackend{actor: actor}}
	srv, err := New(Config{APIToken: issue167Token, Backend: backend, NibClient: client, BlobStore: store})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, srv.Stop(context.Background())) })
	h := srv.PublicHandler()

	rec := issue167Request(t, h, http.MethodPost, issue167NodeURL+issue167RefreshNode+"/writable-paths", issue167Token,
		map[string]any{"paths": []string{"docs/"}, "reason": "Widen the docs mounts"})
	require.Contains(t, []int{http.StatusOK, http.StatusAccepted}, rec.Code, rec.Body.String())

	client.settleTask(t, docsSpec.TaskID, 9, handIn)
	client.settleTask(t, siblingSpec.TaskID, 8, oldMeta)

	// First retirement RPC fails at the transport before nib processes it; the obligation must
	// remain durable and the queued refresh must not dispatch a replacement yet.
	client.mu.Lock()
	client.failNextCancelBeforeApply = true
	client.mu.Unlock()
	blockedResp, err := actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test cancel failure"})
	require.NoError(t, err)
	require.NotEmpty(t, blockedResp.ErrorMessage, "failed retirement must surface through reconcile")
	assert.Equal(t, model.TaskStatusPaused, client.taskStatus(docsSpec.TaskID))
	assert.Len(t, client.submittedSpecs(), 2, "no replacement may dispatch before retirement drains")

	var raw qc003PersistedState
	require.NoError(t, sm.Get(context.Background(), "run_actor_v1", &raw))
	require.Len(t, raw.PendingSupersededNibCancels, 1, "superseded paused identity must be durably recorded")
	obligation := raw.PendingSupersededNibCancels[0]
	assert.Equal(t, issue167RefreshNode, obligation.NodeAddr)
	assert.Equal(t, docsSpec.TaskID, obligation.NibTaskID)
	assert.Equal(t, docsSpec.Generation, obligation.NibGeneration)

	// Cold restart: the obligation must survive deactivation and retry the retirement.
	sm = sm.SimulateDeactivate()
	actor = newActor(sm)
	client.mu.Lock()
	client.loseNextCancelReply = true
	client.mu.Unlock()
	blockedResp, err = actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test lost cancel reply"})
	require.NoError(t, err)
	require.NotEmpty(t, blockedResp.ErrorMessage)
	assert.Equal(t, model.TaskStatusCanceled, client.taskStatus(docsSpec.TaskID))
	require.NoError(t, sm.Get(context.Background(), "run_actor_v1", &raw))
	require.Len(t, raw.PendingSupersededNibCancels, 1, "a lost cancel reply must retain the obligation")

	sm = sm.SimulateDeactivate()
	actor = newActor(sm)
	_, err = actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test cancel reply reconciliation"})
	require.NoError(t, err)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var check qc003PersistedState
		if assert.NoError(c, sm.Get(context.Background(), "run_actor_v1", &check)) {
			assert.Empty(c, check.PendingSupersededNibCancels)
		}
	}, 3*time.Second, 10*time.Millisecond)

	submitted = client.submittedSpecs()
	require.Len(t, submitted, 3, "exactly one replacement generation must be dispatched")
	next := submitted[2]
	assert.Greater(t, next.Generation, docsSpec.Generation)
	decoded, err := runner.DecodeSofaWorkerTaskPayload(next.Payload)
	require.NoError(t, err)
	assert.Equal(t, issue167RefreshNode, decoded.NodeAddr)
	assert.Equal(t, []string{"docs/"}, decoded.GrantedWritablePaths)
	assert.Equal(t, uint64(9), decoded.ResumeCheckpointSeq)
	assert.Equal(t, handIn.Key, decoded.ResumeCheckpointBlobKey)
	assert.Equal(t, handIn.SHA256, decoded.ResumeCheckpointDigest)

	assert.Equal(t, model.TaskStatusCanceled, client.taskStatus(docsSpec.TaskID), "superseded paused task must be retired")
	assert.NotEqual(t, model.TaskStatusCanceled, client.taskStatus(siblingSpec.TaskID), "unflagged sibling must not be canceled")
	assert.NotContains(t, client.canceledTaskIDs(), siblingSpec.TaskID)
	cancelReqs := client.cancelRequests()
	require.Len(t, cancelReqs, 2, "one failed retirement plus one lost-reply retirement")
	for _, req := range cancelReqs {
		assert.Equal(t, docsSpec.TaskID, req.TaskID)
		assert.Equal(t, docsSpec.Generation, req.Generation)
	}
	_, err = actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test retirement idempotency"})
	require.NoError(t, err)
	assert.Len(t, client.submittedSpecs(), 3, "idempotent reconcile must not submit another replacement")
	assert.Len(t, client.cancelRequests(), 2, "idempotent reconcile must not issue another cancel")
}
