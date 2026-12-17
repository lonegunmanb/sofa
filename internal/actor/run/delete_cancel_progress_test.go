package run_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	run "github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
)

// ctxCheckingStateManager mirrors Dapr's SaveStateTransactionally behavior: a transaction with an
// already-canceled context aborts without committing staged changes.
type ctxCheckingStateManager struct {
	*memoryStateManager
}

func (m *ctxCheckingStateManager) Save(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		m.Flush(context.Background())
		return err
	}
	return m.memoryStateManager.Save(ctx)
}

type cancelingBatchDeleteAdapter struct {
	*fakeGitAdapter
	cancel   context.CancelFunc
	mu       sync.Mutex
	received []string
}

func (g *cancelingBatchDeleteAdapter) DeleteRemoteBranches(
	_ context.Context, _ string, branches []string, _ git.AuthConfig,
) ([]string, error) {
	g.mu.Lock()
	g.received = slices.Clone(branches)
	g.mu.Unlock()
	g.cancel()
	if len(branches) == 0 {
		return nil, context.Canceled
	}
	return slices.Clone(branches[:1]), context.Canceled
}

func TestRunActorDeleteRunCallerCancelPersistsConfirmedProgress(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startSingleWorkerRun(t, "run-delete-cancel-progress")
		repo := "https://github.com/example/sofa.git"
		branches := []string{
			git.WorkBranchName(h.runID, "worker.alpha"),
			git.WorkBranchName(h.runID, "worker.beta"),
			git.WorkBranchName(h.runID, "worker.gamma"),
		}
		for i, branch := range branches {
			registerDeleteTestBranch(t, h, fmt.Sprintf("worker.n%d", i), repo, branch)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		adapter := &cancelingBatchDeleteAdapter{fakeGitAdapter: h.gitAdapter, cancel: cancel}
		h.rebindGitAdapter(t, adapter)
		h.runActor.SetStateManager(&ctxCheckingStateManager{memoryStateManager: h.runSM})

		resp, err := h.runActor.DeleteRun(ctx, &run.DeleteRunReq{NoWait: false})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.False(t, resp.Deleted)
		require.Len(t, resp.DeletedBranches, 1)
		confirmed := resp.DeletedBranches[0].Branch

		adapter.mu.Lock()
		received := slices.Clone(adapter.received)
		adapter.mu.Unlock()
		remaining := make([]string, 0, len(received)-1)
		for _, branch := range received {
			if branch != confirmed {
				remaining = append(remaining, branch)
			}
		}
		require.Len(t, remaining, len(received)-1)
		require.NotEmpty(t, remaining)

		// Reload from the durable store as a restarted actor would.
		h.rebuildColdRunActor(t)
		assert.ElementsMatch(t, remaining, ledgerBranchNames(t, h),
			"confirmed deletion progress must survive caller cancellation")
		assert.Equal(t, run.RunStatusRunning, runStatus(t, h))

		recorder := &batchDeleteFakeGitAdapter{fakeGitAdapter: h.gitAdapter, failCall: -1}
		h.rebindGitAdapter(t, recorder)
		retryResp, err := h.runActor.DeleteRun(context.Background(), &run.DeleteRunReq{NoWait: false})
		require.NoError(t, err)
		require.NotNil(t, retryResp)
		assert.True(t, retryResp.Deleted)
		assert.Equal(t, run.RunStatusDeleted, retryResp.Status)

		calls := recorder.batchCalls()
		require.Len(t, calls, 1)
		assert.ElementsMatch(t, remaining, calls[0].branches,
			"retry after restart must submit only unfinished branches")
		assert.NotContains(t, calls[0].branches, confirmed)
	})
}
