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
