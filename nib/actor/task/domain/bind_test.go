package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestBindLeaseAdvancesInitialAttemptAndIsIdempotent(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	st := NewState()
	_, resp := Submit(&st, &tasktypes.SubmitTaskReq{
		Spec:           testSpec(1),
		IssuedAt:       now.Add(-time.Minute),
		SubmitDeadline: now.Add(10 * time.Minute),
	}, now)
	require.True(t, resp.Accepted)

	req := &tasktypes.BindLeaseReq{
		TaskID: testSpec(1).TaskID, Generation: 1, Attempt: 1,
		LeaseID: "lease-1", LeaseKey: "claim-1",
	}
	verdict, bindResp := BindLease(&st, req, now)
	assert.Equal(t, BindAccepted, verdict)
	require.True(t, bindResp.Accepted)
	assert.Equal(t, uint64(1), bindResp.Attempt)
	assert.Equal(t, model.TaskStatusLaunching, st.Task.Status)

	verdict, bindResp = BindLease(&st, req, now)
	assert.Equal(t, BindDuplicate, verdict)
	assert.Equal(t, uint64(1), bindResp.Attempt)

	conflict := *req
	conflict.LeaseID, conflict.LeaseKey = "lease-2", "claim-2"
	verdict, _ = BindLease(&st, &conflict, now)
	assert.Equal(t, BindRejected, verdict)
}

func TestWorkerDeadRequeuesOnlyAfterClosedClaimsConfirmation(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	st := NewState()
	_, _ = Submit(&st, &tasktypes.SubmitTaskReq{
		Spec: testSpec(1), IssuedAt: now.Add(-time.Minute), SubmitDeadline: now.Add(10 * time.Minute),
	}, now)
	_, _ = BindLease(&st, &tasktypes.BindLeaseReq{
		TaskID: testSpec(1).TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1", LeaseKey: "claim-1",
	}, now)

	verdict, deadResp, _ := WorkerDead(&st, &tasktypes.WorkerDeadReq{
		LeaseID: "lease-1", LeaseKey: "claim-1", ProcessID: "w1",
	}, now)
	assert.Equal(t, WorkerDeadRequeued, verdict)
	require.True(t, deadResp.Accepted)
	assert.True(t, deadResp.Requeued)
	assert.Equal(t, model.TaskStatusPausing, st.Task.Status)
	assert.Equal(t, uint64(2), st.Task.Attempt)
	assert.True(t, st.Task.RequeueAfterRelease)
	assert.Len(t, st.PendingReleases, 1)

	releaseVerdict, releaseResp := ConfirmRelease(&st, &tasktypes.ConfirmReleaseReq{
		TaskID: testSpec(1).TaskID, Generation: 1, LeaseID: "lease-1", LeaseKey: "claim-1", Closed: true,
	}, now)
	assert.Equal(t, ReleaseRequeued, releaseVerdict)
	assert.Equal(t, model.TaskStatusQueued, releaseResp.Status)
	assert.Equal(t, model.TaskStatusQueued, st.Task.Status)
	assert.False(t, st.Task.RequeueAfterRelease)
	assert.Empty(t, st.PendingReleases)
}

func TestStaleWorkerDeadAndExplicitPauseWinOverRequeue(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	st := NewState()
	_, _ = Submit(&st, &tasktypes.SubmitTaskReq{
		Spec: testSpec(1), IssuedAt: now.Add(-time.Minute), SubmitDeadline: now.Add(10 * time.Minute),
	}, now)
	verdict, _, _ := WorkerDead(&st, &tasktypes.WorkerDeadReq{LeaseID: "missing"}, now)
	assert.Equal(t, WorkerDeadIgnored, verdict)

	_, _ = BindLease(&st, &tasktypes.BindLeaseReq{
		TaskID: testSpec(1).TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1", LeaseKey: "claim-1",
	}, now)
	_, _, _ = WorkerDead(&st, &tasktypes.WorkerDeadReq{LeaseID: "lease-1", LeaseKey: "claim-1"}, now)
	pauseVerdict, _ := Pause(&st, &tasktypes.PauseTaskReq{
		TaskID: testSpec(1).TaskID, Generation: 1, ControlVersion: 1,
	}, now.Add(time.Second))
	assert.Equal(t, PausePaused, pauseVerdict)
	assert.False(t, st.Task.RequeueAfterRelease)
	releaseVerdict, releaseResp := ConfirmRelease(&st, &tasktypes.ConfirmReleaseReq{
		TaskID: testSpec(1).TaskID, Generation: 1, LeaseID: "lease-1", LeaseKey: "claim-1", Closed: true,
	}, now.Add(2*time.Second))
	assert.Equal(t, ReleasePaused, releaseVerdict)
	assert.Equal(t, model.TaskStatusPaused, releaseResp.Status)
}
