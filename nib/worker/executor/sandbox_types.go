package executor

import "errors"

var (
	// ErrSandboxPermissionDenied indicates that host policy denied the operation.
	ErrSandboxPermissionDenied = errors.New("sandbox permission denied")
	// ErrSandboxInvalidArgument indicates a malformed sandbox operation.
	ErrSandboxInvalidArgument = errors.New("sandbox invalid argument")
	// ErrSandboxNotFound indicates an unknown sandbox or container handle.
	ErrSandboxNotFound = errors.New("sandbox resource not found")
)

// SandboxCapabilities describes the sandbox features available to the task.
type SandboxCapabilities struct {
	Endpoint             string
	ScratchDir           string
	SupportedRuntimes    []string
	DockerNestingAllowed bool
	NamedHostMounts      []string
}

// SandboxResources specifies the requested compute and device resources.
type SandboxResources struct {
	MilliCPU    int64
	MemoryBytes uint64
	Devices     []string
}

// SandboxCreateRequest specifies a task-owned sandbox.
type SandboxCreateRequest struct {
	Runtime       string
	Driver        string
	Network       string
	DockerNesting bool
	Resources     SandboxResources
	Labels        map[string]string
}

// SandboxHandle identifies the sandbox and its optional network and Docker endpoint.
type SandboxHandle struct {
	SandboxID            string
	NetworkName          string
	DockerHost           string
	DockerTLSCertSubpath string
}

// ContainerMount specifies either a scratch subpath or a named host mount.
type ContainerMount struct {
	HostSubpath   string
	NamedMount    string
	ContainerPath string
	ReadOnly      bool
}

// ContainerCreateRequest specifies a container in an existing sandbox.
type ContainerCreateRequest struct {
	SandboxID   string
	RoleName    string
	Image       string
	Command     []string
	Args        []string
	WorkingDir  string
	Env         map[string]string
	Mounts      []ContainerMount
	ExposePorts []uint32
	UseLLMProxy bool
}

// ContainerHandle identifies a created container.
type ContainerHandle struct {
	ContainerID   string
	ContainerName string
}

// ContainerStartResult describes a started container and its forwarded ports.
type ContainerStartResult struct {
	ContainerID    string
	ForwardedPorts map[uint32]uint32
	ContainerIP    string
}

// ExecStreamRequest specifies a command to run in a container.
type ExecStreamRequest struct {
	ContainerID    string
	WorkingDir     string
	Command        []string
	Env            map[string]string
	Stdin          []byte
	TimeoutSeconds int32
}

// ExecStreamChunk carries bytes from stdout or stderr.
type ExecStreamChunk struct {
	Stream string
	Data   []byte
}

// ExecStreamResult supplies the status for the terminal stream frame.
type ExecStreamResult struct {
	ExitCode     int32
	ErrorMessage string
}

// ForwardEndpointRequest selects a container port or a scratch socket.
type ForwardEndpointRequest struct {
	SandboxID         string
	ContainerID       string
	ContainerPort     uint32
	ScratchUDSSubpath string
}

// ForwardEndpointResult gives the reachable host and container endpoints.
type ForwardEndpointResult struct {
	HostEndpoint      string
	ContainerEndpoint string
}
