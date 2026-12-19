package run_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const wakeTestHCL = `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}

worker "w2" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W2"
}
`

type refusingWakeController struct {
	*fakeNodeController
	mu      sync.Mutex
	refuse  bool
	calls   int
	wakeErr error
}

func (c *refusingWakeController) setRefuse(refuse bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refuse = refuse
}

func (c *refusingWakeController) EnqueueInterjection(ctx context.Context, runID, addr string, req *run.EnqueueInterjectionReq) (*run.EnqueueInterjectionResp, error) {
	c.mu.Lock()
	c.calls++
	refuse := c.refuse
	wakeErr := c.wakeErr
	c.mu.Unlock()
	if refuse {
		if wakeErr != nil {
			return nil, wakeErr
		}
		return &run.EnqueueInterjectionResp{}, nil
	}
	return c.fakeNodeController.EnqueueInterjection(ctx, runID, addr, req)
}

func wakeTestFailSibling(t *testing.T, h *runHarness, addr string) {
	t.Helper()
	rec := h.nodeCtrl.snapshot(h.runID, addr)
	h.nodeCtrl.mu.Lock()
	h.nodeCtrl.getOrInit(h.runID, addr).status = run.StatusFailed
	h.nodeCtrl.mu.Unlock()
	_, err := h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID:        h.runID,
		NodeAddr:     addr,
		Epoch:        rec.epoch,
		Status:       run.StatusFailed,
		ErrorMessage: "worker crashed",
		OccurredAt:   time.Now().UTC(),
	})
	require.NoError(t, err)
}

// TestRunActor_WakeFailedNodeRefusalLeavesPersistedRunByteIdentical ports the refusal half of
// the retained wake coverage: when the target node refuses the wake, the authoritative Run
// document must remain byte-identical, and only a later accepted wake revives worker.w1 alone.
func TestRunActor_WakeFailedNodeRefusalLeavesPersistedRunByteIdentical(t *testing.T) {
	t.Parallel()
	var ctrl *refusingWakeController
	h := startAfterChainRunWithNodeController(t, "run-wake-refused-byte-identical", wakeTestHCL,
		func(f *fakeNodeController) run.NodeController {
			ctrl = &refusingWakeController{fakeNodeController: f, refuse: true, wakeErr: errors.New("node paused")}
			return ctrl
		})

	wakeTestFailSibling(t, h, "worker.w1")
	wakeTestFailSibling(t, h, "worker.w2")
	awaitRunStatus(t, h, run.RunStatusFailed)

	w1 := h.nodeCtrl.snapshot(h.runID, "worker.w1")
	before := persistedRunStateRaw(t, h)
	wake, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{
		NodeAddr: "worker.w1",
		Reason:   "retry w1",
		Epoch:    w1.epoch,
	})
	if err != nil {
		require.ErrorContains(t, err, "node paused")
	} else {
		assert.False(t, wake.Accepted)
	}
	assert.JSONEq(t, string(before), string(persistedRunStateRaw(t, h)),
		"a refused wake must leave the persisted Run state byte-identical")
	assert.Equal(t, run.RunStatusFailed, afterChainState(t, h).Status)
	assert.Equal(t, run.StatusFailed, h.nodeCtrl.snapshot(h.runID, "worker.w2").status)

	ctrl.setRefuse(false)
	accepted, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{
		NodeAddr: "worker.w1",
		Reason:   "retry w1",
		Epoch:    w1.epoch,
	})
	require.NoError(t, err)
	require.True(t, accepted.Accepted, "wake response: %+v", accepted)
	state := afterChainState(t, h)
	assert.Equal(t, run.RunStatusRunning, state.Status)
	assert.Empty(t, state.ErrorMessage)
	for _, n := range state.Nodes {
		if n.Address == "worker.w2" {
			assert.Equal(t, run.StatusFailed, n.Status, "a failed sibling must never be resurrected")
		}
	}
	assert.Equal(t, run.StatusFailed, h.nodeCtrl.snapshot(h.runID, "worker.w2").status)
	enqueued := fakeEnqueuedInterjections(h.nodeCtrl, h.runID, "worker.w1")
	require.Len(t, enqueued, 1)
	assert.Equal(t, "retry w1", enqueued[0].Message)
	assert.Empty(t, fakeEnqueuedInterjections(h.nodeCtrl, h.runID, "worker.w2"))
}

func TestRunActor_WakeFailedNodeRejectsDestructiveConversationClear(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-wake-clear-conversation", wakeTestHCL)
	wakeTestFailSibling(t, h, "worker.w1")
	awaitRunStatus(t, h, run.RunStatusFailed)

	before := persistedRunStateRaw(t, h)
	wake, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{
		NodeAddr:          "worker.w1",
		Reason:            "wipe it",
		ClearConversation: true,
	})
	require.NoError(t, err)
	assert.False(t, wake.Accepted)
	assert.Equal(t, run.ErrCodeInvalidInput, wake.ErrorCode)
	assert.Equal(t, string(before), string(persistedRunStateRaw(t, h)))
	assert.Empty(t, fakeEnqueuedInterjections(h.nodeCtrl, h.runID, "worker.w1"))
}

// TestRunActor_WakeFailedNodeRejectsStaleEpochAfterWorkerRestart covers the restart boundary:
// after a worker restarts and the targeted node advances past its failed epoch, a delayed
// failure event from the previous worker epoch must stay fenced and never mutate the Run.
func TestRunActor_WakeFailedNodeRejectsStaleEpochAfterWorkerRestart(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-wake-stale-worker-epoch", wakeTestHCL)
	wakeTestFailSibling(t, h, "worker.w1")
	wakeTestFailSibling(t, h, "worker.w2")
	awaitRunStatus(t, h, run.RunStatusFailed)

	w1 := h.nodeCtrl.snapshot(h.runID, "worker.w1")
	accepted, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{
		NodeAddr: "worker.w1",
		Reason:   "retry after restart",
		Epoch:    w1.epoch,
	})
	require.NoError(t, err)
	require.True(t, accepted.Accepted, "fresh epoch wake response: %+v", accepted)
	require.Greater(t, accepted.Epoch, w1.epoch)
	require.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status)

	before := persistedRunStateRaw(t, h)
	stale, err := h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID:        h.runID,
		NodeAddr:     "worker.w1",
		Epoch:        w1.epoch,
		Status:       run.StatusFailed,
		ErrorMessage: "redelivered failure from previous worker epoch",
		OccurredAt:   time.Now().UTC(),
	})
	require.NoError(t, err)
	assert.False(t, stale.Accepted, "a stale worker epoch event must be fenced")
	assert.True(t, stale.StaleEpoch)
	assert.Equal(t, string(before), string(persistedRunStateRaw(t, h)),
		"a stale worker epoch must not mutate the Run state")
	assert.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status)
	assert.Equal(t, run.StatusFailed, h.nodeCtrl.snapshot(h.runID, "worker.w2").status,
		"the failed sibling must stay failed across the target wake")
}
