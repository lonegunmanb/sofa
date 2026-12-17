package run_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	run "github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
)

type batchDeleteCall struct {
	repoURL  string
	branches []string
}

type batchDeleteFakeGitAdapter struct {
	*fakeGitAdapter
	mu        sync.Mutex
	calls     []batchDeleteCall
	failCall  int
	failAfter int
}

func (g *batchDeleteFakeGitAdapter) DeleteRemoteBranches(
	_ context.Context, repoURL string, branches []string, _ git.AuthConfig,
) ([]string, error) {
	g.mu.Lock()
	callIndex := len(g.calls)
	g.calls = append(g.calls, batchDeleteCall{repoURL: repoURL, branches: slices.Clone(branches)})
	failCall, failAfter := g.failCall, g.failAfter
	g.mu.Unlock()

	if callIndex == failCall {
		if failAfter > len(branches) {
			failAfter = len(branches)
		}
		return slices.Clone(branches[:failAfter]), errors.New("simulated batch delete failure")
	}
	return slices.Clone(branches), nil
}

func (g *batchDeleteFakeGitAdapter) batchCalls() []batchDeleteCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]batchDeleteCall, 0, len(g.calls))
	for _, call := range g.calls {
		out = append(out, batchDeleteCall{repoURL: call.repoURL, branches: slices.Clone(call.branches)})
	}
	return out
}

type failOnBranchGitAdapter struct {
	*fakeGitAdapter
	failBranch string
}

func (g *failOnBranchGitAdapter) DeleteRemoteBranch(
	ctx context.Context, repoURL, remoteBranch string, auth git.AuthConfig,
) error {
	if remoteBranch == g.failBranch {
		return errors.New("simulated single branch delete failure")
	}
	return g.fakeGitAdapter.DeleteRemoteBranch(ctx, repoURL, remoteBranch, auth)
}

func registerDeleteTestBranch(t *testing.T, h *runHarness, nodeAddr, repoURL, branch string) {
	t.Helper()
	resp, err := h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
		RunID:    h.runID,
		NodeAddr: nodeAddr,
		Epoch:    1,
		RepoURL:  repoURL,
		Branch:   branch,
		BaseSHA:  shaBase,
		Kind:     git.KindWorkBranch,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.OK, resp.ErrorMessage)
}

func ledgerBranchNames(t *testing.T, h *runHarness) []string {
	t.Helper()
	state, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.NotNil(t, state)
	names := make([]string, 0, len(state.Ledger.Entries))
	for _, entry := range state.Ledger.Entries {
		names = append(names, entry.Branch)
	}
	slices.Sort(names)
	return names
}

func TestRunActorDeleteRunGroupsCleanupByRepository(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startSingleWorkerRun(t, "run-delete-group-repos")
		repoA := "https://github.com/example/sofa.git"
		repoB := "https://github.com/example/other.git"
		branchA1 := git.WorkBranchName(h.runID, "worker.a1")
		branchA2 := git.WorkBranchName(h.runID, "worker.a2")
		branchB1 := git.WorkBranchName(h.runID, "worker.b1")
		registerDeleteTestBranch(t, h, "worker.a1", repoA, branchA1)
		registerDeleteTestBranch(t, h, "worker.a2", repoA, branchA2)
		registerDeleteTestBranch(t, h, "worker.b1", repoB, branchB1)

		adapter := &batchDeleteFakeGitAdapter{fakeGitAdapter: h.gitAdapter, failCall: -1}
		h.rebindGitAdapter(t, adapter)
		stateBefore, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
		require.NoError(t, err)
		wantByRepo := make(map[string][]string)
		for _, entry := range stateBefore.Ledger.Entries {
			key := git.NormalizeRepoURL(entry.RepoURL)
			wantByRepo[key] = append(wantByRepo[key], entry.Branch)
		}
		for repo := range wantByRepo {
			slices.Sort(wantByRepo[repo])
		}
		resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{NoWait: true})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, run.RunStatusDeleting, resp.Status)
		awaitRunStatus(t, h, run.RunStatusDeleted)

		calls := adapter.batchCalls()
		require.Len(t, calls, len(wantByRepo), "each repository must receive one grouped batch call")
		gotByRepo := make(map[string][]string, len(calls))
		for _, call := range calls {
			key := git.NormalizeRepoURL(call.repoURL)
			require.NotContains(t, gotByRepo, key, "a repository must not be split across batch calls")
			branches := slices.Clone(call.branches)
			slices.Sort(branches)
			gotByRepo[key] = branches
		}
		assert.Equal(t, wantByRepo, gotByRepo)
	})
}

