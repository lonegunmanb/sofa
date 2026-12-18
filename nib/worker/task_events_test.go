package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

type recordingEventReporter struct {
	mu            sync.Mutex
	calls         int
	failRemaining int
	accepted      []task.TaskLogEvent
	attempts      [][]task.TaskLogEvent
	reject        bool
}

func (r *recordingEventReporter) ReportTaskEvent(_ context.Context, req *task.ReportTaskEventReq) (*task.ReportTaskEventResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.attempts = append(r.attempts, append([]task.TaskLogEvent(nil), req.Events...))
	if r.failRemaining > 0 {
		r.failRemaining--
		return nil, errors.New("transient task actor outage")
	}
	if r.reject {
		return &task.ReportTaskEventResp{Accepted: false, Reason: "stale fence"}, nil
	}
	r.accepted = append(r.accepted, req.Events...)
	return &task.ReportTaskEventResp{Accepted: true, Reported: len(req.Events)}, nil
}

func (r *recordingEventReporter) snapshot() (int, []task.TaskLogEvent, [][]task.TaskLogEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls, append([]task.TaskLogEvent(nil), r.accepted...),
		append([][]task.TaskLogEvent(nil), r.attempts...)
}

type reportingTaskClient struct {
	*fakeTasks
	reporter *recordingEventReporter
}

func (c *reportingTaskClient) ReportTaskEvent(ctx context.Context, req *task.ReportTaskEventReq) (*task.ReportTaskEventResp, error) {
	return c.reporter.ReportTaskEvent(ctx, req)
}

func testTaskEventAssign() executor.AssignedTask {
	return executor.AssignedTask{
		TaskID:     "task-1",
		Generation: 2,
		Attempt:    3,
		LeaseID:    "lease-1",
		ProcessID:  "proc-1",
		Spec: model.TaskSpec{
			TaskID:     "task-1",
			Executor:   "test.exec",
			Generation: 2,
			Owner:      model.OwnerRef{ID: "owner-run", SubID: "owner.node"},
			Payload:    json.RawMessage(`{"run_id":"run-1","node_addr":"worker.one","epoch":7}`),
		},
	}
}

func TestTaskEventMapperMapsFenceMetadataAndSessionAttribution(t *testing.T) {
	ctx := context.Background()
	sessions := executor.NewSessionRegistry()
	require.NoError(t, sessions.RegisterSession(ctx, executor.SessionRegistration{
		Role:        "work",
		SessionID:   "session-registry",
		RecordJSON:  json.RawMessage(`{"session_id":"session-record","model":"gpt-5.4"}`),
		HarnessName: "codex",
	}))
	assign := testTaskEventAssign()
	mapper := newTaskEventMapper(nil, &activeTask{assign: assign, sessions: sessions})
	ts := time.Date(2026, 3, 4, 5, 6, 7, 0, time.FixedZone("x", 3600))

	mapped := mapper.mapEvent(executor.Event{
		Type:      "harness.assistant_usage",
		CreatedAt: ts,
		Payload: json.RawMessage(`{"event_id":"ev-1","kind":"assistant_usage","text":"hello",` +
			`"error":"warn","tool_call_id":"tc-1","tool_name":"shell","session_role":"worker","round":2,` +
			`"usage":{"input_tokens":11,"output_tokens":7,"reasoning_tokens":3}}`),
	})

	assert.Equal(t, ts.UTC(), mapped.Timestamp)
	assert.Equal(t, "run-1", mapped.RunID)
	assert.Equal(t, "worker.one", mapped.NodeAddr)
	assert.Equal(t, uint64(7), mapped.Epoch)
	assert.Equal(t, "proc-1", mapped.ProcessID)
	assert.Equal(t, "ev-1", mapped.EventID)
	assert.Equal(t, "assistant_usage", mapped.Kind)
	assert.Equal(t, "tc-1", mapped.ToolCallID)
	assert.Equal(t, "shell", mapped.ToolName)
	assert.Equal(t, "hello", mapped.Text)
	assert.Equal(t, "warn", mapped.Error)
	assert.Equal(t, "worker", mapped.SessionRole)
	assert.Equal(t, 2, mapped.Round)
	assert.Equal(t, "session-registry", mapped.SessionID)
	assert.Equal(t, "gpt-5.4", mapped.Model)
	require.NotNil(t, mapped.Usage)
	assert.Equal(t, int64(11), mapped.Usage.InputTokens)
	assert.Equal(t, int64(7), mapped.Usage.OutputTokens)
	assert.Equal(t, int64(3), mapped.Usage.ReasoningTokens)

	raw := mapper.mapEvent(executor.Event{Type: "harness.tool_output", Payload: json.RawMessage(`not-json`)})
	assert.Equal(t, "tool_output", raw.Kind)
	assert.Equal(t, "not-json", raw.Text)
	assert.NotEmpty(t, raw.EventID)

	fallback := mapper.mapEvent(executor.Event{Type: "log", Payload: json.RawMessage(`{}`)})
	assert.Equal(t, "run-1", fallback.RunID)
	assert.Equal(t, "worker.one", fallback.NodeAddr)
	assert.NotEqual(t, raw.EventID, fallback.EventID)
}

