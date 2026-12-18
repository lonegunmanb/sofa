package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestStartExecutionTransitionsLaunchingToRunning(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	st := launchState(model.TaskStatusLaunching)

	verdict, resp := StartExecution(&st, &tasktypes.StartExecutionReq{
		TaskID: "task-1", Generation: 3, Attempt: 2, LeaseID: "lease-1",
	}, now)

	assert.Equal(t, StartExecutionAccepted, verdict)
	require.NotNil(t, resp)
	assert.True(t, resp.Accepted)
	assert.Equal(t, model.TaskStatusRunning, resp.Status)
	assert.Equal(t, model.TaskStatusRunning, st.Task.Status)
	assert.Equal(t, now, st.Task.UpdatedAt)
}

func TestStartExecutionIsIdempotentForRunningActiveLease(t *testing.T) {
	st := launchState(model.TaskStatusRunning)
	st.Task.UpdatedAt = time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	updatedAt := st.Task.UpdatedAt

	verdict, resp := StartExecution(&st, &tasktypes.StartExecutionReq{
		TaskID: "task-1", Generation: 3, Attempt: 2, LeaseID: "lease-1",
	}, updatedAt.Add(time.Hour))

	assert.Equal(t, StartExecutionAccepted, verdict)
	require.NotNil(t, resp)
	assert.True(t, resp.Accepted)
	assert.Equal(t, model.TaskStatusRunning, st.Task.Status)
	assert.Equal(t, updatedAt, st.Task.UpdatedAt, "duplicate start must not mutate UpdatedAt")
}

func TestStartExecutionRejectsStaleOrForeignFence(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		req  tasktypes.StartExecutionReq
	}{
		{name: "stale generation", req: tasktypes.StartExecutionReq{TaskID: "task-1", Generation: 2, Attempt: 2, LeaseID: "lease-1"}},
		{name: "stale attempt", req: tasktypes.StartExecutionReq{TaskID: "task-1", Generation: 3, Attempt: 1, LeaseID: "lease-1"}},
		{name: "wrong lease", req: tasktypes.StartExecutionReq{TaskID: "task-1", Generation: 3, Attempt: 2, LeaseID: "lease-other"}},
		{name: "empty lease", req: tasktypes.StartExecutionReq{TaskID: "task-1", Generation: 3, Attempt: 2, LeaseID: ""}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := launchState(model.TaskStatusLaunching)
			verdict, resp := StartExecution(&st, &tc.req, now)
			assert.Equal(t, StartExecutionStale, verdict)
			require.NotNil(t, resp)
			assert.False(t, resp.Accepted)
			assert.Equal(t, model.TaskStatusLaunching, st.Task.Status)
		})
	}
}

func TestStartExecutionRejectsNonExecutableStatus(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	statuses := []model.TaskStatus{
		model.TaskStatusQueued,
		model.TaskStatusClaiming,
		model.TaskStatusPausing,
		model.TaskStatusPaused,
		model.TaskStatusWaitingHuman,
		model.TaskStatusDecisionAnswered,
		model.TaskStatusSucceeded,
		model.TaskStatusFailed,
		model.TaskStatusCanceled,
	}
	for _, status := range statuses {
		t.Run(string(status), func(t *testing.T) {
			st := launchState(status)
			verdict, resp := StartExecution(&st, &tasktypes.StartExecutionReq{
				TaskID: "task-1", Generation: 3, Attempt: 2, LeaseID: "lease-1",
			}, now)
			assert.Equal(t, StartExecutionRejected, verdict)
			require.NotNil(t, resp)
			assert.False(t, resp.Accepted)
			assert.Equal(t, status, st.Task.Status)
		})
	}
}

func TestStartExecutionRejectsMissingTask(t *testing.T) {
	st := NewState()
	verdict, resp := StartExecution(&st, &tasktypes.StartExecutionReq{
		TaskID: "missing", Generation: 1, Attempt: 1, LeaseID: "lease-1",
	}, time.Date(2026, 12, 18, 8, 5, 0, 0, time.UTC))
	assert.Equal(t, StartExecutionRejected, verdict)
	require.NotNil(t, resp)
	assert.False(t, resp.Accepted)
}

func launchState(status model.TaskStatus) State {
	st := NewState()
	st.Task = &TaskRecord{
		TaskID:     "task-1",
		Generation: 3,
		Attempt:    2,
		LeaseID:    "lease-1",
		LeaseKey:   "lease-key-1",
		Status:     status,
		UpdatedAt:  time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC),
	}
	return st
}
