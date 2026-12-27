package runtime

import (
	"context"
	"io"
	"strings"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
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
var _ StreamingEngine = (*DispatchEngine)(nil)
var _ StreamingEngine = (*HostEngine)(nil)
var _ StreamingEngine = (*PodmanEngine)(nil)
var _ VolumeManager = (*DispatchEngine)(nil)
var _ GenericSandboxEngine = (*DispatchEngine)(nil)

// CreateSandboxNetwork forwards sandbox network creation to the container sub-engine.
func (d *DispatchEngine) CreateSandboxNetwork(ctx context.Context, backend ContainerBackend, name string) error {
	return d.container.CreateSandboxNetwork(ctx, backend, name)
}

// RemoveSandboxNetwork forwards sandbox network removal to the container sub-engine.
func (d *DispatchEngine) RemoveSandboxNetwork(ctx context.Context, backend ContainerBackend, name string) error {
	return d.container.RemoveSandboxNetwork(ctx, backend, name)
}

// StartSandboxDinDSidecar forwards sandbox DinD sidecar startup to the container sub-engine.
func (d *DispatchEngine) StartSandboxDinDSidecar(ctx context.Context, spec GenericDinDSpec) (GenericDinDHandle, error) {
	return d.container.StartSandboxDinDSidecar(ctx, spec)
}

// StopSandboxDinDSidecar forwards sandbox DinD sidecar teardown to the container sub-engine.
func (d *DispatchEngine) StopSandboxDinDSidecar(ctx context.Context, handle GenericDinDHandle) error {
	return d.container.StopSandboxDinDSidecar(ctx, handle)
}

// StartGenericContainer forwards generic container startup to the container sub-engine.
func (d *DispatchEngine) StartGenericContainer(ctx context.Context, spec GenericContainerSpec) (GenericContainerResult, error) {
	return d.container.StartGenericContainer(ctx, spec)
}

// ExecStreamRaw forwards raw streaming execution to the container sub-engine.
func (d *DispatchEngine) ExecStreamRaw(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader, stdout, stderr io.Writer) (ExecResult, error) {
	return d.container.ExecStreamRaw(ctx, containerName, workDir, command, env, stdin, stdout, stderr)
}

// RemoveContainer forwards exact container removal to the container sub-engine.
func (d *DispatchEngine) RemoveContainer(ctx context.Context, containerName string) error {
	return d.container.RemoveContainer(ctx, containerName)
}

// CreateVolume creates a named volume on the container sub-engine. Named volumes are a container
// concept, so a dispatch engine always forwards to its container engine; a host-only deployment
// therefore fails closed instead of pretending a volume exists.
func (d *DispatchEngine) CreateVolume(ctx context.Context, sandbox sandboxspec.SandboxConfig, name string) error {
	return d.container.CreateVolume(ctx, sandbox, name)
}

// RemoveVolume removes a named volume through the container sub-engine.
func (d *DispatchEngine) RemoveVolume(ctx context.Context, sandbox sandboxspec.SandboxConfig, name string) error {
	return d.container.RemoveVolume(ctx, sandbox, name)
}

// DetectPlatform returns the host GOOS/GOARCH via the host engine.
func (d *DispatchEngine) DetectPlatform(ctx context.Context) (Platform, error) {
	return d.host.DetectPlatform(ctx)
}

// Exec routes an empty/whitespace containerName to host execution and any other name to the
// container engine, which requires a container.
func (d *DispatchEngine) Exec(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader) (ExecResult, error) {
	return d.ExecStream(ctx, containerName, workDir, command, env, stdin, nil, nil)
}

// ExecStream routes a streaming exec the same way Exec routes a buffered one.
func (d *DispatchEngine) ExecStream(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader, stdoutStream, stderrStream io.Writer) (ExecResult, error) {
	if strings.TrimSpace(containerName) == "" {
		return d.host.ExecStream(ctx, containerName, workDir, command, env, stdin, stdoutStream, stderrStream)
	}
	return d.container.ExecStream(ctx, containerName, workDir, command, env, stdin, stdoutStream, stderrStream)
}

// RunCommands selects host execution exactly when the sandbox runtime is host.
func (d *DispatchEngine) RunCommands(ctx context.Context, spec CommandBatchSpec) (*CommandFailure, error) {
	if spec.Sandbox.Runtime == sandboxspec.HostRuntime {
		return d.host.RunCommands(ctx, spec)
	}
	return d.container.RunCommands(ctx, spec)
}

// StartManagedContainer always routes to the container engine: a shared long-lived managed
// container only exists for container runtimes.
func (d *DispatchEngine) StartManagedContainer(ctx context.Context, spec ManagedContainerSpec) (ManagedContainerHandle, error) {
	return d.container.StartManagedContainer(ctx, spec)
}

// ReapProcesses routes blank container names to the host engine (a no-op) and everything else to
// the container engine.
func (d *DispatchEngine) ReapProcesses(ctx context.Context, containerName string) error {
	if strings.TrimSpace(containerName) == "" {
		return d.host.ReapProcesses(ctx, containerName)
	}
	return d.container.ReapProcesses(ctx, containerName)
}

// StopManagedContainer routes blank container names to the host engine (a no-op) and everything
// else to the container engine.
func (d *DispatchEngine) StopManagedContainer(ctx context.Context, containerName string) error {
	if strings.TrimSpace(containerName) == "" {
		return d.host.StopManagedContainer(ctx, containerName)
	}
	return d.container.StopManagedContainer(ctx, containerName)
}