func TestRunActorDeleteRunPartialBatchFailurePrunesLedgerAndRetriesRemaining(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startSingleWorkerRun(t, "run-delete-partial-batch")
		repo := "https://github.com/example/sofa.git"
		branches := []string{
			git.WorkBranchName(h.runID, "worker.alpha"),
			git.WorkBranchName(h.runID, "worker.beta"),
			git.WorkBranchName(h.runID, "worker.gamma"),
		}
		for i, branch := range branches {
			registerDeleteTestBranch(t, h, fmt.Sprintf("worker.n%d", i), repo, branch)
		}

		adapter := &batchDeleteFakeGitAdapter{
			fakeGitAdapter: h.gitAdapter,
			failCall:       0,
		}
		before := ledgerBranchNames(t, h)
		require.GreaterOrEqual(t, len(before), 3)
		remaining := before[len(before)-1]
		adapter.failAfter = len(before) - 1
		h.rebindGitAdapter(t, adapter)

		resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{NoWait: true})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, run.RunStatusDeleting, resp.Status)

		awaitCondition(t, 10*time.Second, "partial-failure ledger pruning", func() bool {
			return slices.Equal(ledgerBranchNames(t, h), []string{remaining})
		})
		assert.Equal(t, run.RunStatusDeleting, runStatus(t, h))
		assert.True(t, h.remSched.isRegistered(run.DefaultDeleteReminderName))

		for i := 0; i < 200 && runStatus(t, h) != run.RunStatusDeleted; i++ {
			h.runActor.ReminderCall(run.DefaultDeleteReminderName, nil, "", "")
			time.Sleep(5 * time.Millisecond)
		}
		assert.Equal(t, run.RunStatusDeleted, runStatus(t, h))

		calls := adapter.batchCalls()
		require.Len(t, calls, 2)
		assert.Equal(t, before, calls[0].branches)
		assert.Equal(t, []string{remaining}, calls[1].branches,
			"the retry must only submit branches left in the ledger")
	})
}

func TestRunActorDeleteRunFallbackPartialFailurePrunesLedger(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startSingleWorkerRun(t, "run-delete-partial-fallback")
		repo := "https://github.com/example/sofa.git"
		branches := []string{
			git.WorkBranchName(h.runID, "worker.alpha"),
			git.WorkBranchName(h.runID, "worker.beta"),
			git.WorkBranchName(h.runID, "worker.gamma"),
		}
		for i, branch := range branches {
			registerDeleteTestBranch(t, h, fmt.Sprintf("worker.n%d", i), repo, branch)
		}

		adapter := &failOnBranchGitAdapter{fakeGitAdapter: h.gitAdapter, failBranch: branches[2]}
		h.rebindGitAdapter(t, adapter)

		resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{NoWait: true})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, run.RunStatusDeleting, resp.Status)

		awaitCondition(t, 10*time.Second, "fallback partial-failure ledger pruning", func() bool {
			return slices.Equal(ledgerBranchNames(t, h), branches[2:])
		})
		assert.Equal(t, run.RunStatusDeleting, runStatus(t, h))
	})
}

