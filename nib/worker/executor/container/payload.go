package container

// ExecutorName is the built-in container task executor name.
const ExecutorName = "sandbox.container"

const (
	MaxOutputFiles      = 64
	MaxOutputFileBytes  = 128 << 20
	MaxOutputTotalBytes = 512 << 20
	MaxInputTotalBytes  = 512 << 20
	MaxProbeOutputBytes = 4 << 10
)

// OutputArtifact names an artifact relative to the container's /outputs directory.
type OutputArtifact struct {
	Name    string `json:"name"`
	RelPath string `json:"rel_path"`
}

// ReadinessProbe describes a command to run periodically inside the container.
type ReadinessProbe struct {
	Command          []string `json:"command"`
	IntervalSeconds  int      `json:"interval_seconds,omitempty"`
	TimeoutSeconds   int      `json:"timeout_seconds,omitempty"`
	SuccessThreshold int      `json:"success_threshold,omitempty"`
	FailureThreshold int      `json:"failure_threshold,omitempty"`
}

// ContainerTaskPayload describes a container task submitted to sandbox.container.
type ContainerTaskPayload struct {
	Runtime        string            `json:"runtime,omitempty"`
	Driver         string            `json:"driver,omitempty"`
	Image          string            `json:"image"`
	Command        []string          `json:"command"`
	Args           []string          `json:"args,omitempty"` //nolint:tmgocheck // Frozen optional task input field, not an API response.
	WorkingDir     string            `json:"working_dir,omitempty"`
	Env            map[string]string `json:"env,omitempty"` //nolint:tmgocheck // Frozen optional task input field, not an API response.
	Network        string            `json:"network,omitempty"`
	Mode           string            `json:"mode,omitempty"`
	ExposePorts    []uint32          `json:"expose_ports,omitempty"` //nolint:tmgocheck // Frozen optional task input field, not an API response.
	ReadinessProbe *ReadinessProbe   `json:"readiness_probe,omitempty"`
	OutputPaths    []OutputArtifact  `json:"output_paths,omitempty"` //nolint:tmgocheck // Frozen optional task input field, not an API response.
	GraceSeconds   int               `json:"grace_seconds,omitempty"`
}
