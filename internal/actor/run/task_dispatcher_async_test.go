package run_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useAsyncTaskDispatcher rebuilds the harness actor with the async relay and a bound TaskDispatcher:
// this is the production shape of slice 111, where every slow Git/after/trap side effect leaves the
// turn lock through the dispatcher instead of running inline.
func (h *runHarness) useAsyncTaskDispatcher(t *testing.T, pub *relayAsyncPublisher, nodeCtrl run.NodeController, disp run.TaskDispatcher) {
	t.Helper()
	if nodeCtrl == nil {
		nodeCtrl = h.nodeCtrl
	}
	fresh := run.NewRunActor(withCompatNibClient(run.RunOptions{
		Hooks:             sofahooks.SofaRunHooks{},
		RelayPublisher:    pub,
		TaskDispatcher:    disp,
		BlobStore:         h.blobStore,
		BundleCacheRoot:   filepath.Join(t.TempDir(), "async-dispatch-bundles"),
		NodeController:    nodeCtrl,
		MergeController:   h.mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: h.opActor},
		ConfigManager:     h.cfgMgr,
		EventPublisher:    h.events,
		ReminderScheduler: h.remSched,
		GitAdapter:        h.gitAdapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
	}))
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)
}

// bindLocalDispatcher wires the production dispatcher to the harness adapters and binds its
// callbacks to the rebuilt actor, so a test can observe the real dispatch/fence path.
func bindLocalDispatcher(t *testing.T, h *runHarness, pub *relayAsyncPublisher, nodeCtrl run.NodeController) *run.DefaultTaskDispatcher {
	t.Helper()
	invoker := &run.LocalRunCallbackInvoker{}
	disp := run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
		GitAdapter:       h.gitAdapter,
		ConfigManager:    h.cfgMgr,
		ActionDispatcher: h.actionDisp,
		ProcessLister:    h.procLister,
		Callbacks:        invoker,
		Clock:            h.clock.Now,
	})
	h.useAsyncTaskDispatcher(t, pub, nodeCtrl, disp)
	invoker.Actor = h.runActor
	return disp
}

// captureTaskDispatcher records dispatched work and lets the test answer it. A published base
// anchor is acknowledged inline (it is never the subject of a test here) while every other Git
// operation stays pending until the test replies, which is exactly the suspended state a slow
// remote produces.
type captureTaskDispatcher struct {
	mu         sync.Mutex
	invoker    run.RunCallbackInvoker
	autoAnchor bool
	// holdWorkPromotions keeps work promotion/reconcile ops suspended so a test can drive the
	// ref-scoped state machine (lost callback, ls-remote convergence) explicitly.
	holdWorkPromotions bool
	git                []run.GitTaskRequest
	afters             []run.AfterStepTaskRequest
	polls              []run.TrapPollTaskRequest
}

func (d *captureTaskDispatcher) DispatchGitOp(ctx context.Context, req run.GitTaskRequest) {
	d.mu.Lock()
	d.git = append(d.git, req)
	auto := d.autoAnchor && (req.Kind == run.GitOpPublishAnchor ||
		(!d.holdWorkPromotions &&
			(req.Kind == run.GitOpPublishWorkPromotion || req.Kind == run.GitOpReconcileWorkPromotion)))
	invoker := d.invoker
	d.mu.Unlock()
	if !auto || invoker == nil {
		return
	}
	_, _ = invoker.InvokeOnGitTaskResult(context.WithoutCancel(ctx), req.RunID, &run.GitTaskResultReq{
		RunID:       req.RunID,
		NodeAddr:    req.NodeAddr,
		Kind:        req.Kind,
		Token:       req.Token,
		Ref:         req.Ref,
		BaseSHA:     req.BaseSHA,
		ResolvedSHA: req.BaseSHA,
		OccurredAt:  time.Now().UTC(),
	})
}

func (d *captureTaskDispatcher) DispatchAfterStep(_ context.Context, req run.AfterStepTaskRequest) {
	d.mu.Lock()
	d.afters = append(d.afters, req)
	d.mu.Unlock()
}

