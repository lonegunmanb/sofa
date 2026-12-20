package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type decisionAttemptProbe struct {
	assign  executor.AssignedTask
	drainer executor.DecisionDrainer
}

type decisionDrainResult struct {
	initial   []executor.Decision
	drained   []executor.Decision
	second    []executor.Decision
	answerErr error
}

func TestWorkerRuntimeDecisionDrainIsolationAndConsume(t *testing.T) {
	started := make(chan struct{})
	continueDrain := make(chan struct{})
	resultCh := make(chan decisionDrainResult, 1)
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		drainer, ok := rt.Decisions().(executor.DecisionDrainer)
		if !ok {
			return executor.Outcome{Status: model.TaskStatusFailed}, assert.AnError
		}
		initial, err := drainer.DrainDecisions(ctx)
		if err != nil {
			return executor.Outcome{Status: model.TaskStatusFailed}, err
		}
		close(started)
		<-continueDrain
		drained, err := drainer.DrainDecisions(ctx)
		if err != nil {
			return executor.Outcome{Status: model.TaskStatusFailed}, err
		}
		second, err := drainer.DrainDecisions(ctx)
		if err != nil {
			return executor.Outcome{Status: model.TaskStatusFailed}, err
		}
		var answerErr error
		if len(drained) == 1 {
			answerErr = rt.Decisions().Answer(ctx, drained[0])
		}
		resultCh <- decisionDrainResult{initial: initial, drained: drained, second: second, answerErr: answerErr}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	tasks := &fakeTasks{}
	worker := newTestWorker(t, &fakeRegistry{}, tasks, exec)
	defer worker.Stop()

	const taskID = "task-decision-drain"
	rec := postJSON(t, worker.Handler(), "/start_task", startTaskRequest("proc-1", taskID, "lease-drain"))
	require.Equal(t, http.StatusOK, rec.Code)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("executor did not reach the decision drain barrier")
	}

	decision := executor.Decision{ID: "decision-1", Prompt: "approve?", Answer: json.RawMessage(`{"ok":true}`)}
	assert.False(t, worker.EnqueueDecision("", decision), "an empty task id must never match")
	assert.False(t, worker.EnqueueDecision("other-task", decision), "decisions must be isolated to the active task")
	require.True(t, worker.EnqueueDecision(taskID, decision))
	close(continueDrain)

	var result decisionDrainResult
	select {
	case result = <-resultCh:
	case <-time.After(2 * time.Second):
		t.Fatal("executor did not finish draining runtime decisions")
	}
	assert.Empty(t, result.initial, "a new execution must start with no pending decisions")
	require.Len(t, result.drained, 1)
	assert.Equal(t, decision.ID, result.drained[0].ID)
	assert.JSONEq(t, string(decision.Answer), string(result.drained[0].Answer))
	assert.Empty(t, result.second, "draining decisions must consume them")
	require.NoError(t, result.answerErr)

	tasks.mu.Lock()
	defer tasks.mu.Unlock()
	require.Len(t, tasks.decisions, 1)
	assert.Equal(t, taskID, tasks.decisions[0].TaskID)
	assert.Equal(t, uint64(1), tasks.decisions[0].Generation)
	assert.Equal(t, decision.ID, tasks.decisions[0].DecisionID)
	assert.JSONEq(t, string(decision.Answer), string(tasks.decisions[0].Answer))
}

