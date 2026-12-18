package task_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
)

type recordedTaskEvent struct {
	mu            sync.Mutex
	notifications []tasktypes.TaskEventNotification
}

func (r *recordedTaskEvent) notify(n tasktypes.TaskEventNotification) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notifications = append(r.notifications, n)
}

func (r *recordedTaskEvent) snapshot() []tasktypes.TaskEventNotification {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]tasktypes.TaskEventNotification(nil), r.notifications...)
}

func newTaskActorWithNotifier(sm *actorrt.MemStateManager, rec *recordedTaskEvent) *gentask.TaskActor {
	a := gentask.NewTaskActor(gentask.Options{
		Clock:         func() time.Time { return testNow },
		EventNotifier: rec.notify,
	})
	a.SetID(testActorID)
	a.SetStateManager(sm)
	return a
}

func taskEventSubmitReq() *tasktypes.SubmitTaskReq {
	spec := submitSpec(1)
	spec.Payload = json.RawMessage(`{"run_id":"run-1","node_addr":"node.a","epoch":2}`)
	return &tasktypes.SubmitTaskReq{
		Spec:           spec,
		IssuedAt:       testNow.Add(-time.Minute),
		SubmitDeadline: testNow.Add(10 * time.Minute),
	}
}

func TestGeneratedActorTaskEventsArePersistedFencedAndNotified(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	rec := &recordedTaskEvent{}
	a := newTaskActorWithNotifier(sm, rec)
	req := taskEventSubmitReq()
	_, err := a.SubmitTask(ctx, req)
	require.NoError(t, err)
	bindResp, err := a.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: req.Spec.TaskID, Generation: 1, Attempt: 1,
		LeaseID: "lease-1", LeaseKey: "claim-1",
	})
	require.NoError(t, err)
	require.True(t, bindResp.Accepted)
	runningResp, err := a.MarkRunning(ctx, &tasktypes.MarkRunningReq{
		TaskID: req.Spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
	})
	require.NoError(t, err)
	require.True(t, runningResp.Accepted)

	notifications := rec.snapshot()
	require.NotEmpty(t, notifications)
	assert.Equal(t, "task_running", notifications[0].Type)
	assert.Equal(t, "run-1", notifications[0].RunID)
	assert.Equal(t, "node.a", notifications[0].NodeAddr)
	assert.Equal(t, uint64(2), notifications[0].Epoch)

	report := &tasktypes.ReportTaskEventReq{
		TaskID: req.Spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		Events: []tasktypes.TaskLogEvent{
			{EventID: "ev-1", Kind: "assistant_message_delta", Text: "hello", SessionRole: "worker", SessionID: "s1", Model: "m1"},
			{EventID: "ev-2", Kind: "tool_shell_output", Text: "world", ToolCallID: "tc1", ToolName: "shell"},
		},
	}
	resp, err := a.ReportTaskEvent(ctx, report)
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	assert.Equal(t, 2, resp.Reported)
	resp, err = a.ReportTaskEvent(ctx, report)
	require.NoError(t, err)
	assert.Equal(t, 2, resp.Duplicates)
	assert.Equal(t, 0, resp.Reported)

	stale := *report
	stale.LeaseID = "stale"
	resp, err = a.ReportTaskEvent(ctx, &stale)
	require.NoError(t, err)
	assert.False(t, resp.Accepted)

	// A fresh actor instance over the same persisted envelope must still serve the
	// retained ledger and deduplicate retried event ids.
	restarted := newTaskActorWithNotifier(sm, rec)
	events, err := restarted.GetTaskEvents(ctx, &tasktypes.GetTaskEventsReq{
		TaskID: req.Spec.TaskID, Generation: 1, Epoch: 2,
	})
	require.NoError(t, err)
	require.True(t, events.Found)
	require.Len(t, events.Events, 2)
	assert.Equal(t, "ev-1", events.Events[0].EventID)
	assert.Equal(t, "run-1", events.Events[0].RunID)
	assert.Equal(t, "node.a", events.Events[0].NodeAddr)
	assert.Equal(t, uint64(2), events.Events[0].Epoch)
	resp, err = restarted.ReportTaskEvent(ctx, report)
	require.NoError(t, err)
	assert.Equal(t, 2, resp.Duplicates)

	logs := 0
	for _, n := range rec.snapshot() {
		if n.Type == "task_log" && n.Event != nil {
			logs++
		}
	}
	assert.GreaterOrEqual(t, logs, 2)

	missing, err := restarted.GetTaskEvents(ctx, &tasktypes.GetTaskEventsReq{
		TaskID: req.Spec.TaskID, Generation: 9,
	})
	require.NoError(t, err)
	assert.False(t, missing.Found)
}