func (d *captureTaskDispatcher) DispatchTrapPoll(_ context.Context, req run.TrapPollTaskRequest) {
	// The production dispatcher selects a worker and stamps its process id on the wire request
	// before the poll leaves; the daemon rejects an unstamped request.
	req.Req.ProcessID = "proc-async-1"
	d.mu.Lock()
	d.polls = append(d.polls, req)
	d.mu.Unlock()
}

func (d *captureTaskDispatcher) gitTasks() []run.GitTaskRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]run.GitTaskRequest(nil), d.git...)
}

func (d *captureTaskDispatcher) trapPolls() []run.TrapPollTaskRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]run.TrapPollTaskRequest(nil), d.polls...)
}

// TestRunActor_AsyncPendingGitOpKeepsNodePendingAndNeverPersistsPlaintextSecrets covers the core
// suspension contract: while the mandatory `sofa/base` anchor is still in flight the node stays
// PENDING (never QUEUED_SLOT, never dispatched), a sibling with a fast anchor proceeds, and the
// persisted state carries only the credential key, never the resolved secret.
func TestRunActor_AsyncPendingGitOpKeepsNodePendingAndNeverPersistsPlaintextSecrets(t *testing.T) {
	t.Parallel()
	const plaintext = "ghp_super_secret_123"
	h := newRunHarness(t, "run-async-anchor")
	h.cfgMgr.values["GH_PAT"] = plaintext
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": asyncAnchorPlan,
	})

	hold := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(hold) })
	h.gitAdapter.anchorHold = func(_, targetBranch string) (chan struct{}, bool) {
		if strings.Contains(targetBranch, "worker_slow") {
			return hold, true
		}
		return nil, false
	}

	pub := &relayAsyncPublisher{}
	bindLocalDispatcher(t, h, pub, nil)

	startResp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted, startResp.ErrorMessage)

	// Drive passes until the fast sibling is dispatched; the slow anchor stays blocked throughout.
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "anchor_progress")
		persisted := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "worker.slow")
		require.NotEqual(t, string(node.StatusQueuedSlot), persisted["status"],
			"a node whose base anchor is still unpublished must never enter QUEUED_SLOT")
		return h.nodeCtrl.snapshot(h.runID, "worker.fast").startCalls > 0
	}, 10*time.Second, 2*time.Millisecond, "the fast sibling must be dispatched while the slow anchor is in flight")

	slowPersisted := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "worker.slow")
	assert.Equal(t, string(node.StatusPending), slowPersisted["status"],
		"the node suspended on its anchor publication must stay PENDING")
	pending, ok := slowPersisted["pending_git_op"].(map[string]any)
	require.True(t, ok, "the suspension must be persisted so a restart can resume it")
	assert.Equal(t, string(run.GitOpPublishAnchor), pending["kind"])
	assert.Equal(t, "GH_PAT", pending["token_ref"], "only the credential key may be persisted")
	assert.NotContains(t, pending, "token_value")
	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, "worker.slow").startCalls,
		"an unanchored node must never be dispatched")

	rawState := persistJSON(t, h.runSM)
	assert.NotContains(t, rawState, plaintext,
		"the resolved credential must never reach the persisted run state")

	// The publication lands: the callback resumes the pass and the node is finally dispatched.
	release.Do(func() { close(hold) })
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "anchor_done")
		return h.nodeCtrl.snapshot(h.runID, "worker.slow").startCalls > 0
	}, 10*time.Second, 2*time.Millisecond, "OnGitTaskResult must resume the suspended dispatch")

	settled := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "worker.slow")
	assert.NotContains(t, settled, "pending_git_op", "the answered operation must be cleared")
	assert.Equal(t, true, settled["base_anchor_published"])
	assert.NotContains(t, persistJSON(t, h.runSM), plaintext)
}

const asyncAnchorPlan = `
source "project" {
  url       = "https://github.com/example/sofa.git"
  branch    = "main"
  token_ref = "GH_PAT"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "slow" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Slow"
}

worker "fast" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Fast"
}
`

