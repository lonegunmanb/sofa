package main

import (
	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	sofaexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// newExecutorServerWithExecutors is the pending executor binding seam.
func newExecutorServerWithExecutors(handlers map[string]executionHandler, _ map[string]sofaexecutor.TaskExecutor) *executorServer {
	return newExecutorServer(handlers)
}

func (s *executorServer) Interact(req *nibexecutorv1.InteractRequest, stream nibexecutorv1.ExecutorPlugin_InteractServer) error {
	return s.UnimplementedExecutorPluginServer.Interact(req, stream)
}
