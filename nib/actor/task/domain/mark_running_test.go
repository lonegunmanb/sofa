package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func seedLaunchingTask(t *testing.T, now time.Time) State {
	t.Helper()
	st := NewState()
	_, resp := Submit(&st, &tasktypes.SubmitTaskReq{
		Spec:           testSpec(1),
		IssuedAt:       now.Add(-time.Minute),
		SubmitDeadline: now.Add(10 * time.Minute),
	}, now)
	require.True(t, resp.Accepted)
	verdict, bindResp := BindLease(&st, &tasktypes.BindLeaseReq{
		TaskID: testSpec(1).TaskID, Generation: 1, Attempt: 1,
		LeaseID: "lease-1", LeaseKey: "claim-1",
	}, now)
	require.Equal(t, BindAccepted, verdict)
	require.True(t, bindResp.Accepted)
	require.Equal(t, model.TaskStatusLaunching, st.Task.Status)
	return st
}

func TestMarkRunningTransitionsLaunchingAndIsIdempotent(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	st := seedLaunchingTask(t, now)
	req := &tasktypes.MarkRunningReq{
		TaskID: testSpec(1).TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
	}

	verdict, resp := MarkRunning(&st, req, now.Add(time.Second))
	assert.Equal(t, MarkRunningAccepted, verdict)
	require.True(t, resp.Accepted)
	assert.False(t, resp.Duplicate)
	assert.Equal(t, model.TaskStatusRunning, resp.Status)
	assert.Equal(t, model.TaskStatusRunning, st.Task.Status)
	assert.Equal(t, now.Add(time.Second), st.Task.UpdatedAt)

	verdict, resp = MarkRunning(&st, req, now.Add(2*time.Second))
	assert.Equal(t, MarkRunningDuplicate, verdict)
	require.True(t, resp.Accepted)
	assert.True(t, resp.Duplicate)
	assert.Equal(t, model.TaskStatusRunning, resp.Status)
	assert.Equal(t, now.Add(time.Second), st.Task.UpdatedAt, "idempotent replay must not rewrite UpdatedAt")
}

func TestMarkRunningRejectsStaleFences(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	base := func() State { return seedLaunchingTask(t, now) }
	cases := []struct {
		name string
		req  tasktypes.MarkRunningReq
	}{
		{name: "task id", req: tasktypes.MarkRunningReq{TaskID: "other", Generation: 1, Attempt: 1, LeaseID: "lease-1"}},
		{name: "generation", req: tasktypes.MarkRunningReq{TaskID: testSpec(1).TaskID, Generation: 2, Attempt: 1, LeaseID: "lease-1"}},
		{name: "attempt", req: tasktypes.MarkRunningReq{TaskID: testSpec(1).TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1"}},
		{name: "lease", req: tasktypes.MarkRunningReq{TaskID: testSpec(1).TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-2"}},
		{name: "empty lease", req: tasktypes.MarkRunningReq{TaskID: testSpec(1).TaskID, Generation: 1, Attempt: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := base()
			verdict, resp := MarkRunning(&st, &tc.req, now.Add(time.Second))
			assert.Equal(t, MarkRunningStale, verdict)
			assert.False(t, resp.Accepted)
			assert.Equal(t, model.TaskStatusLaunching, st.Task.Status)
		})
	}
}

func TestMarkRunningNeverOverwritesNonExecutingState(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	statuses := []model.TaskStatus{
		model.TaskStatusQueued, model.TaskStatusClaiming, model.TaskStatusPausing,
		model.TaskStatusPaused, model.TaskStatusWaitingHuman, model.TaskStatusDecisionAnswered,
		model.TaskStatusSucceeded, model.TaskStatusFailed, model.TaskStatusCanceled,
	}
	for _, status := range statuses {
		t.Run(string(status), func(t *testing.T) {
			st := seedLaunchingTask(t, now)
			st.Task.Status = status
			req := &tasktypes.MarkRunningReq{
				TaskID: testSpec(1).TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
			}
			verdict, resp := MarkRunning(&st, req, now.Add(time.Second))
			assert.Equal(t, MarkRunningRejected, verdict)
			assert.False(t, resp.Accepted)
			assert.Equal(t, status, st.Task.Status)
		})
	}
}