// TestRunActor_ZeroCandidateMergeWaitsForAsyncAnchorBeforeSucceeding pins the 0-candidate gate: a
// merge that has nothing to integrate still must not converge before its anchor is durable,
// otherwise the published `work_branch` would point at a commit nothing keeps alive.
func TestRunActor_ZeroCandidateMergeWaitsForAsyncAnchorBeforeSucceeding(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-async-merge")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": asyncZeroCandidatePlan,
	})

	hold := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(hold) })
	h.gitAdapter.anchorHold = func(_, targetBranch string) (chan struct{}, bool) {
		if strings.Contains(targetBranch, "merge_integrate") {
			return hold, true
		}
		return nil, false
	}

	pub := &relayAsyncPublisher{}
	bindLocalDispatcher(t, h, pub, nil)

	startResp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted, startResp.ErrorMessage)
	assert.NotEqual(t, run.RunStatusSucceeded, startResp.Status,
		"a zero-candidate merge must not converge while its anchor is unpublished")

	h.pumpAsync(t, "merge_anchor")
	mergeRec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "merge.integrate")
	assert.Equal(t, string(node.StatusPending), mergeRec["status"])
	assert.NotContains(t, mergeRec, "base_anchor_published")
	pending, ok := mergeRec["pending_git_op"].(map[string]any)
	require.True(t, ok, "the merge suspension must be persisted")
	assert.Equal(t, string(run.GitOpPublishAnchor), pending["kind"])

	release.Do(func() { close(hold) })
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "merge_anchor_done")
		state := loadPersistedRunStateMap(t, h.runSM)
		rec := persistedNodeRecord(t, state, "merge.integrate")
		return rec["status"] == string(node.StatusSucceeded)
	}, 10*time.Second, 2*time.Millisecond,
		"the zero-candidate merge must converge once BaseAnchorPublished is latched")

	settled := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "merge.integrate")
	assert.Equal(t, true, settled["base_anchor_published"])
	assert.NotContains(t, settled, "pending_git_op")
}

const asyncZeroCandidatePlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

dynamic_worker "checks" {
  workers = [
    for item_key, item_value in tomap({}) : {
      name          = item_key
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Run ${item_key}"
    }
  ]
}

merge "integrate" {
  upstream = source.project
  sources  = dynamic_worker.checks
}

output "merged" {
  value = merge.integrate.work_branch
}
`

// TestRunActor_NonEmptyMergeWaitsForAsyncAnchorBeforeEnqueueing pins issue #20: a merge with real
// candidates publishes its own `sofa/base` anchor before streaming them to MergeActor. Because that
// publication is asynchronous under a TaskDispatcher, the pass must park instead of enqueueing a
// candidate whose `BasedSource` ref does not exist on the remote yet.
func TestRunActor_NonEmptyMergeWaitsForAsyncAnchorBeforeEnqueueing(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-async-merge-enqueue")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": asyncNonEmptyMergePlan,
	})

	hold := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(hold) })
	h.gitAdapter.anchorHold = func(_, targetBranch string) (chan struct{}, bool) {
		if strings.Contains(targetBranch, "merge_integrate") {
			return hold, true
		}
		return nil, false
	}

	pub := &relayAsyncPublisher{}
	bindLocalDispatcher(t, h, pub, nil)

	startResp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted, startResp.ErrorMessage)

	require.Eventually(t, func() bool {
		h.pumpAsync(t, "worker_anchor")
		return h.nodeCtrl.snapshot(h.runID, "worker.a").startCalls > 0
	}, 10*time.Second, 2*time.Millisecond, "the worker must be dispatched once its anchor is published")

	h.completeNode(t, "worker.a", git.WorkBranchName(h.runID, "worker.a"), shaW1, nil)

	// The merge pass reaches ensureBaseAnchorLocked and queues its own PublishAnchor, which the hold
	// keeps in flight. No candidate may leave for MergeActor during that window.
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "merge_anchor")
		rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "merge.integrate")
		pending, ok := rec["pending_git_op"].(map[string]any)
		return ok && pending["kind"] == string(run.GitOpPublishAnchor)
	}, 10*time.Second, 2*time.Millisecond,
		"the non-empty merge must suspend on its async anchor publication")
	assert.NotEqual(t, true,
		persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "merge.integrate")["base_anchor_published"])
	assert.Zero(t, h.mergeCtrl.enqueueCallCount(),
		"a candidate must never be enqueued before the merge base anchor is published")

	release.Do(func() { close(hold) })
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "merge_anchor_done")
		return h.mergeCtrl.enqueueCallCount() > 0
	}, 10*time.Second, 2*time.Millisecond,
		"OnGitTaskResult must resume the parked merge and enqueue its candidate")

	enqueued := h.mergeCtrl.enqueuedSnapshots()
	require.NotEmpty(t, enqueued)
	assert.Equal(t, git.BaseBranchName(h.runID, "merge.integrate"), enqueued[0].BasedSource,
		"the candidate must clone from the published sofa/base anchor")
}

const asyncNonEmptyMergePlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.a]
}
`

