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

type issue178StopRecorder struct {
	issue178CompletedTaskClient
	pauseTaskIDs  []string
	cancelTaskIDs []string
}

func (c *issue178StopRecorder) PauseTask(_ context.Context, req task.PauseTaskReq) (*task.PauseTaskResp, error) {
	c.pauseTaskIDs = append(c.pauseTaskIDs, req.TaskID)
	return &task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPausing}, nil
}

func (c *issue178StopRecorder) CancelTask(_ context.Context, req task.CancelTaskReq) (*task.CancelTaskResp, error) {
	c.cancelTaskIDs = append(c.cancelTaskIDs, req.TaskID)
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (c *issue178StopRecorder) SubmitTask(_ context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	return &task.SubmitTaskResp{
		Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation, Status: model.TaskStatusRunning,
	}, nil
}

func (c *issue178StopRecorder) ResumeTask(_ context.Context, _ task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return &task.ResumeTaskResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func issue178SerializedSliceState(parent, key string, terminalAdopted bool) (*persistedRunState, string) {
	st := substrateState(issue178Run)
	st.SeedsApplied = true
	st.Nodes[parent] = &nodeStateRecord{
		Address: parent, CanonicalAddress: parent, Kind: "serialized_worker", Status: StatusRunning,
		CurrentEpoch: 1, DynamicExpanded: true, DynamicKeys: []string{key},
	}
	canon := dynamicInstanceCanon(parent, key)
	slice := &nodeStateRecord{
		Address: canon, CanonicalAddress: canon, Kind: "worker", Status: StatusRunning,
		ParentDynamicAddr: parent, DynamicKey: key, RepoURL: issue178Repo,
		CurrentEpoch: 1, Generation: 1, TaskID: nibTaskID(st.RunID, canon, NibTaskRoleWorker, 1),
		WorkPromotionPending: true, CandidateBranch: "sofa/candidate/issue178/g1-a1",
		PendingGitOp: &PendingGitOpRecord{
			Kind: GitOpResolveWorkCandidate, Token: "in-flight", NodeEpoch: 1,
			RepoURL: issue178Repo, Ref: "sofa/candidate/issue178/g1-a1", StartedAt: issue178FixedClock(),
		},
	}
	if terminalAdopted {
		slice.TerminalAdoptedGen = 1
	}
	st.Nodes[canon] = slice
	return st, canon
}

func TestIssue178QC003CooperativePauseSerializedSlicePromotion(t *testing.T) {
	const parent, key = "serialized_worker.chain", "one"

	t.Run("terminal_adopted_slice_parks_and_fences", func(t *testing.T) {
		st, canon := issue178SerializedSliceState(parent, key, true)
		store := newProbeStateManager()
		store.seed(t, runStateKey, st)
		client := &issue178StopRecorder{}
		dispatcher := &probeDispatcher{}
		a := newProbeRunActor(t, st.RunID, store, RunOptions{
			Clock: issue178FixedClock, Hooks: substrateHooks{}, NibClient: client,
			TaskDispatcher: dispatcher, RelayPublisher: &probeRelayPublisher{},
		})
		a.cachedArchive = &plan.LoadedArchive{Plan: substratePlan(t, plan.NodeSpec{Address: parent, Kind: "serialized_worker"})}

		resp, err := a.PauseRun(t.Context(), &PauseRunReq{})
		require.NoError(t, err)
		require.NotNil(t, resp)
		require.Equal(t, RunStatusPaused, resp.Status)
		parked := probeLoadState(t, store)
		require.Equal(t, RunStatusPaused, parked.Status)
		require.Nil(t, parked.Nodes[canon].PendingGitOp, "the cooperative pause must fence the terminal slice's Git token")

		after := issue178Reminder(t, a, store)
		require.Equal(t, RunStatusPaused, after.Status)
		require.Nil(t, after.Nodes[canon].PendingGitOp)
		require.Empty(t, client.pauseTaskIDs, "a terminal-adopted slice must not receive a pause request")
		require.Empty(t, client.cancelTaskIDs, "a terminal-adopted slice must not receive a cancel request")
		require.Empty(t, dispatcher.git, "a paused terminal slice must not dispatch Git promotion")
	})

	t.Run("live_slice_keeps_pausing_and_receives_pause", func(t *testing.T) {
		st, canon := issue178SerializedSliceState(parent, key, false)
		store := newProbeStateManager()
		store.seed(t, runStateKey, st)
		client := &issue178StopRecorder{}
		dispatcher := &probeDispatcher{}
		a := newProbeRunActor(t, st.RunID, store, RunOptions{
			Clock: issue178FixedClock, Hooks: substrateHooks{}, NibClient: client,
			TaskDispatcher: dispatcher, RelayPublisher: &probeRelayPublisher{},
		})
		a.cachedArchive = &plan.LoadedArchive{Plan: substratePlan(t, plan.NodeSpec{Address: parent, Kind: "serialized_worker"})}

		resp, err := a.PauseRun(t.Context(), &PauseRunReq{})
		require.NoError(t, err)
		require.NotNil(t, resp)
		require.Equal(t, RunStatusPausing, resp.Status)
		require.NotEmpty(t, client.pauseTaskIDs, "the live serialized slice must receive a cooperative pause request")
		for _, taskID := range client.pauseTaskIDs {
			require.Equal(t, st.Nodes[canon].TaskID, taskID)
		}

		after := issue178Reminder(t, a, store)
		require.Equal(t, RunStatusPausing, after.Status, "a genuinely live serialized slice must keep the run PAUSING")
		require.GreaterOrEqual(t, len(client.pauseTaskIDs), 2, "the reminder must resend the pause request to the live slice")
		for _, taskID := range client.pauseTaskIDs {
			require.Equal(t, st.Nodes[canon].TaskID, taskID)
		}
		require.Empty(t, client.cancelTaskIDs, "a cooperative pause must never cancel the live slice")
		require.Empty(t, dispatcher.git, "a PAUSING run must not dispatch promotion Git work")
	})
}
