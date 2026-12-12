package daemon_test

import (
	"context"

	"github.com/lonegunmanb/sofa/nib/worker/daemon"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/zclconf/go-cty/cty"
)

type fakeActionExecutor struct {
	fn func(context.Context, nibexecutor.ExecuteActionRequest, nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error)
}

func (f fakeActionExecutor) ExecuteAction(ctx context.Context, req nibexecutor.ExecuteActionRequest, env nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error) {
	if f.fn != nil {
		return f.fn(ctx, req, env)
	}
	return nibexecutor.ExecuteActionResult{Output: cty.EmptyObjectVal, Attempts: 1}, nil
}

type fakeTrapPoller struct {
	fn func(context.Context, nibexecutor.PollTrapRequest, nibexecutor.ExecutionEnv) (nibexecutor.PollTrapResult, error)
}

func (f fakeTrapPoller) PollTrap(ctx context.Context, req nibexecutor.PollTrapRequest, env nibexecutor.ExecutionEnv) (nibexecutor.PollTrapResult, error) {
	if f.fn != nil {
		return f.fn(ctx, req, env)
	}
	return nibexecutor.PollTrapResult{State: "WAITING", Output: cty.EmptyObjectVal}, nil
}

var _ daemon.ActionExecutor = fakeActionExecutor{}
var _ daemon.TrapPoller = fakeTrapPoller{}