func TestWorkerRuntimeDecisionDrainIsolatedAcrossAttempts(t *testing.T) {
	t.Run("same_task_overlapping_attempts", func(t *testing.T) {
		worker, probes := newDecisionProbeWorker(t)
		const taskID = "task-qc"

		req1 := decisionStartRequest(taskID, "lease-1", 1)
		rec := postJSON(t, worker.Handler(), "/start_task", req1)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		attempt1 := awaitDecisionAttempt(t, probes, taskID, 1)

		decision := executor.Decision{ID: "decision-qc", Prompt: "approve?", Answer: json.RawMessage(`{"ok":true}`)}
		require.True(t, worker.EnqueueDecision(taskID, decision))
		require.Equal(t, byte('t'), decision.Answer[6])
		decision.Answer[6] = 'f'
		assert.Equal(t, `{"ok":frue}`, string(decision.Answer), "caller mutation must happen after enqueue")

		req2 := decisionStartRequest(taskID, "lease-2", 2)
		rec = postJSON(t, worker.Handler(), "/start_task", req2)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		attempt2 := awaitDecisionAttempt(t, probes, taskID, 2)
		require.Equal(t, 2, worker.ActiveTasks(), "both attempts of the same task must be active")

		ambiguous := executor.Decision{ID: "decision-ambiguous", Answer: json.RawMessage(`{"route":"ambiguous"}`)}
		assert.False(t, worker.EnqueueDecision(taskID, ambiguous),
			"task-only enqueue must reject an ambiguous active attempt set")

		for range 128 {
			got, err := attempt2.drainer.DrainDecisions(context.Background())
			require.NoError(t, err)
			require.Empty(t, got, "attempt 2 must never drain attempt 1's queue")
		}
		first, err := attempt1.drainer.DrainDecisions(context.Background())
		require.NoError(t, err)
		require.Len(t, first, 1, "only attempt 1 owns the enqueued decision")
		assert.Equal(t, "decision-qc", first[0].ID)
		assert.JSONEq(t, `{"ok":true}`, string(first[0].Answer), "drained answers must be immutable copies")
		second, err := attempt1.drainer.DrainDecisions(context.Background())
		require.NoError(t, err)
		assert.Empty(t, second, "draining decisions must be one-shot")
	})

	t.Run("distinct_task_control", func(t *testing.T) {
		worker, probes := newDecisionProbeWorker(t)
		const firstTaskID = "task-qc"
		const otherTaskID = "task-other"

		rec := postJSON(t, worker.Handler(), "/start_task", decisionStartRequest(firstTaskID, "lease-1", 1))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		attempt1 := awaitDecisionAttempt(t, probes, firstTaskID, 1)

		firstDecision := executor.Decision{ID: "decision-first", Answer: json.RawMessage(`{"ok":true}`)}
		require.True(t, worker.EnqueueDecision(firstTaskID, firstDecision))
		firstDecision.Answer[6] = 'f'

		rec = postJSON(t, worker.Handler(), "/start_task", decisionStartRequest(otherTaskID, "lease-2", 2))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		attempt2 := awaitDecisionAttempt(t, probes, otherTaskID, 2)
		require.Equal(t, 2, worker.ActiveTasks())

		otherDecision := executor.Decision{ID: "decision-other", Answer: json.RawMessage(`{"ok":true}`)}
		require.True(t, worker.EnqueueDecision(otherTaskID, otherDecision),
			"task-only enqueue remains unambiguous when only one attempt of that task is active")
		otherDecision.Answer[6] = 'f'

		otherDrained, err := attempt2.drainer.DrainDecisions(context.Background())
		require.NoError(t, err)
		require.Len(t, otherDrained, 1)
		assert.Equal(t, "decision-other", otherDrained[0].ID)
		assert.JSONEq(t, `{"ok":true}`, string(otherDrained[0].Answer))
		otherSecond, err := attempt2.drainer.DrainDecisions(context.Background())
		require.NoError(t, err)
		assert.Empty(t, otherSecond)

		firstDrained, err := attempt1.drainer.DrainDecisions(context.Background())
		require.NoError(t, err)
		require.Len(t, firstDrained, 1)
		assert.Equal(t, "decision-first", firstDrained[0].ID)
		assert.JSONEq(t, `{"ok":true}`, string(firstDrained[0].Answer))
		firstSecond, err := attempt1.drainer.DrainDecisions(context.Background())
		require.NoError(t, err)
		assert.Empty(t, firstSecond)
	})
}

func newDecisionProbeWorker(t *testing.T) (*TaskWorker, <-chan decisionAttemptProbe) {
	t.Helper()
	probes := make(chan decisionAttemptProbe, 4)
	release := make(chan struct{})
	exec := testExec(func(ctx context.Context, assign executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		drainer, ok := rt.Decisions().(executor.DecisionDrainer)
		if !ok {
			return executor.Outcome{Status: model.TaskStatusFailed}, assert.AnError
		}
		probes <- decisionAttemptProbe{assign: assign, drainer: drainer}
		select {
		case <-release:
			return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
		case <-ctx.Done():
			return executor.Outcome{Status: model.TaskStatusCanceled}, ctx.Err()
		}
	})
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("qc.exec", exec))
	worker, err := NewTaskWorker(Options{
		ProcessID: "proc-qc",
		AppID:     "worker-qc",
		Executors: builtin,
		Capacity:  Capacity{MaxConcurrency: 2},
		Registry:  &fakeRegistry{},
		Tasks:     &fakeTasks{},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		close(release)
		worker.Stop()
	})
	return worker, probes
}

func decisionStartRequest(taskID, leaseID string, attempt uint64) StartTaskReq {
	req := startTaskRequest("proc-qc", taskID, leaseID)
	req.Attempt = attempt
	req.Spec.Executor = "qc.exec"
	return req
}

func awaitDecisionAttempt(
	t *testing.T,
	probes <-chan decisionAttemptProbe,
	taskID string,
	attempt uint64,
) decisionAttemptProbe {
	t.Helper()
	select {
	case probe := <-probes:
		require.Equal(t, taskID, probe.assign.TaskID)
		require.Equal(t, attempt, probe.assign.Attempt)
		return probe
	case <-time.After(2 * time.Second):
		t.Fatalf("executor for task %s attempt %d did not become active", taskID, attempt)
		return decisionAttemptProbe{}
	}
}

func TestActiveTaskEnqueueDecisionDeduplicatesByIDAndTarget(t *testing.T) {
	act := &activeTask{}
	act.enqueueDecision(executor.Decision{ID: "msg-1", Answer: json.RawMessage(`"retry me"`)})
	act.enqueueDecision(executor.Decision{ID: " msg-1 ", Answer: json.RawMessage(`"retry me"`), Target: "worker"})
	act.enqueueDecision(executor.Decision{ID: "msg-1", Answer: json.RawMessage(`"other"`), Target: "qc"})
	act.enqueueDecision(executor.Decision{ID: "", Answer: json.RawMessage(`"no id"`)})
	act.enqueueDecision(executor.Decision{ID: "", Answer: json.RawMessage(`"no id"`)})
	decisions := act.drainDecisions()
	require.Len(t, decisions, 4, "duplicate id+target skipped, distinct targets and empty ids retained")
	assert.Equal(t, "msg-1", decisions[0].ID)
	assert.Empty(t, decisions[0].Target)
	assert.Equal(t, "msg-1", decisions[1].ID)
	assert.Equal(t, "qc", decisions[1].Target)
	assert.Empty(t, act.drainDecisions())
}
