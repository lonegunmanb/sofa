package run

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

type issue178QC001WorkerClient struct {
	issue178CompletedTaskClient
	cancelCalls int
}

func (c *issue178QC001WorkerClient) CancelTask(_ context.Context, _ task.CancelTaskReq) (*task.CancelTaskResp, error) {
	c.cancelCalls++
	if c.cancelCalls == 1 {
		return nil, context.DeadlineExceeded
	}
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (c *issue178QC001WorkerClient) SubmitTask(_ context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	return &task.SubmitTaskResp{
		Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation, Status: model.TaskStatusRunning,
	}, nil
}

func (c *issue178QC001WorkerClient) ResumeTask(_ context.Context, _ task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return &task.ResumeTaskResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func TestIssue178QC001ForcedPauseReminderDoesNotRedispatchGit(t *testing.T) {
	_, store, dispatcher, relay, oldResult := issue178SetupGit(t, true, issue178FixedClock)
	oldToken := oldResult.Token
	require.NotEmpty(t, oldToken)

	const live = "worker.other"
	st := probeLoadState(t, store)
	st.Nodes[live] = &nodeStateRecord{
		Address: live, CanonicalAddress: live, Kind: "worker", Status: StatusRunning,
		CurrentEpoch: 1, Generation: 1,
		TaskID: nibTaskID(st.RunID, live, NibTaskRoleWorker, 1),
	}
	store.seed(t, runStateKey, st)

	client := &issue178QC001WorkerClient{}
	a := newProbeRunActor(t, st.RunID, store, RunOptions{
		Clock: issue178FixedClock, Hooks: substrateHooks{}, NibClient: client,
		TaskDispatcher: dispatcher, RelayPublisher: relay,
	})
	a.cachedArchive = &plan.LoadedArchive{Plan: substratePlan(t, substrateWorkerNode(issue178Worker), substrateWorkerNode(live))}
	require.Len(t, dispatcher.git, 1, "the initial promotion read for worker A is in flight")

	_, err := a.PauseRun(t.Context(), &PauseRunReq{Immediate: true})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, 1, client.cancelCalls)
	before := probeLoadState(t, store)
	require.Equal(t, RunStatusPausing, before.Status)
	require.True(t, before.ForcePause)
	require.Nil(t, before.Nodes[issue178Worker].PendingGitOp, "the forced pause must fence worker A's in-flight token")

	parked := issue178Reminder(t, a, store)
	require.Equal(t, RunStatusPaused, parked.Status)
	require.Equal(t, 2, client.cancelCalls)
	require.Nil(t, parked.Nodes[issue178Worker].PendingGitOp)
	require.Len(t, dispatcher.git, 1, "the reminder that settles PAUSED must not plan or dispatch promotion Git work")

	wakes := relay.wakeReasons()
	late, err := a.OnGitTaskResult(t.Context(), &oldResult)
	require.NoError(t, err)
	require.NotNil(t, late)
	require.False(t, late.Accepted)
	require.True(t, late.IgnoredStale)
	require.Equal(t, RunStatusPaused, late.RunStatus)
	afterCallback := probeLoadState(t, store)
	require.Equal(t, parked, afterCallback, "worker A's old promotion callback must not mutate paused state")
	require.Equal(t, wakes, relay.wakeReasons(), "a fenced promotion callback must not wake reconciliation")

	resp, err := a.ResumeRun(t.Context(), &ResumeRunReq{})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Resumed)
	require.Equal(t, RunStatusRunning, resp.Status)
	promotionCount := 0
	freshIndex := -1
	for i, task := range dispatcher.git {
		if task.NodeAddr == issue178Worker && task.Kind == GitOpResolveWorkCandidate {
			promotionCount++
			if promotionCount == 2 {
				freshIndex = i
			}
		}
	}
	require.Equal(t, 2, promotionCount, "explicit resume must dispatch a fresh promotion read for worker A")
	require.GreaterOrEqual(t, freshIndex, 0)
	fresh := dispatcher.git[freshIndex]
	require.Equal(t, GitOpResolveWorkCandidate, fresh.Kind)
	require.Equal(t, issue178Worker, fresh.NodeAddr)
	require.NotEqual(t, oldToken, fresh.Token)
	resumed := probeLoadState(t, store)
	require.Equal(t, RunStatusRunning, resumed.Status)
	require.NotNil(t, resumed.Nodes[issue178Worker].PendingGitOp)
	require.Equal(t, fresh.Token, resumed.Nodes[issue178Worker].PendingGitOp.Token)
	require.NotEqual(t, oldToken, resumed.Nodes[issue178Worker].PendingGitOp.Token)
}
