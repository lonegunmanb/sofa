package executor

import (
	"context"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
)

// ContainerRunRequest describes one command to run in a fresh ephemeral container.
type ContainerRunRequest struct {
	Sandbox          sandboxspec.SandboxConfig
	HostWorkspaceDir string
	BundleDir        string
	ImportsDir       string
	ToolsDir         string
	Env              map[string]string
	Command          []string
	WorkingDir       string
	Stdin            []byte
	// ToolIPCDir is the per-call out-of-band tool result root, created by the caller outside the
	// workspace so a tool can never write its result inside the work tree.
	ToolIPCDir string
}

// ContainerRunResult captures the captured output of the single command.
type ContainerRunResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// ContainerRunner runs exactly one command in a fresh ephemeral container and removes it before
// returning. Implementations must never detach, reuse, or nest containers.
type ContainerRunner interface {
	RunOnce(ctx context.Context, req ContainerRunRequest) (ContainerRunResult, error)
}
