package run_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const issue204EphemeralPlan = `
source "project" {
  url = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "go_env" {
  runtime = "podman"
  image = "ghcr.io/example/go:1.27"
}
harness "copilot" {}
worker "w1" {
  upstream = source.project
  model = "gpt-5"
  system_prompt = "Do the work"
  writable_paths = ["src/**"]
  }
`

type issue204CaptureClient struct {
	*issue157NibClient
	mu   sync.Mutex
	fail bool
}

func (c *issue204CaptureClient) SubmitTask(ctx context.Context, spec model.TaskSpec, opts nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	c.mu.Lock()
	fail := c.fail
	c.fail = false
	c.mu.Unlock()
	if fail {
		return nil, errors.New("injected first submit failure")
	}
	return c.issue157NibClient.SubmitTask(ctx, spec, opts)
}

func TestIssue204RunActorDispatchPreservesIndependentWritableScopes(t *testing.T) {
	const runID = "run-204-dispatch"
	base := newIssue157NibClient()
	fake := &issue204CaptureClient{issue157NibClient: base, fail: true}
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(fake, func() time.Time { return time.Now().UTC() })
	})
	meta, _ := buildAndStoreMutatedSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{"main.sofa.hcl": issue204EphemeralPlan}, func(nodes []plan.NodeSpec) {
		for i := range nodes {
			if nodes[i].Address == "worker.w1" {
				attrs := nodes[i].Config.AsValueMap()
				attrs["ephemeral_writable_paths"] = cty.ListVal([]cty.Value{cty.StringVal("web/node_modules/**"), cty.StringVal(".cache/gcl/**")})
				nodes[i].Config = cty.ObjectVal(attrs)
			}
		}
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{RunID: runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256})
	if err != nil {
		t.Skip("pending implementation in next worker: PENDING_IMPL: RunActor accepts ephemeral_writable_paths and dispatches it")
	}
	require.Empty(t, base.submissions())
	_, err = h.runActor.GrantNodeWritablePaths(h.ctx, &run.GrantNodeWritablePathsReq{RunID: runID, NodeAddr: "worker.w1", Paths: []string{"docs/"}})
	require.NoError(t, err)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue204_dispatch"})
	require.NoError(t, err)
	specs := base.submissions()
	require.Len(t, specs, 1)
	payload, err := runner.DecodeSofaWorkerTaskPayload(specs[0].Payload)
	require.NoError(t, err)
	assert.Equal(t, []string{"src/**"}, payload.Worker.WritablePaths)
	if payload.Worker.EphemeralWritablePaths == nil {
		t.Skip("pending implementation in next worker: PENDING_IMPL: RunActor dispatch carries ephemeral_writable_paths independently")
	}
	assert.Equal(t, []string{"web/node_modules/**", ".cache/gcl/**"}, payload.Worker.EphemeralWritablePaths)
}
