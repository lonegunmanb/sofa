package executor_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type compositeSource struct {
	names     []string
	lookup    func(string) (executor.TaskExecutor, bool)
	execute   func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error)
	closeErr  error
	closeCall int
}

func (s *compositeSource) SupportedExecutors() []string {
	return append([]string(nil), s.names...)
}

func (s *compositeSource) Lookup(name string) (executor.TaskExecutor, bool) {
	if s.lookup != nil {
		return s.lookup(name)
	}
	for _, candidate := range s.names {
		if candidate == name {
			return s, true
		}
	}
	return nil, false
}

func (s *compositeSource) Execute(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	if s.execute != nil {
		return s.execute(ctx, task, rt)
	}
	return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: task.Spec.Executor}, nil
}

func (s *compositeSource) Close(context.Context) error {
	s.closeCall++
	return s.closeErr
}

func TestCompositeExecutorAggregatesAndDispatches(t *testing.T) {
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("b.exec", fakeExecutor{name: "builtin"}))
	source := &compositeSource{names: []string{"z.exec", " a.exec ", "z.exec", ""}}
	composite := executor.NewCompositeExecutor(nil, builtin, source)

	assert.Equal(t, []string{"a.exec", "b.exec", "z.exec"}, composite.SupportedExecutors())
	_, ok := composite.Lookup("b.exec")
	assert.True(t, ok)
	_, ok = composite.Lookup("z.exec")
	assert.True(t, ok)
	_, ok = composite.Lookup("missing.exec")
	assert.False(t, ok)

	outcome, err := composite.Execute(context.Background(), executor.AssignedTask{
		Spec: model.TaskSpec{Executor: "z.exec"},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, "z.exec", outcome.OutcomeDigest)

	_, err = composite.Execute(context.Background(), executor.AssignedTask{
		Spec: model.TaskSpec{Executor: "missing.exec"},
	}, nil)
	assert.ErrorIs(t, err, executor.ErrUnknownExecutor)
}

func TestCompositeExecutorFallsThroughWhenSourceLosesExecutor(t *testing.T) {
	vanishing := &compositeSource{
		names: []string{"shared.exec"},
		execute: func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
			return executor.Outcome{}, executor.ErrUnknownExecutor
		},
	}
	survivor := &compositeSource{names: []string{"shared.exec"}}
	composite := executor.NewCompositeExecutor(vanishing, survivor)

	outcome, err := composite.Execute(context.Background(), executor.AssignedTask{
		Spec: model.TaskSpec{Executor: "shared.exec"},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, "shared.exec", outcome.OutcomeDigest)
}

func TestCompositeExecutorCloseAggregatesClosers(t *testing.T) {
	firstErr := errors.New("first close failed")
	secondErr := errors.New("second close failed")
	first := &compositeSource{names: []string{"first.exec"}, closeErr: firstErr}
	second := &compositeSource{names: []string{"second.exec"}, closeErr: secondErr}
	composite := executor.NewCompositeExecutor(executor.NewBuiltinExecutor(), first, second)

	err := composite.Close(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, firstErr)
	assert.ErrorIs(t, err, secondErr)
	assert.Equal(t, 1, first.closeCall)
	assert.Equal(t, 1, second.closeCall)
}
