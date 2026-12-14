package executor_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type fakeExecutor struct{ name string }

func (f fakeExecutor) Execute(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
	return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: f.name}, nil
}

type pointerExecutor struct{ name string }

func (p *pointerExecutor) Execute(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
	return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: p.name}, nil
}

func TestBuiltinExecutorValidatesAndSortsCapabilities(t *testing.T) {
	registry := executor.NewBuiltinExecutor()
	assert.Empty(t, registry.SupportedExecutors())
	require.ErrorIs(t, registry.Register(" ", fakeExecutor{}), executor.ErrBlankExecutorName)
	require.ErrorIs(t, registry.Register("nil", nil), executor.ErrNilExecutor)

	require.NoError(t, registry.Register("z.exec", fakeExecutor{name: "z"}))
	require.NoError(t, registry.Register("a.exec", fakeExecutor{name: "a"}))
	require.ErrorIs(t, registry.Register("a.exec", fakeExecutor{name: "dupe"}), executor.ErrDuplicateExecutor)
	assert.Equal(t, []string{"a.exec", "z.exec"}, registry.SupportedExecutors())
}

func TestBuiltinExecutorDispatchesOnlyRegisteredExecutors(t *testing.T) {
	registry := executor.NewBuiltinExecutor()
	require.NoError(t, registry.Register("a.exec", fakeExecutor{name: "a"}))

	outcome, err := registry.Execute(context.Background(), executor.AssignedTask{
		Spec: model.TaskSpec{Executor: "a.exec"},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, "a", outcome.OutcomeDigest)

	_, err = registry.Execute(context.Background(), executor.AssignedTask{
		Spec: model.TaskSpec{Executor: "missing.exec"},
	}, nil)
	require.ErrorIs(t, err, executor.ErrUnknownExecutor)
}

func TestBuiltinExecutorRejectsTypedNilExecutor(t *testing.T) {
	registry := executor.NewBuiltinExecutor()
	var typedNil *pointerExecutor

	err := registry.Register("typed-nil.exec", typedNil)
	require.ErrorIs(t, err, executor.ErrNilExecutor)
	assert.Empty(t, registry.SupportedExecutors())

	_, ok := registry.Lookup("typed-nil.exec")
	assert.False(t, ok)

	require.NotPanics(t, func() {
		_, execErr := registry.Execute(context.Background(), executor.AssignedTask{
			Spec: model.TaskSpec{Executor: "typed-nil.exec"},
		}, nil)
		require.ErrorIs(t, execErr, executor.ErrUnknownExecutor)
	})
}