// TestRunActor_SerializedWorkerResolvesInitialBaseSHAAsync pins the rolling-chain half: a
// branch-only upstream has no commit SHA, so the coordinator must suspend (never expand) until the
// out-of-turn resolution lands, and only then may slice 0 be materialized.
func TestRunActor_SerializedWorkerResolvesInitialBaseSHAAsync(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-async-serialized")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": asyncSerializedPlan,
	})

	pub := &relayAsyncPublisher{}
	disp := &captureTaskDispatcher{autoAnchor: true}
	h.useAsyncTaskDispatcher(t, pub, nil, disp)
	disp.invoker = &run.LocalRunCallbackInvoker{Actor: h.runActor}

	startResp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted, startResp.ErrorMessage)

	coord := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "serialized_worker.chain")
	assert.NotEqual(t, true, coord["dynamic_expanded"],
		"the chain must not expand onto an unresolved initial baseline")
	assert.NotContains(t, coord, "initial_base_sha")
	pending, ok := coord["pending_git_op"].(map[string]any)
	require.True(t, ok, "the initial resolution must be recorded as a pending operation")
	assert.Equal(t, string(run.GitOpResolveInitialRef), pending["kind"])
	_, instanceExists := loadPersistedRunStateMap(t, h.runSM)["nodes"].(map[string]any)["serialized_worker.chain[one]"]
	assert.False(t, instanceExists, "no slice may exist before the initial baseline is pinned")

	resp, err := h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:       h.runID,
		NodeAddr:    "serialized_worker.chain",
		Kind:        run.GitOpResolveInitialRef,
		Token:       pending["token"].(string),
		Ref:         pending["ref"].(string),
		ResolvedSHA: shaBase,
		OccurredAt:  time.Now().UTC(),
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)

	settled := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "serialized_worker.chain")
	assert.Equal(t, shaBase, settled["initial_base_sha"])

	require.Eventually(t, func() bool {
		h.pumpAsync(t, "initial_base_sha")
		rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "serialized_worker.chain")
		if rec["dynamic_expanded"] != true {
			return false
		}
		return h.nodeCtrl.snapshot(h.runID, "serialized_worker.chain[one]").startCalls > 0
	}, 10*time.Second, 2*time.Millisecond, "slice 0 must expand and dispatch after the async pin")
}

const asyncSerializedPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

