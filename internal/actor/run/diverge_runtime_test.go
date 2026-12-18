package run_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type divergeRuntimeNibClient struct {
	mu        sync.Mutex
	specs     []model.TaskSpec
	terminals map[string]task.TerminalReceipt
	acks      []task.AckTaskTerminalReq
	onAck     func(string)
}

func newDivergeRuntimeNibClient() *divergeRuntimeNibClient {
	return &divergeRuntimeNibClient{terminals: make(map[string]task.TerminalReceipt)}
}

func (c *divergeRuntimeNibClient) SubmitTask(
	_ context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions,
) (*task.SubmitTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.specs = append(c.specs, spec)
	return &task.SubmitTaskResp{
		Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation,
		Status: model.TaskStatusRunning,
	}, nil
}

func (c *divergeRuntimeNibClient) GetTask(
	_ context.Context, taskID string, generation uint64,
) (*task.GetTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if receipt, ok := c.terminals[taskID]; ok {
		return &task.GetTaskResp{Found: true, Generation: generation, Status: receipt.Status, Terminal: &receipt}, nil
	}
	return &task.GetTaskResp{Found: true, Generation: generation, Status: model.TaskStatusRunning}, nil
}

func (c *divergeRuntimeNibClient) PauseTask(context.Context, task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Accepted: true}, nil
}

func (c *divergeRuntimeNibClient) ResumeTask(context.Context, task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return &task.ResumeTaskResp{Accepted: true}, nil
}

func (c *divergeRuntimeNibClient) CancelTask(context.Context, task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return &task.CancelTaskResp{Accepted: true}, nil
}

func (c *divergeRuntimeNibClient) AckTaskTerminal(
	_ context.Context, req task.AckTaskTerminalReq,
) (*task.AckTaskTerminalResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.acks = append(c.acks, req)
	if c.onAck != nil {
		c.onAck(req.TaskID)
	}
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func (c *divergeRuntimeNibClient) markSucceeded(taskID string, generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.terminals[taskID] = task.TerminalReceipt{
		TaskID: taskID, Generation: generation, Status: model.TaskStatusSucceeded,
		OutcomeDigest: "digest-" + taskID, FinishedAt: time.Date(2026, 12, 17, 12, 30, 0, 0, time.UTC),
	}
}

func (c *divergeRuntimeNibClient) snapshot() ([]model.TaskSpec, []task.AckTaskTerminalReq) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]model.TaskSpec(nil), c.specs...), append([]task.AckTaskTerminalReq(nil), c.acks...)
}

type divergeOrderGit struct {
	*fakeGitAdapter
	record func(string)
}

func (g *divergeOrderGit) AnchorBranchAtCommit(
	ctx context.Context,
	repoURL, commitSHA, targetBranch, expectedOldSHA string,
	auth git.AuthConfig,
) error {
	if strings.HasPrefix(targetBranch, "sofa/work/") {
		g.record("promote:" + commitSHA)
	}
	return g.fakeGitAdapter.AnchorBranchAtCommit(ctx, repoURL, commitSHA, targetBranch, expectedOldSHA, auth)
}

