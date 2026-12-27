package domain

import (
	"testing"
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func boundTaskState(t *testing.T, now time.Time) State {
	t.Helper()
	st := NewState()
	st.Task = &TaskRecord{
		TaskID:     "task-1",
		Generation: 1,
		Status:     model.TaskStatusClaiming,
		Spec:       model.TaskSpec{TaskID: "task-1"},
	}
	verdict, resp := BindLease(&st, &tasktypes.BindLeaseReq{
		TaskID:     "task-1",
		Generation: 1,
		LeaseID:    "lease-1",
		LeaseKey:   "lease-key-1",
		ProcessID:  "proc-1",
		AppID:      "app-1",
	}, now)
	if verdict != BindAccepted || resp == nil || !resp.Accepted {
		t.Fatalf("BindLease() = %v, %+v; want accepted", verdict, resp)
	}
	return st
}

func TestIssue110_TaskAttributionProjection(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	st := boundTaskState(t, now)

	first := Project(st, tasktypes.GetTaskReq{TaskID: "task-1", Generation: 1})
	if !first.Found {
		t.Fatalf("Project() not found: %+v", first)
	}
	if first.ProcessID != "proc-1" || first.AppID != "app-1" {
		t.Fatalf("Project() attribution = (%q, %q), want (proc-1, app-1)", first.ProcessID, first.AppID)
	}

	// A retried bind for the same active lease is idempotent and must retain attribution.
	verdict, resp := BindLease(&st, &tasktypes.BindLeaseReq{
		TaskID:     "task-1",
		Generation: 1,
		LeaseID:    "lease-1",
		LeaseKey:   "lease-key-1",
		ProcessID:  "proc-2",
		AppID:      "app-2",
	}, now.Add(time.Second))
	if verdict != BindDuplicate || resp == nil || !resp.Accepted {
		t.Fatalf("duplicate BindLease() = %v, %+v; want duplicate accepted", verdict, resp)
	}
	if got := Project(st, tasktypes.GetTaskReq{TaskID: "task-1"}); got.ProcessID != "proc-1" || got.AppID != "app-1" {
		t.Fatalf("duplicate bind changed attribution = (%q, %q)", got.ProcessID, got.AppID)
	}
}

func TestIssue110_TaskAttributionClearedOnReleasePaths(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		apply  func(st *State)
		verify func(t *testing.T, st *State, resp any)
	}{
		{
			name: "worker dead requeues and clears attribution",
			apply: func(st *State) {
				_, _, _ = WorkerDead(st, &tasktypes.WorkerDeadReq{
					LeaseID: "lease-1", LeaseKey: "lease-key-1", ProcessID: "proc-1", AppID: "app-1",
				}, now)
			},
			verify: func(t *testing.T, st *State, _ any) {
				if st.Task.ProcessID != "" || st.Task.AppID != "" {
					t.Fatalf("WorkerDead left attribution = (%q, %q)", st.Task.ProcessID, st.Task.AppID)
				}
				got := Project(*st, tasktypes.GetTaskReq{TaskID: "task-1"})
				if got.ProcessID != "" || got.AppID != "" {
					t.Fatalf("Project() after WorkerDead attribution = (%q, %q)", got.ProcessID, got.AppID)
				}
			},
		},
		{
			name: "pause clears attribution",
			apply: func(st *State) {
				_, _ = Pause(st, &tasktypes.PauseTaskReq{
					TaskID: "task-1", Generation: 1, ControlVersion: 1,
				}, now)
			},
			verify: func(t *testing.T, st *State, _ any) {
				if st.Task.ProcessID != "" || st.Task.AppID != "" {
					t.Fatalf("Pause left attribution = (%q, %q)", st.Task.ProcessID, st.Task.AppID)
				}
			},
		},
		{
			name: "wait human clears attribution",
			apply: func(st *State) {
				_, _ = WaitHuman(st, &tasktypes.WaitHumanReq{
					TaskID: "task-1", Generation: 1, DecisionID: "dec-1",
				}, now)
			},
			verify: func(t *testing.T, st *State, _ any) {
				if st.Task.ProcessID != "" || st.Task.AppID != "" {
					t.Fatalf("WaitHuman left attribution = (%q, %q)", st.Task.ProcessID, st.Task.AppID)
				}
			},
		},
		{
			name: "complete clears attribution",
			apply: func(st *State) {
				_, _, _ = Complete(st, &tasktypes.CompleteTaskReq{
					TaskID: "task-1", Generation: 1, Attempt: 1, LeaseID: "lease-1",
					Status: model.TaskStatusSucceeded, FinishedAt: now,
				}, now)
			},
			verify: func(t *testing.T, st *State, _ any) {
				if st.Task.ProcessID != "" || st.Task.AppID != "" {
					t.Fatalf("Complete left attribution = (%q, %q)", st.Task.ProcessID, st.Task.AppID)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := boundTaskState(t, now)
			tc.apply(&st)
			tc.verify(t, &st, nil)
		})
	}
}
