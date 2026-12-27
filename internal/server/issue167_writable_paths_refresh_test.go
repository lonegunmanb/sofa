package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	appconfig "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const issue167RefreshPlan = `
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
`

const issue167RefreshNode = "worker.docs"

type issue167RefreshGit struct{ git.GitAdapter }

func (issue167RefreshGit) ResolveBranchSHA(context.Context, string, string, git.AuthConfig) (string, error) {
	return strings.Repeat("a", 40), nil
}

func (issue167RefreshGit) AnchorBranchAtCommit(context.Context, string, string, string, string, git.AuthConfig) error {
	return nil
}

// The transport double keeps pause acceptance and registry settlement separate. The production
// RunActor chooses what generation and payload to submit.
type issue167RefreshClient struct {
	issue117FakeNibClient
	mu                   sync.Mutex
	old                  task.GetTaskResp
	handIn               blob.ObjectMeta
	submitted            []model.TaskSpec
	pauses               []task.PauseTaskReq
	effects              []string
	canceled             []string
	failGetTaskRemaining int
	autoSettlePause      bool
	loseNextCancelReply  bool
}

func (c *issue167RefreshClient) SubmitTask(_ context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.effects = append(c.effects, "submit")
	c.submitted = append(c.submitted, spec)
	return &task.SubmitTaskResp{Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation, Status: model.TaskStatusQueued}, nil
}

func (c *issue167RefreshClient) GetTask(_ context.Context, id string, generation uint64) (*task.GetTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failGetTaskRemaining > 0 {
		c.failGetTaskRemaining--
		return nil, errors.New("nib transport unavailable")
	}
	if id == c.old.Spec.TaskID && generation == c.old.Generation {
		out := c.old
		return &out, nil
	}
	for _, spec := range c.submitted {
		if spec.TaskID == id && spec.Generation == generation {
			return &task.GetTaskResp{Found: true, Generation: generation, Status: model.TaskStatusQueued, Spec: spec}, nil
		}
	}
	return &task.GetTaskResp{Found: false}, nil
}

func (c *issue167RefreshClient) PauseTask(_ context.Context, req task.PauseTaskReq) (*task.PauseTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pauses = append(c.pauses, req)
	if req.TaskID != c.old.Spec.TaskID || req.Generation != c.old.Generation || req.EstopGeneration != 0 {
		return &task.PauseTaskResp{Accepted: false, Reason: "wrong task or non-cooperative pause"}, nil
	}
	if c.old.Status == model.TaskStatusRunning {
		c.old.Status = model.TaskStatusPausing
		c.old.ManualPaused = true
		c.old.LeaseID = "" // The claim is queued for release, but confirmation has not arrived.
		c.effects = append(c.effects, "pause accepted")
	}
	c.old.ControlVersion = req.ControlVersion
	if c.autoSettlePause && c.old.Status == model.TaskStatusPausing {
		c.old.Status = model.TaskStatusPaused
		c.old.CheckpointSeq = 9
		c.old.CheckpointDigest = c.handIn.SHA256
		c.old.CheckpointBlobKey = c.handIn.Key
		c.effects = append(c.effects, "checkpoint handed in")
	}
	return &task.PauseTaskResp{Accepted: true, Status: c.old.Status}, nil
}

func (c *issue167RefreshClient) settlePause(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	require.Equal(t, model.TaskStatusPausing, c.old.Status)
	c.old.Status = model.TaskStatusPaused
	c.old.CheckpointSeq = 9
	c.old.CheckpointDigest = c.handIn.SHA256
	c.old.CheckpointBlobKey = c.handIn.Key
	c.effects = append(c.effects, "checkpoint handed in")
}

func (c *issue167RefreshClient) ResumeTask(ctx context.Context, req task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.effects = append(c.effects, "resume")
	return c.issue117FakeNibClient.ResumeTask(ctx, req)
}

func (c *issue167RefreshClient) CancelTask(_ context.Context, req task.CancelTaskReq) (*task.CancelTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.effects = append(c.effects, "cancel")
	c.canceled = append(c.canceled, req.TaskID)
	if req.TaskID == c.old.Spec.TaskID {
		c.old.Status = model.TaskStatusCanceled
	}
	if c.loseNextCancelReply {
		c.loseNextCancelReply = false
		return nil, errors.New("cancel reply lost")
	}
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (c *issue167RefreshClient) canceledTaskIDs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.canceled...)
}

func (c *issue167RefreshClient) capture() ([]model.TaskSpec, []task.PauseTaskReq, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]model.TaskSpec(nil), c.submitted...), append([]task.PauseTaskReq(nil), c.pauses...), append([]string(nil), c.effects...)
}

type issue167LifecycleBackend struct{ *issue167APIBackend }

func (b issue167LifecycleBackend) PauseRun(ctx context.Context, _ string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	return b.actor.PauseRun(ctx, req)
}

func (b issue167LifecycleBackend) ResumeRun(ctx context.Context, _ string) (*run.ResumeRunResp, error) {
	return b.actor.ResumeRun(ctx, &run.ResumeRunReq{})
}

func (b issue167LifecycleBackend) ResumeFailedNode(ctx context.Context, _ string, req *run.ResumeFailedNodeReq) (*run.ResumeFailedNodeResp, error) {
	return b.actor.ResumeFailedNode(ctx, req)
}

func (b issue167LifecycleBackend) RerunNode(ctx context.Context, _ string, req *run.RerunNodeReq) (*run.RerunNodeResp, error) {
	return b.actor.RerunNode(ctx, req)
}

func issue167RefreshBundle(t *testing.T, store blob.Store) blob.ObjectMeta {
	t.Helper()
	cfgDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "main.sofa.hcl"), []byte(issue167RefreshPlan), 0o600))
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

func newIssue167RefreshFixture(t *testing.T) (http.Handler, *run.RunActor, *issue167RefreshClient, model.TaskSpec) {
	t.Helper()
	h, actor, client, old, _ := newIssue167RefreshFixtureWithState(t)
	return h, actor, client, old
}

func newIssue167RefreshFixtureWithState(t *testing.T) (http.Handler, *run.RunActor, *issue167RefreshClient, model.TaskSpec, *actorrt.MemStateManager) {
	t.Helper()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	bundle := issue167RefreshBundle(t, store)
	check := func(seq uint64, key string) blob.ObjectMeta {
		t.Helper()
		raw, err := json.Marshal(checkpoint.CheckpointRecord{Seq: seq, Status: checkpoint.StatusComplete})
		require.NoError(t, err)
		meta, err := store.Put(t.Context(), key, bytes.NewReader(raw), "")
		require.NoError(t, err)
		return meta
	}
	old := check(8, "checkpoints/old.json")
	client := &issue167RefreshClient{handIn: check(9, "checkpoints/cooperative.json")}
	actor := run.NewRunActor(run.RunOptions{
		Hooks: sofahooks.SofaRunHooks{}, BlobStore: store, BundleCacheRoot: t.TempDir(),
		GitAdapter: issue167RefreshGit{}, NibClient: client,
	})
	actor.SetID(issue167Run)
	sm := actorrt.NewMemStateManager()
	actor.SetStateManager(sm)
	started, err := actor.StartRun(t.Context(), &run.StartRunReq{RunID: issue167Run, PlanBlobKey: bundle.Key, PlanSHA256: bundle.SHA256})
	require.NoError(t, err)
	require.True(t, started.Accepted, "%+v", started)
	state, err := actor.GetRunState(t.Context(), &run.GetRunStateReq{})
	require.NoError(t, err)
	node := findNodeSummary(state, issue167RefreshNode)
	require.NotNil(t, node)
	submitted, _, _ := client.capture()
	require.Len(t, submitted, 1, "initial dispatch: status=%s, error=%s, start=%+v", node.Status, node.ErrorMessage, started)
	first := submitted[0]
	client.mu.Lock()
	client.old = task.GetTaskResp{
		Found: true, Spec: first, Generation: first.Generation, Status: model.TaskStatusRunning,
		Attempt: 1, LeaseID: "lease-running", CheckpointSeq: 8, CheckpointDigest: old.SHA256, CheckpointBlobKey: old.Key,
	}
	client.mu.Unlock()
	_, err = actor.OnNodeEvent(t.Context(), &run.NodeEventNotification{
		RunID: issue167Run, NodeAddr: issue167RefreshNode, Epoch: node.CurrentEpoch, Status: run.StatusRunning,
	})
	require.NoError(t, err)
	state, err = actor.GetRunState(t.Context(), &run.GetRunStateReq{})
	require.NoError(t, err)
	require.Equal(t, run.StatusRunning, findNodeSummary(state, issue167RefreshNode).Status)
	backend := issue167LifecycleBackend{&issue167APIBackend{actor: actor}}
	srv, err := New(Config{APIToken: issue167Token, Backend: backend, NibClient: client, BlobStore: store})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, srv.Stop(context.Background())) })
	return srv.PublicHandler(), actor, client, first, sm
}

func TestIssue167RESTNode_CooperativePauseSettlementControl(t *testing.T) {
	t.Parallel()
	_, actor, worker, old := newIssue167RefreshFixture(t)
	paused, err := actor.PauseRun(t.Context(), &run.PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, paused.Status)
	assertIssue167PauseUnsettled(t, actor, worker, old)
	worker.settlePause(t)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test settled manual pause"})
		if !assert.NoError(c, err) {
			return
		}
		state, err := actor.GetRunState(t.Context(), &run.GetRunStateReq{})
		if assert.NoError(c, err) {
			assert.Equal(c, run.RunStatusPaused, state.Status)
		}
	}, 3*time.Second, 10*time.Millisecond)
	submitted, _, effects := worker.capture()
	assert.Len(t, submitted, 1, "the manual pause does not dispatch a replacement")
	assert.Equal(t, []string{"submit", "pause accepted", "checkpoint handed in"}, effects)
}

func TestIssue167RESTNode_RunningGrantRefresh(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, path string
		widen      bool
	}{
		{"same mount set", "src/", false},
		{"widen mount set", "docs/", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, actor, worker, old := newIssue167RefreshFixture(t)
			rec := issue167Request(t, h, http.MethodPost, issue167NodeURL+issue167RefreshNode+"/writable-paths", issue167Token,
				map[string]any{"paths": []string{tc.path}, "reason": "Update the guides"})
			require.Contains(t, []int{http.StatusOK, http.StatusAccepted}, rec.Code, rec.Body.String())
			if !tc.widen {
				_, err := actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test grant control"})
				require.NoError(t, err)
				submitted, pauses, effects := worker.capture()
				assert.Len(t, submitted, 1)
				assert.Empty(t, pauses)
				assert.Equal(t, []string{"submit"}, effects)
				return
			}
			assertIssue167PauseUnsettled(t, actor, worker, old)
			worker.settlePause(t)
			assertIssue167Replacement(t, actor, worker, old)
		})
	}
}

func assertIssue167PauseUnsettled(t *testing.T, actor *run.RunActor, worker *issue167RefreshClient, old model.TaskSpec) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		// Drive the real reconciliation turn in-process; no external reminder service is started.
		_, err := actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test pause request"})
		assert.NoError(c, err)
		_, _, effects := worker.capture()
		assert.Contains(c, effects, "pause accepted")
	}, 3*time.Second, 10*time.Millisecond)

	_, err := actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test unsettled pause"})
	require.NoError(t, err)
	snapshot, err := worker.GetTask(t.Context(), old.TaskID, old.Generation)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusPausing, snapshot.Status)
	assert.Equal(t, uint64(8), snapshot.CheckpointSeq, "the newer checkpoint is not available yet")
	submitted, pauses, effects := worker.capture()
	require.Len(t, submitted, 1)
	require.NotEmpty(t, pauses)
	for _, pause := range pauses {
		assert.Equal(t, old.TaskID, pause.TaskID)
		assert.Equal(t, old.Generation, pause.Generation)
		assert.Zero(t, pause.EstopGeneration)
	}
	require.Equal(t, []string{"submit", "pause accepted"}, effects, "no cancel, resume, or replacement before settlement")
}

func assertIssue167Replacement(t *testing.T, actor *run.RunActor, worker *issue167RefreshClient, old model.TaskSpec) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test settled grant refresh"})
		assert.NoError(c, err)
		submitted, _, _ := worker.capture()
		assert.GreaterOrEqual(c, len(submitted), 2, "the widened mount set needs a replacement task generation")
	}, 3*time.Second, 10*time.Millisecond)
	_, err := actor.Reconcile(t.Context(), &run.ReconcileReq{Reason: "test grant refresh replay"})
	require.NoError(t, err)
	submitted, _, effects := worker.capture()
	require.Len(t, submitted, 2)
	require.GreaterOrEqual(t, len(effects), 4)
	assert.Equal(t, []string{"submit", "pause accepted", "checkpoint handed in"}, effects[:3],
		"cooperative hand-in must precede cancellation or redispatch")
	next := submitted[1]
	assert.Greater(t, next.Generation, old.Generation)
	payload, err := runner.DecodeSofaWorkerTaskPayload(next.Payload)
	require.NoError(t, err)
	assert.Equal(t, issue167RefreshNode, payload.NodeAddr)
	assert.Equal(t, []string{"src/"}, payload.Worker.WritablePaths)
	assert.Equal(t, []string{"docs/"}, payload.GrantedWritablePaths)
	assert.Equal(t, uint64(9), payload.ResumeCheckpointSeq)
	assert.Equal(t, worker.handIn.Key, payload.ResumeCheckpointBlobKey)
	assert.Equal(t, worker.handIn.SHA256, payload.ResumeCheckpointDigest)
}
