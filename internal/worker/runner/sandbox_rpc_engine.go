package runner

import (
	"context"
	"errors"
	"io"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

var errSandboxRPCPending = errors.New("sandbox RPC engine pending implementation")

type sandboxRPCEngine struct{}

var (
	_ sandboxruntime.Engine          = (*sandboxRPCEngine)(nil)
	_ sandboxruntime.StreamingEngine = (*sandboxRPCEngine)(nil)
	_ sandboxruntime.VolumeManager   = (*sandboxRPCEngine)(nil)
)

func newSandboxRPCEngine(executor.SandboxManager, sandboxruntime.GitAdapter, bool, sandboxRPCEngineOptions) *sandboxRPCEngine {
	return &sandboxRPCEngine{}
}

func (*sandboxRPCEngine) DetectPlatform(context.Context) (sandboxruntime.Platform, error) {
	return sandboxruntime.Platform{}, errSandboxRPCPending
}
func (*sandboxRPCEngine) StartManagedContainer(context.Context, sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
	return sandboxruntime.ManagedContainerHandle{}, errSandboxRPCPending
}
func (*sandboxRPCEngine) StopManagedContainer(context.Context, string) error {
	return errSandboxRPCPending
}
func (*sandboxRPCEngine) ReapProcesses(context.Context, string) error { return errSandboxRPCPending }
func (*sandboxRPCEngine) Close(context.Context) error                 { return errSandboxRPCPending }
func (*sandboxRPCEngine) Exec(context.Context, string, string, []string, map[string]string, io.Reader) (sandboxruntime.ExecResult, error) {
	return sandboxruntime.ExecResult{}, errSandboxRPCPending
}
func (*sandboxRPCEngine) ExecStream(context.Context, string, string, []string, map[string]string, io.Reader, io.Writer, io.Writer) (sandboxruntime.ExecResult, error) {
	return sandboxruntime.ExecResult{}, errSandboxRPCPending
}
func (*sandboxRPCEngine) RunCommands(context.Context, sandboxruntime.CommandBatchSpec) (*sandboxruntime.CommandFailure, error) {
	return nil, errSandboxRPCPending
}
func (*sandboxRPCEngine) CreateVolume(context.Context, sandboxspec.SandboxConfig, string) error {
	return errSandboxRPCPending
}
func (*sandboxRPCEngine) RemoveVolume(context.Context, sandboxspec.SandboxConfig, string) error {
	return errSandboxRPCPending
}
