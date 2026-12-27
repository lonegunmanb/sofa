package main

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	sofaexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

var _ sofaexecutor.SandboxManager = (*grpcSandboxManager)(nil)

// grpcSandboxManager is a compile-only stub until the Sandbox RPCs are wired.
type grpcSandboxManager struct {
	client nibexecutorv1.RuntimeServiceClient
}

var errSandboxRPCPending = status.Error(codes.Unimplemented, "sandbox RPC pending implementation")

func (*grpcSandboxManager) Capabilities() sofaexecutor.SandboxCapabilities {
	return sofaexecutor.SandboxCapabilities{}
}

func (*grpcSandboxManager) CreateSandbox(context.Context, sofaexecutor.SandboxCreateRequest) (sofaexecutor.SandboxHandle, error) {
	return sofaexecutor.SandboxHandle{}, errSandboxRPCPending
}

func (*grpcSandboxManager) CreateContainer(context.Context, sofaexecutor.ContainerCreateRequest) (sofaexecutor.ContainerHandle, error) {
	return sofaexecutor.ContainerHandle{}, errSandboxRPCPending
}

func (*grpcSandboxManager) StartContainer(context.Context, string) (sofaexecutor.ContainerStartResult, error) {
	return sofaexecutor.ContainerStartResult{}, errSandboxRPCPending
}

func (*grpcSandboxManager) ExecStream(context.Context, sofaexecutor.ExecStreamRequest, func(sofaexecutor.ExecStreamChunk) error) (sofaexecutor.ExecStreamResult, error) {
	return sofaexecutor.ExecStreamResult{}, errSandboxRPCPending
}

func (*grpcSandboxManager) ForwardEndpoint(context.Context, sofaexecutor.ForwardEndpointRequest) (sofaexecutor.ForwardEndpointResult, error) {
	return sofaexecutor.ForwardEndpointResult{}, errSandboxRPCPending
}

func (*grpcSandboxManager) RemoveContainer(context.Context, string) (bool, error) {
	return false, errSandboxRPCPending
}

func (*grpcSandboxManager) DestroySandbox(context.Context, string) (bool, error) {
	return false, errSandboxRPCPending
}
