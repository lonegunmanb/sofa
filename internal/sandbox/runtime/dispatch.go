package runtime

import (
	"context"
	"io"
	"strings"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
)

// DispatchEngineOptions configures a DispatchEngine with its host and container sub-engines.
type DispatchEngineOptions struct {
	Host      *HostEngine
	Container *PodmanEngine
}

// DispatchEngine selects host or container execution per call while exposing the unchanged Engine
// interface. DetectPlatform reports the host platform so host-only development never requires a
// container runtime; container-target detection stays available via PodmanEngine.DetectPlatform.
type DispatchEngine struct {
	host      *HostEngine
	container *PodmanEngine
}

// NewDispatchEngine constructs a DispatchEngine, defaulting any nil sub-engine.
func NewDispatchEngine(opts DispatchEngineOptions) *DispatchEngine {
	host := opts.Host
	if host == nil {
		host = NewHostEngine(HostEngineOptions{})
	}
	container := opts.Container
	if container == nil {
		container = NewPodmanEngine(PodmanEngineOptions{})
	}
	return &DispatchEngine{host: host, container: container}
}

var _ Engine = (*DispatchEngine)(nil)

// DetectPlatform returns the host GOOS/GOARCH via the host engine.
func (d *DispatchEngine) DetectPlatform(ctx context.Context) (Platform, error) {
	return d.host.DetectPlatform(ctx)
}

// Exec routes an empty/whitespace containerName to host execution and any other name to the
// container engine, which requires a container.
func (d *DispatchEngine) Exec(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader) (ExecResult, error) {
	if strings.TrimSpace(containerName) == "" {
		return d.host.Exec(ctx, containerName, workDir, command, env, stdin)
	}
	return d.container.Exec(ctx, containerName, workDir, command, env, stdin)
}

// RunGatekeepers selects host execution exactly when the sandbox runtime is host.
func (d *DispatchEngine) RunGatekeepers(ctx context.Context, spec GatekeeperRunSpec, gatekeepers []workerspec.GatekeeperConfig) (*GatekeeperFailure, error) {
	if spec.Sandbox.Runtime == sandboxspec.HostRuntime {
		return d.host.RunGatekeepers(ctx, spec, gatekeepers)
	}
	return d.container.RunGatekeepers(ctx, spec, gatekeepers)
}