func TestTaskEventMapperFallsBackToRecordSessionID(t *testing.T) {
	ctx := context.Background()
	sessions := executor.NewSessionRegistry()
	require.NoError(t, sessions.RegisterSession(ctx, executor.SessionRegistration{
		Role:       "qc",
		RecordJSON: json.RawMessage(`{"session_id":"qc-record","model":"claude"}`),
	}))
	assign := testTaskEventAssign()
	mapper := newTaskEventMapper(nil, &activeTask{assign: assign, sessions: sessions})
	mapped := mapper.mapEvent(executor.Event{
		Type:    "harness.assistant_usage",
		Payload: json.RawMessage(`{"session_role":"qc"}`),
	})
	assert.Equal(t, "qc-record", mapped.SessionID)
	assert.Equal(t, "claude", mapped.Model)
}

func TestTaskEventReporterBatchesRetriesAndFlushesOnClose(t *testing.T) {
	client := &recordingEventReporter{failRemaining: 1}
	mapper := newTaskEventMapper(nil, &activeTask{assign: testTaskEventAssign()})
	reporter := &taskEventReporter{
		mapper: mapper,
		client: client,
		assign: testTaskEventAssign(),
		queue:  make(chan executor.Event, taskEventQueueSize),
		done:   make(chan struct{}),
	}
	go reporter.run()
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		require.NoError(t, reporter.Emit(ctx, executor.Event{
			Type:    "harness.assistant_message_delta",
			Payload: json.RawMessage(`{"text":"line"}`),
		}))
	}
	reporter.Close(ctx)

	calls, accepted, attempts := client.snapshot()
	assert.GreaterOrEqual(t, calls, 2, "a transient RPC error must be retried")
	require.Len(t, accepted, 5)
	require.GreaterOrEqual(t, len(attempts), 2)
	require.NotEmpty(t, attempts[0])
	require.NotEmpty(t, attempts[1])
	assert.Equal(t, attempts[0][0].EventID, attempts[1][0].EventID,
		"retried events must retain stable ids for actor-side dedupe")
}

func TestTaskEventReporterIgnoresStaleRejection(t *testing.T) {
	client := &recordingEventReporter{reject: true}
	mapper := newTaskEventMapper(nil, &activeTask{assign: testTaskEventAssign()})
	reporter := &taskEventReporter{
		mapper: mapper,
		client: client,
		assign: testTaskEventAssign(),
		queue:  make(chan executor.Event, taskEventQueueSize),
		done:   make(chan struct{}),
	}
	go reporter.run()
	ctx := context.Background()
	require.NoError(t, reporter.Emit(ctx, executor.Event{Type: "harness.assistant_usage"}))
	reporter.Close(ctx)
	calls, accepted, _ := client.snapshot()
	assert.Equal(t, 1, calls)
	assert.Empty(t, accepted)
}

func TestFanoutEventSinkPreservesPrimaryErrorAndDeliversBothSinks(t *testing.T) {
	primary := &failingEventSink{err: errors.New("primary failed")}
	secondary := &recordingEventSink{}
	sink := fanoutEventSink{primary: primary, secondary: secondary}
	err := sink.Emit(context.Background(), executor.Event{Type: "log", Payload: json.RawMessage(`{"text":"x"}`)})
	require.Error(t, err)
	assert.EqualError(t, err, "primary failed")
	require.Len(t, primary.snapshot(), 1)
	require.Len(t, secondary.snapshot(), 1)
}

type failingEventSink struct {
	mu     sync.Mutex
	err    error
	events []executor.Event
}

func (s *failingEventSink) Emit(_ context.Context, event executor.Event) error {
	s.mu.Lock()
	s.events = append(s.events, event)
	s.mu.Unlock()
	return s.err
}

func (s *failingEventSink) snapshot() []executor.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]executor.Event(nil), s.events...)
}

func TestWorkerScrubsAndReportsTaskEventsToActor(t *testing.T) {
	const llmSecret = "sk-live-worker-task-event-0123456789"
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_LLM_KEY" {
				return llmSecret, true
			}
			return "", false
		},
	})
	primary := &recordingEventSink{}
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		payload, err := json.Marshal(map[string]any{"text": "token=" + llmSecret})
		if err != nil {
			return executor.Outcome{}, err
		}
		if err := rt.Events().Emit(ctx, executor.Event{Type: "harness.assistant_message_delta", Payload: payload}); err != nil {
			return executor.Outcome{}, err
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w, tasks := newSecretsTestWorker(t, resolver, primary, exec)
	recorder := &recordingEventReporter{}
	w.opts.Tasks = &reportingTaskClient{fakeTasks: tasks, reporter: recorder}

	req := secretStartRequest(model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
		[]model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}})
	rec := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Eventually(t, func() bool {
		calls, accepted, _ := recorder.snapshot()
		return calls > 0 && len(accepted) > 0 && w.ActiveTasks() == 0 && tasks.completeCount() == 1
	}, 3*time.Second, 10*time.Millisecond)

	_, accepted, _ := recorder.snapshot()
	require.NotEmpty(t, accepted)
	raw, err := json.Marshal(accepted)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), llmSecret)
	assert.Contains(t, string(raw), "[redacted]")
	primaryEvents := primary.snapshot()
	require.NotEmpty(t, primaryEvents)
	assert.NotContains(t, string(primaryEvents[0].Payload), llmSecret)
}