func TestRunActor_DivergeRuntimeSubmitsAdoptsAndPromotesBestCandidate(t *testing.T) {
	t.Parallel()
	const runID = "run-diverge-runtime"
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	client := newDivergeRuntimeNibClient()
	var orderMu sync.Mutex
	var order []string
	record := func(event string) {
		orderMu.Lock()
		order = append(order, event)
		orderMu.Unlock()
	}
	client.onAck = func(taskID string) { record("ack:" + taskID) }
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.Clock = func() time.Time { return now }
		opts.NibBridge = run.NewNibTaskBridge(client, func() time.Time { return now })
		opts.GitAdapter = &divergeOrderGit{fakeGitAdapter: opts.GitAdapter.(*fakeGitAdapter), record: record}
	})

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan(),
	})
	reusedBranch := git.WorkBranchName(runID, "worker.plan")
	reusedAnchor := git.BaseBranchName(runID, "worker.plan")
	startResp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		Lineage: &run.DivergeLineage{
			ParentRunID: "run-parent", DivergedFromNode: "worker.impl", BaseMode: "work_head",
		},
		SeededNodes: map[string]run.SeededNodeSpec{
			"worker.plan": {
				Status: node.StatusSucceeded, BasedSource: "main", BaseSHA: shaBase,
				RepoURL: divergeRepoURL, WorkBranch: reusedBranch, CommitSHA: shaW1,
				ReusedFrom: &node.ReusedNodeOrigin{SourceRunID: "run-parent", SourceEpoch: 1},
			},
		},
		SeededLedgerEntries: []git.BranchEntry{
			{RepoURL: divergeRepoURL, Branch: reusedBranch, BaseSHA: shaBase, Kind: git.KindWorkBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
			{RepoURL: divergeRepoURL, Branch: reusedAnchor, BaseSHA: shaBase, Kind: git.KindBaseBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
		},
		PinnedNodeBases: map[string]run.PinnedBaseSpec{
			"worker.impl": {RepoURL: divergeRepoURL, BasedSource: reusedBranch, BaseSHA: shaW1},
		},
		DivergeCandidates: []run.DivergeCandidateSpec{
			{NodeAddr: "worker.impl", CandidateID: "cand-a", Priority: 10},
			{NodeAddr: "worker.impl", CandidateID: "cand-b", Priority: 20},
		},
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted, startResp.ErrorMessage)

	specs, _ := client.snapshot()
	require.Len(t, specs, 2, "RunActor must submit one independent TaskSpec per Diverge candidate")
	assert.NotEqual(t, specs[0].Owner.SubID, specs[1].Owner.SubID)
	assert.NotEqual(t, specs[0].TaskID, specs[1].TaskID)
	assert.Contains(t, specs[0].Owner.SubID, ":diverge:")
	assert.Contains(t, specs[1].Owner.SubID, ":diverge:")

	commits := map[string]string{"cand-a": shaW1, "cand-b": shaW2}
	for _, spec := range specs {
		candidate := ""
		for _, id := range []string{"cand-a", "cand-b"} {
			if strings.HasSuffix(spec.Owner.SubID, ":diverge:"+id) {
				candidate = id
			}
		}
		require.NotEmpty(t, candidate)
		candAddr := "worker.impl:diverge:" + candidate
		_, eventErr := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID: runID, NodeAddr: candAddr, Epoch: 1, Status: node.StatusSucceeded,
			Outcome: &runner.NodeOutcome{
				Status: runner.StatusSucceeded, WorkBranch: "candidate/" + candidate,
				CommitSHA: commits[candidate],
			},
		})
		require.NoError(t, eventErr)
		client.markSucceeded(spec.TaskID, spec.Generation)
	}

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "diverge_terminal"})
	require.NoError(t, err)

	_, acks := client.snapshot()
	require.Len(t, acks, 2, "both candidate terminal receipts must be acknowledged after adoption")
	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	var parent *run.NodeRunSummary
	for i := range state.Nodes {
		if state.Nodes[i].CanonicalAddress == "worker.impl" {
			parent = &state.Nodes[i]
		}
	}
	require.NotNil(t, parent)
	assert.Equal(t, node.StatusSucceeded, parent.Status)
	assert.Equal(t, shaW2, parent.CommitSHA, "the higher-priority candidate must win")

	implBranch := git.WorkBranchName(runID, "worker.impl")
	expectedAnchor := divergeRepoURL + "\x00" + implBranch + "\x00" + shaW2
	assert.Contains(t, h.gitAdapter.anchored(), expectedAnchor,
		"the selected candidate commit must be promoted to the parent shared work ref")
	orderMu.Lock()
	sequence := append([]string(nil), order...)
	orderMu.Unlock()
	ackIndex, promoteIndex := -1, -1
	for i, event := range sequence {
		if strings.HasPrefix(event, "ack:") {
			ackIndex = i
		}
		if event == "promote:"+shaW2 {
			promoteIndex = i
		}
	}
	require.NotEqual(t, -1, ackIndex, "candidate terminal receipts must be acknowledged")
	require.Greater(t, promoteIndex, ackIndex,
		"work promotion must wait until candidate terminal receipts are adopted and acknowledged")
}
