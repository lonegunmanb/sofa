package run_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/require"
)

// TestRunActor_DeleteWinsOverConcurrentReconcileFailure pins the delete/reconcile race: a
// reconcile pass that was already in flight when the operator deleted the run must never
// overwrite the durable DELETED tombstone with FAILED when its anchor push fails.
func TestRunActor_DeleteWinsOverConcurrentReconcileFailure(t *testing.T) {
	t.Parallel()
	h := newRunHarnessWithNodeController(t, "run-delete-reconcile-race", nil)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": afterRunRoots + strings.ReplaceAll(probeTrapWorkerTail, "%AFTER%", "[]"),
	})

	anchorStarted := make(chan struct{})
	hold := make(chan struct{})
	var startedOnce sync.Once
	h.gitAdapter.anchorHold = func(_, targetBranch string) (chan struct{}, bool) {
		if strings.Contains(targetBranch, "worker_w1") {
			startedOnce.Do(func() { close(anchorStarted) })
			return hold, true
		}
		return nil, false
	}

	startDone := make(chan error, 1)
	go func() {
		_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
			RunID:       h.runID,
			PlanBlobKey: meta.Key,
			PlanSHA256:  meta.SHA256,
		})
		startDone <- err
	}()

	select {
	case <-anchorStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("reconcile did not reach the worker base anchor")
	}

	_, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)

	h.gitAdapter.mu.Lock()
	h.gitAdapter.anchorErr = errors.New("anchor failed after delete")
	h.gitAdapter.mu.Unlock()
	close(hold)

	require.NoError(t, <-startDone)
	st := afterChainState(t, h)
	require.Equal(t, run.RunStatusDeleted, st.Status,
		"a late reconcile failure must not overwrite the DELETED tombstone")
}