serialized_worker "chain" {
  upstream = {
    source = source.project
    ref    = "release/v1"
  }

  workers = [
    {
      name          = "one"
      model         = "gpt-5"
      system_prompt = "One"
      prompt        = "Run one"
    },
    {
      name          = "two"
      model         = "gpt-5"
      system_prompt = "Two"
      prompt        = "Run two"
    },
  ]
}
`

// asyncFaultNodeController injects a transient transport failure for one node and completes another
// node re-entrantly: the success callback lands while the batch write-back is still pending, which
// is exactly the regression window the monotonic guard must close.
type asyncFaultNodeController struct {
	*fakeNodeController
	h              *runHarness
	t              *testing.T
	failAddr       string
	transientErr   error
	completeAddr   string
	completeSHA    string
	completeBranch string
}

func (c *asyncFaultNodeController) StartOrResume(ctx context.Context, runID, addr string, req *node.StartOrResumeReq) (*node.StartOrResumeResp, error) {
	if c.failAddr != "" && addr == c.failAddr {
		return nil, c.transientErr
	}
	resp, err := c.fakeNodeController.StartOrResume(ctx, runID, addr, req)
	if err != nil || c.completeAddr == "" || addr != c.completeAddr {
		return resp, err
	}
	c.h.completeNode(c.t, addr, c.completeBranch, c.completeSHA, nil)
	return resp, nil
}

// TestRunActor_ConcurrentDispatchesIsolateErrorsAndNeverRegressFastCompletedNode pins both halves of
// the concurrent fan-out: one node's transient RPC failure never cancels its neighbours (errgroup
// without cancellation), and a node that reported progress while its StartOrResume reply was still
// in flight keeps that progress instead of being rewritten back to QUEUED_SLOT.
func TestRunActor_ConcurrentDispatchesIsolateErrorsAndNeverRegressFastCompletedNode(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-async-batch")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": asyncBatchPlan,
	})
	ctrl := &asyncFaultNodeController{
		fakeNodeController: h.nodeCtrl,
		h:                  h,
		t:                  t,
		failAddr:           "worker.w01",
		transientErr:       errors.New("transient actor RPC failure"),
		completeAddr:       "worker.w02",
		completeSHA:        shaW1,
		completeBranch:     git.WorkBranchName(h.runID, "worker.w02"),
	}
	pub := &relayAsyncPublisher{}
	bindLocalDispatcher(t, h, pub, ctrl)

	startResp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted, startResp.ErrorMessage)

	require.Eventually(t, func() bool {
		h.pumpAsync(t, "batch_progress")
		state, ok := tryLoadPersistedRunStateMap(h.runSM)
		if !ok {
			return false
		}
		w01, ok := tryPersistedNodeRecord(state, "worker.w01")
		if !ok {
			return false
		}
		w02, ok := tryPersistedNodeRecord(state, "worker.w02")
		if !ok {
			return false
		}
		errMsg, _ := w01["error_message"].(string)
		return h.nodeCtrl.snapshot(h.runID, "worker.w03").startCalls > 0 &&
			h.nodeCtrl.snapshot(h.runID, "worker.w04").startCalls > 0 &&
			w01["status"] == string(node.StatusPending) &&
			strings.Contains(errMsg, "transient actor RPC failure") &&
			w02["status"] == string(node.StatusSucceeded)
	}, 10*time.Second, 2*time.Millisecond,
		"the transient failure of one node must never cancel the rest of the batch")

	state := loadPersistedRunStateMap(t, h.runSM)
	w02 := persistedNodeRecord(t, state, "worker.w02")
	assert.Equal(t, string(node.StatusSucceeded), w02["status"],
		"a node that reported SUCCEEDED before the write-back must never regress to QUEUED_SLOT")
	assert.Equal(t, shaW1, w02["commit_sha"])

	w01 := persistedNodeRecord(t, state, "worker.w01")
	assert.Equal(t, string(node.StatusPending), w01["status"],
		"a transient StartOrResume error returns the node to PENDING for the next pass")
	assert.Contains(t, w01["error_message"], "transient actor RPC failure")
	assert.NotEqual(t, string(run.RunStatusFailed), state["status"],
		"a transient dispatch failure must not fail the whole run")
}

const asyncBatchPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w01" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W01"
}

worker "w02" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W02"
}

worker "w03" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W03"
}

worker "w04" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W04"
}
`

