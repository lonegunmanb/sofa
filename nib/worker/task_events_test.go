package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type recordingTaskEventSink struct {
	mu     sync.Mutex
	events []task.TaskEvent
}

func (s *recordingTaskEventSink) EmitTaskEvent(_ context.Context, event task.TaskEvent) error {
	s.mu.Lock()
	s.events = append(s.events, event)
	s.mu.Unlock()
	return nil
}

func (s *recordingTaskEventSink) snapshot() []task.TaskEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]task.TaskEvent(nil), s.events...)
}

type eventCapableTasks struct {
	*fakeTasks
	sink *recordingTaskEventSink
}

func (t *eventCapableTasks) EmitTaskEvent(ctx context.Context, event task.TaskEvent) error {
	return t.sink.EmitTaskEvent(ctx, event)
}

func TestRunTaskEmitsStartedAndEnrichedTaskEvents(t *testing.T) {
	eventSink := &recordingTaskEventSink{}
	legacySink := &recordingEventSink{}
	now := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		payload := json.RawMessage(`{"event_id":"ev-1","kind":"assistant_message","text":"hello","session_role":"worker","round":2}`)
		require.NoError(t, rt.Events().Emit(ctx, executor.Event{Type: "harness.assistant_message", Payload: payload, CreatedAt: now}))
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	tasks := &fakeTasks{}
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", exec))
	w, err := NewTaskWorker(Options{
		ProcessID:     "proc-1",
		AppID:         "worker-app",
		Executors:     builtin,
		Capacity:      Capacity{MaxConcurrency: 1},
		Registry:      &fakeRegistry{},
		Tasks:         tasks,
		EventSink:     legacySink,
		TaskEventSink: eventSink,
		Clock:         func() time.Time { return now },
	})
	require.NoError(t, err)
	defer w.Stop()

	req := startTaskRequest("proc-1", "task-events", "lease-events")
	req.Spec.Owner = model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "worker.a"}
	req.Spec.Payload = json.RawMessage(`{"run_id":"run-1","node_addr":"worker.a","epoch":4}`)
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, 2*time.Second, 10*time.Millisecond)

	events := eventSink.snapshot()
	require.Len(t, events, 2)
	assert.Equal(t, task.TaskEventTaskStarted, events[0].Type)
	assert.Equal(t, "harness.assistant_message", events[1].Type)
	for _, event := range events {
		assert.NotEmpty(t, event.EventID)
		assert.Equal(t, "task-events", event.TaskID)
		assert.Equal(t, uint64(1), event.Generation)
		assert.Equal(t, uint64(1), event.Attempt)
		assert.Equal(t, "lease-events", event.LeaseID)
		assert.Equal(t, "proc-1", event.ProcessID)
		assert.Equal(t, "worker-app", event.AppID)
		assert.Equal(t, "run-1", event.RunID)
		assert.Equal(t, "worker.a", event.NodeAddr)
		assert.Equal(t, uint64(4), event.Epoch)
	}
	assert.JSONEq(t, `{"event_id":"ev-1","kind":"assistant_message","text":"hello","session_role":"worker","round":2}`, string(events[1].Payload))
	legacy := legacySink.snapshot()
	require.Len(t, legacy, 1, "task_started is a work-plane event, not a legacy executor event")
	assert.Equal(t, "harness.assistant_message", legacy[0].Type)
}

func TestNewTaskWorkerAutoWiresTaskEventSinkFromTaskClient(t *testing.T) {
	sink := &recordingTaskEventSink{}
	tasks := &eventCapableTasks{fakeTasks: &fakeTasks{}, sink: sink}
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})))
	w, err := NewTaskWorker(Options{
		ProcessID: "proc-auto",
		AppID:     "app-auto",
		Executors: builtin,
		Capacity:  Capacity{MaxConcurrency: 1},
		Registry:  &fakeRegistry{},
		Tasks:     tasks,
	})
	require.NoError(t, err)
	defer w.Stop()
	rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-auto", "task-auto", "lease-auto"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, 2*time.Second, 10*time.Millisecond)
	events := sink.snapshot()
	require.NotEmpty(t, events)
	assert.Equal(t, task.TaskEventTaskStarted, events[0].Type)
}

func TestTaskEventIDForPayloadIsDeterministicOnReplay(t *testing.T) {
	at := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
	event := task.TaskEvent{
		TaskID: "task-1", Generation: 2, Attempt: 1, Type: "harness.assistant_message", CreatedAt: at,
	}
	payload := json.RawMessage(`{"kind":"assistant_message","text":"same"}`)
	first := taskEventIDForPayload(event, payload)
	second := taskEventIDForPayload(event, payload)
	assert.Equal(t, first, second, "replayed executor events must reuse the same deterministic event id")

	otherPayload := json.RawMessage(`{"kind":"assistant_message","text":"different"}`)
	assert.NotEqual(t, first, taskEventIDForPayload(event, otherPayload))

	event.CreatedAt = at.Add(time.Second)
	assert.NotEqual(t, first, taskEventIDForPayload(event, payload), "distinct timestamps must remain distinct log events")

	withExplicitID := taskEventIDForPayload(event, json.RawMessage(`{"event_id":"ev-1","text":"same"}`))
	assert.Equal(t, "task-1:g2:a1:harness.assistant_message:ev-1", withExplicitID)
}

type failingTaskEventSink struct{}

func (failingTaskEventSink) EmitTaskEvent(context.Context, task.TaskEvent) error {
	return assert.AnError
}

func TestTaskEventSinkFailureDoesNotAbortExecution(t *testing.T) {
	emitErrCh := make(chan error, 1)
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		emitErrCh <- rt.Events().Emit(ctx, executor.Event{
			Type: "harness.assistant_message", Payload: json.RawMessage(`{"kind":"assistant_message","text":"hello"}`),
		})
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	tasks := &fakeTasks{}
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", exec))
	w, err := NewTaskWorker(Options{
		ProcessID:     "proc-sink-failure",
		AppID:         "worker-sink-failure",
		Executors:     builtin,
		Capacity:      Capacity{MaxConcurrency: 1},
		Registry:      &fakeRegistry{},
		Tasks:         tasks,
		TaskEventSink: failingTaskEventSink{},
	})
	require.NoError(t, err)
	defer w.Stop()

	rec := postJSON(t, w.Handler(), "/start_task", startTaskRequest("proc-sink-failure", "task-sink-failure", "lease-sink-failure"))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Eventually(t, func() bool { return tasks.completeCount() == 1 }, 2*time.Second, 10*time.Millisecond)
	select {
	case emitErr := <-emitErrCh:
		assert.NoError(t, emitErr, "task log sink failures must not fail the executor event stream")
	case <-time.After(time.Second):
		t.Fatal("executor did not emit its task event")
	}
}
