package worker

import (
	"context"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

func (*taskSandboxManager) ExecStream(context.Context, executor.ExecStreamRequest, func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
	return executor.ExecStreamResult{}, errTaskSandboxPending
}

func (*taskSandboxManager) ForwardEndpoint(context.Context, executor.ForwardEndpointRequest) (executor.ForwardEndpointResult, error) {
	return executor.ForwardEndpointResult{}, errTaskSandboxPending
}
