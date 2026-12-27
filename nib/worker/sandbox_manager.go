package worker

import (
	"context"
	"errors"

	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

var errTaskSandboxPending = errors.New("task sandbox implementation pending")

// taskSandboxManager is the compile-only implementation of the task sandbox SPI.
type taskSandboxManager struct{}

var _ executor.SandboxManager = (*taskSandboxManager)(nil)

func (*TaskWorker) prepareTaskSandbox(*activeTask, *secrets.ResolvedSecrets, *llmproxy.Attempt) (*taskSandboxManager, error) {
	return &taskSandboxManager{}, nil
}

func (*taskSandboxManager) Capabilities() executor.SandboxCapabilities {
	return executor.SandboxCapabilities{}
}

func (*taskSandboxManager) CreateSandbox(context.Context, executor.SandboxCreateRequest) (executor.SandboxHandle, error) {
	return executor.SandboxHandle{}, errTaskSandboxPending
}

func (*taskSandboxManager) CreateContainer(context.Context, executor.ContainerCreateRequest) (executor.ContainerHandle, error) {
	return executor.ContainerHandle{}, errTaskSandboxPending
}

func (*taskSandboxManager) StartContainer(context.Context, string) (executor.ContainerStartResult, error) {
	return executor.ContainerStartResult{}, errTaskSandboxPending
}

func (*taskSandboxManager) RemoveContainer(context.Context, string) (bool, error) {
	return false, errTaskSandboxPending
}

func (*taskSandboxManager) DestroySandbox(context.Context, string) (bool, error) {
	return false, errTaskSandboxPending
}

func (*taskSandboxManager) Close(context.Context) error { return errTaskSandboxPending }