func TestRunActorDeleteRunRetryIgnoresStaleNodeSnapshotForPrunedBranch(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		var ctrl *branchReportingNodeController
		h := newRunHarnessWithNodeController(t, "run-delete-stale-node-snapshot",
			func(base *fakeNodeController) run.NodeController {
				ctrl = newBranchReportingNodeController(base)
				return ctrl
			})
		meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
			"main.sofa.hcl": runEventsRoots + `
worker "build" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Build"
}
`,
		})
		startResp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
			RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
		})
		require.NoError(t, err)
		require.Equal(t, run.RunStatusRunning, startResp.Status)

		repo := "https://github.com/example/sofa.git"
		checkpoint := git.CheckpointBranchName(h.runID, "worker.build", 1)
		work := git.WorkBranchName(h.runID, "worker.build")
		registerNodeOwnedBranch(t, h, repo, checkpoint, git.KindCheckpointBranch)
		registerNodeOwnedBranch(t, h, repo, work, git.KindWorkBranch)

		before := ledgerBranchNames(t, h)
		require.Contains(t, before, checkpoint)
		adapter := &batchDeleteFakeGitAdapter{
			fakeGitAdapter: h.gitAdapter,
			failCall:       0,
			failAfter:      len(before) - 1,
		}
		rebindDeleteGitAdapterAndController(t, h, adapter, ctrl)

		resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{NoWait: true})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, run.RunStatusDeleting, resp.Status)
		awaitCondition(t, 10*time.Second, "the first partial delete to prune confirmed branches", func() bool {
			return slices.Equal(ledgerBranchNames(t, h), []string{before[len(before)-1]})
		})
		remaining := []string{before[len(before)-1]}

		// The node never learned which branches the failed attempt already deleted, so its stale
		// snapshot still advertises the pruned checkpoint alongside the remaining branch.
		entries := make([]node.RefEntry, 0, len(before))
		for _, branch := range before {
			kind := node.RefKindWork
			if branch == checkpoint {
				kind = node.RefKindCheckpoint
			}
			entries = append(entries, node.RefEntry{
				RepoURL: repo, Branch: branch, BaseSHA: shaBase, Kind: kind,
				OwnerNode: "worker.build", Epoch: 1, Registered: true,
			})
		}
		ctrl.report("worker.build", entries...)

		for i := 0; i < 200 && runStatus(t, h) != run.RunStatusDeleted; i++ {
			h.runActor.ReminderCall(run.DefaultDeleteReminderName, nil, "", "")
			time.Sleep(5 * time.Millisecond)
		}
		require.Equal(t, run.RunStatusDeleted, runStatus(t, h))
		calls := adapter.batchCalls()
		require.Len(t, calls, 2)
		assert.Equal(t, remaining, calls[1].branches,
			"a retry must not resubmit a branch already confirmed deleted from a stale node snapshot")
	})
}

func registerNodeOwnedBranch(t *testing.T, h *runHarness, repoURL, branch string, kind git.BranchKind) {
	t.Helper()
	resp, err := h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
		RunID:    h.runID,
		NodeAddr: "worker.build",
		Epoch:    1,
		RepoURL:  repoURL,
		Branch:   branch,
		BaseSHA:  shaBase,
		Kind:     kind,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.OK, resp.ErrorMessage)
}

func rebindDeleteGitAdapterAndController(
	t *testing.T, h *runHarness, adapter git.Adapter, ctrl run.NodeController,
) {
	t.Helper()
	fresh := run.NewRunActor(withCompatNibClient(run.RunOptions{
		Hooks:             sofahooks.SofaRunHooks{},
		BlobStore:         h.blobStore,
		BundleCacheRoot:   filepath.Join(t.TempDir(), "delete-rebound-bundles"),
		NodeController:    ctrl,
		MergeController:   h.mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: h.opActor},
		ConfigManager:     h.cfgMgr,
		EventPublisher:    h.events,
		ReminderScheduler: h.remSched,
		GitAdapter:        adapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
	}))
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)
}
