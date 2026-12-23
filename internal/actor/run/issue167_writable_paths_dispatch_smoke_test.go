package run_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const issue167WritablePlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream       = source.project
  model          = "gpt-5"
  system_prompt  = "Do the work"
  writable_paths = ["src/"]
}
`

type issue167FailOnceNibClient struct {
	*issue157NibClient
	mu            sync.Mutex
	failRemaining int
}

func (c *issue167FailOnceNibClient) SubmitTask(
	ctx context.Context, spec model.TaskSpec, opts nibclient.SubmitTaskOptions,
) (*task.SubmitTaskResp, error) {
	c.mu.Lock()
	if c.failRemaining > 0 {
		c.failRemaining--
		c.mu.Unlock()
		return nil, errors.New("injected task submit failure")
	}
	c.mu.Unlock()
	return c.issue157NibClient.SubmitTask(ctx, spec, opts)
}

// TestIssue167_WritablePathsRunActorDispatchSmoke drives the real RunActor dispatch path:
// StartRun resolves the static scope, the operator grant persists, Reconcile re-dispatches
// through the nib task bridge, and the submitted production payload carries both the static
// and granted paths. Removing the actor-to-payload assignment fails this test.
func TestIssue167_WritablePathsRunActorDispatchSmoke(t *testing.T) {
	const runID = "run-167-dispatch-smoke"
	base := newIssue157NibClient()
	fake := &issue167FailOnceNibClient{issue157NibClient: base, failRemaining: 1}
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(fake, func() time.Time { return time.Now().UTC() })
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": issue167WritablePlan,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.Empty(t, base.submissions(), "first SubmitTask must have failed before capture")

	resp, err := h.runActor.GrantNodeWritablePaths(h.ctx, &run.GrantNodeWritablePathsReq{
		RunID:      runID,
		NodeAddr:   "worker.w1",
		Paths:      []string{"docs/"},
		Reason:     "temporary docs",
		GrantedBy:  "operator-1",
		DecisionID: "dec-1",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"src/"}, resp.InitialWritablePaths)
	assert.Equal(t, []string{"docs/"}, resp.GrantedWritablePaths)
	assert.Equal(t, []string{"src/", "docs/"}, resp.EffectiveWritablePaths)
	assert.False(t, resp.RefreshNeeded, "pending node does not need a live refresh")

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "retry_dispatch"})
	require.NoError(t, err)
	specs := base.submissions()
	require.Len(t, specs, 1, "reconcile dispatch must submit the granted worker task")
	payload, err := runner.DecodeSofaWorkerTaskPayload(specs[0].Payload)
	require.NoError(t, err)
	assert.Equal(t, runID, payload.RunID)
	assert.Equal(t, "worker.w1", payload.NodeAddr)
	assert.Equal(t, []string{"src/"}, payload.Worker.WritablePaths)
	assert.Equal(t, []string{"docs/"}, payload.GrantedWritablePaths)

	node := qcNodeSummary(t, h, "worker.w1")
	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID: runID, NodeAddr: "worker.w1", Epoch: node.CurrentEpoch, Status: run.StatusRunning,
	})
	require.NoError(t, err)
	resp, err = h.runActor.GrantNodeWritablePaths(h.ctx, &run.GrantNodeWritablePathsReq{
		RunID:    runID,
		NodeAddr: "worker.w1",
		Paths:    []string{"tmp/"},
	})
	require.NoError(t, err)
	assert.True(t, resp.RefreshNeeded, "running node whose effective scope grew must refresh")

	h.rebuildColdRunActor(t)
	state, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.Len(t, state.Nodes, 1)
	assert.Equal(t, []string{"src/"}, state.Nodes[0].InitialWritablePaths)
	assert.Equal(t, []string{"docs/", "tmp/"}, state.Nodes[0].GrantedWritablePaths)
	require.Len(t, state.Nodes[0].Conversation, 2)
}
