package container

import (
	"context"
	"errors"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type containerExecutor struct{}

// New returns the built-in sandbox.container task executor.
func New() executor.TaskExecutor { return containerExecutor{} }

func (containerExecutor) Execute(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
	return executor.Outcome{}, errors.New("sandbox.container: not implemented")
}