// TestRunActor_AsyncTrapPollPersistsReplyAndWakes covers the trap half: the poll leaves through the
// dispatcher (the actor never calls the worker inline), and its reply is applied by the exported
// callback which persists the step and wakes the next pass instead of reconciling on the turn.
func TestRunActor_AsyncTrapPollPersistsReplyAndWakes(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-async-trap-poll")
	body := afterRunRoots + probeTrapRoots + strings.ReplaceAll(probeTrapWorkerTail, "%AFTER%", "[trap.probe.gate]")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": body,
	})
	pub := &relayAsyncPublisher{}
	disp := &captureTaskDispatcher{autoAnchor: true}
	h.useAsyncTaskDispatcher(t, pub, nil, disp)
	disp.invoker = &run.LocalRunCallbackInvoker{Actor: h.runActor}

	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "worker_start")
		return h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls > 0
	}, 10*time.Second, 2*time.Millisecond)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	var poll run.TrapPollTaskRequest
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "poll_tick")
		polls := disp.trapPolls()
		if len(polls) == 0 {
			return false
		}
		poll = polls[len(polls)-1]
		return true
	}, 10*time.Second, 2*time.Millisecond, "the poll must be dispatched through the TaskDispatcher")
	assert.Zero(t, h.actionDisp.pollCount(), "async mode must never poll the worker inline")

	reply := stampPollResponse(poll.Req, daemon.PollTrapResponse{State: "PASS"})
	resp, err := h.runActor.OnTrapPollResult(h.ctx, &run.TrapPollResultReq{
		RunID:        h.runID,
		HostNodeAddr: poll.HostNodeAddr,
		Epoch:        poll.Epoch,
		StepIndex:    poll.StepIndex,
		Token:        poll.Token,
		Reason:       "poll_result",
		Request:      poll.Req,
		Response:     &reply,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Accepted, resp.ErrorMessage)

	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusSucceeded)
	reasons := make([]string, 0, len(pub.wakeSnapshot()))
	for _, wake := range pub.wakeSnapshot() {
		reasons = append(reasons, wake.Reason)
	}
	assert.Contains(t, reasons, "trap_poll", "the applied poll must wake the next plan pass")
}

// TestRunActor_AsyncTrapAnswerPersistsFallbackAdvancingWithTaskDispatcher pins the trap-answer half
// in dispatcher mode: answering a human trap card persists the rework guard and the answer itself,
// and the actor never advances or resets a node on the callback turn.
func TestRunActor_AsyncTrapAnswerPersistsFallbackAdvancingWithTaskDispatcher(t *testing.T) {
	t.Parallel()
	humanTrap := `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label = "Reject"
  }

  rework "revise" {
    on          = ["reject"]
    max_reworks = 2
    target      = "caller"
  }
}
`
	pub := &relayAsyncPublisher{}
	h := newRunHarness(t, "run-111-async-trap-answer")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": strings.NewReplacer("%TRAP%", "human", "%NAME%", "review").
			Replace(selfReworkRoots(humanTrap)),
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	disp := &captureTaskDispatcher{autoAnchor: true}
	h.useAsyncTaskDispatcher(t, pub, nil, disp)
	disp.invoker = &run.LocalRunCallbackInvoker{Actor: h.runActor}

	sliceOne := serializedAddr("one")
	h.completeNode(t, sliceOne, git.WorkBranchName(h.runID, sliceOne), shaW1, nil)
	h.pumpAsync(t, "node_event")
	awaitAfterStepStatus(t, h, sliceOne, 0, node.StatusWaitingHuman)
	require.NotNil(t, pendingTrapCard(h, sliceOne))

	advanceBefore := len(h.nodeCtrl.snapshot(h.runID, sliceOne).advanceCalls)
	resp, err := answerTrap(t, h, sliceOne, "review", "reject", "please split the commit", "revise")
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)

	assert.Contains(t, persistedFallbackResetAddrs(t, h, sliceOne), serializedAddr("two"),
		"the answered card must persist the rework guard for the rolling suffix")
	reworkKey := sliceOne + "|trap.human.review|revise"
	assert.Equal(t, 1, persistedTrapReworkCounts(t, h, sliceOne)[reworkKey],
		"the answered card must persist the rework budget")
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceOne).advanceCalls, advanceBefore,
		"an async callback must not advance the node inline")

	h.pumpAsync(t, "trap_answer")
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceOne).advanceCalls, advanceBefore+1,
		"the persisted guard must advance the host exactly once on the next pass")
}

func tryLoadPersistedRunStateMap(sm *memoryStateManager) (map[string]any, bool) {
	var state map[string]any
	if err := sm.Get(context.Background(), "run_actor_v1", &state); err != nil {
		return nil, false
	}
	return state, true
}

func tryPersistedNodeRecord(state map[string]any, addr string) (map[string]any, bool) {
	nodes, ok := state["nodes"].(map[string]any)
	if !ok {
		return nil, false
	}
	rec, ok := nodes[addr].(map[string]any)
	return rec, ok
}
