package runtime

import (
	"context"
	"errors"
	"io"

	"github.com/lonegunmanb/sofa/nib/model"
)

// GenericContainerSpec describes a detached container without a managed workspace.
type GenericContainerSpec struct {
	ContainerName    string
	Backend          ContainerBackend
	Image            string
	Command          []string
	Args             []string
	KeepAlive        bool
	WorkingDir       string
	Env              map[string]string
	Labels           map[string]string
	Network          string
	Mounts           []BindMount
	ExposePorts      []uint32
	MilliCPU         int64
	MemoryBytes      uint64
	AllocatedDevices []model.AllocatedDevice
}

// GenericContainerResult identifies the container and its published endpoints.
type GenericContainerResult struct {
	ContainerName  string
	ForwardedPorts map[uint32]uint32
	ContainerIP    string
}

// GenericSandboxEngine is the optional capability for host-managed generic sandboxes.
type GenericSandboxEngine interface {
	CreateSandboxNetwork(ctx context.Context, backend ContainerBackend, name string) error
	RemoveSandboxNetwork(ctx context.Context, backend ContainerBackend, name string) error
	StartSandboxDinDSidecar(ctx context.Context, spec GenericDinDSpec) (GenericDinDHandle, error)
	StopSandboxDinDSidecar(ctx context.Context, handle GenericDinDHandle) error
	StartGenericContainer(ctx context.Context, spec GenericContainerSpec) (GenericContainerResult, error)
	ExecStreamRaw(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader, stdout, stderr io.Writer) (ExecResult, error)
	RemoveContainer(ctx context.Context, containerName string) error
}

var _ GenericSandboxEngine = (*PodmanEngine)(nil)

var errGenericSandboxUnimplemented = errors.New("generic sandbox runtime is not implemented")

// StartGenericContainer starts a detached container with the supplied spec.
func (*PodmanEngine) StartGenericContainer(context.Context, GenericContainerSpec) (GenericContainerResult, error) {
	return GenericContainerResult{}, errGenericSandboxUnimplemented
}

// ExecStreamRaw executes a command and streams both output channels.
func (*PodmanEngine) ExecStreamRaw(context.Context, string, string, []string, map[string]string, io.Reader, io.Writer, io.Writer) (ExecResult, error) {
	return ExecResult{ExitCode: -1}, errGenericSandboxUnimplemented
}
