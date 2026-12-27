package container

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"unicode"
)

// ExecutorName is the built-in container task executor name.
const ExecutorName = "sandbox.container"

const (
	MaxOutputFiles      = 64
	MaxOutputFileBytes  = 128 << 20
	MaxOutputTotalBytes = 512 << 20
	MaxInputTotalBytes  = 512 << 20
	MaxProbeOutputBytes = 4 << 10
)

const (
	defaultProbeIntervalSeconds  = 5
	defaultProbeTimeoutSeconds   = 3
	defaultProbeSuccessThreshold = 1
	defaultProbeFailureThreshold = 3
	defaultGraceSeconds          = 15
	defaultNetwork               = "none"
	defaultMode                  = "oneshot"
)

var supportedContainerRuntimes = []string{"podman", "docker", "nerdctl", "katacontainer"}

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

func decodePayload(raw json.RawMessage) (ContainerTaskPayload, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return ContainerTaskPayload{}, errors.New("sandbox.container: payload is required")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var payload ContainerTaskPayload
	if err := decoder.Decode(&payload); err != nil {
		return ContainerTaskPayload{}, fmt.Errorf("sandbox.container: decode payload: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return ContainerTaskPayload{}, errors.New("sandbox.container: payload must contain a single JSON object")
		}
		return ContainerTaskPayload{}, fmt.Errorf("sandbox.container: trailing payload data: %w", err)
	}
	if err := payload.validate(); err != nil {
		return ContainerTaskPayload{}, fmt.Errorf("sandbox.container: invalid payload: %w", err)
	}
	payload.applyDefaults()
	return payload, nil
}

func (p ContainerTaskPayload) validate() error {
	if err := validateRuntime(p.Runtime); err != nil {
		return err
	}
	if err := validateImage(p.Image); err != nil {
		return err
	}
	if err := validateCommand(p.Command); err != nil {
		return err
	}
	if err := validateWorkingDir(p.WorkingDir); err != nil {
		return err
	}
	if err := validateEnv(p.Env); err != nil {
		return err
	}
	if err := validateNetwork(p.Network); err != nil {
		return err
	}
	if err := validateMode(p.Mode); err != nil {
		return err
	}
	if err := validateExposePorts(p.ExposePorts); err != nil {
		return err
	}
	if err := validateGraceSeconds(p.GraceSeconds); err != nil {
		return err
	}
	if err := validateReadinessProbe(p.ReadinessProbe); err != nil {
		return err
	}
	return validateOutputPaths(p.OutputPaths)
}

func validateRuntime(runtime string) error {
	switch runtime {
	case "", "podman", "docker", "nerdctl", "katacontainer":
		return nil
	default:
		return fmt.Errorf("unsupported runtime %q", runtime)
	}
}

func validateImage(image string) error {
	if image == "" {
		return errors.New("image is required")
	}
	for _, r := range image {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("image %q must not contain whitespace or control characters", image)
		}
	}
	return nil
}

func validateCommand(command []string) error {
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return errors.New("command is required and must have a non-blank first element")
	}
	return nil
}

func validateWorkingDir(workingDir string) error {
	if workingDir == "" {
		return nil
	}
	if strings.ContainsAny(workingDir, "\\\x00\r\n") {
		return fmt.Errorf("working_dir %q contains forbidden characters", workingDir)
	}
	if !path.IsAbs(workingDir) || path.Clean(workingDir) != workingDir {
		return fmt.Errorf("working_dir %q must be a clean absolute POSIX path", workingDir)
	}
	for _, segment := range strings.Split(workingDir, "/") {
		if segment == ".." {
			return fmt.Errorf("working_dir %q must not contain parent segments", workingDir)
		}
	}
	return nil
}

func validateEnv(env map[string]string) error {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := env[key]
		if key == "" {
			return errors.New("env key must not be empty")
		}
		if strings.ContainsAny(key, "=\x00\r\n") {
			return fmt.Errorf("env key %q contains forbidden characters", key)
		}
		if strings.ContainsRune(value, '\x00') {
			return fmt.Errorf("env value for %q contains NUL", key)
		}
	}
	return nil
}

func validateNetwork(network string) error {
	switch network {
	case "", "none", "bridge":
		return nil
	default:
		return fmt.Errorf("unsupported network %q", network)
	}
}

func validateMode(mode string) error {
	switch mode {
	case "", "oneshot", "service":
		return nil
	default:
		return fmt.Errorf("unsupported mode %q", mode)
	}
}

func validateExposePorts(ports []uint32) error {
	for _, port := range ports {
		if port < 1 || port > 65535 {
			return fmt.Errorf("expose_ports contains invalid port %d", port)
		}
	}
	return nil
}

func validateGraceSeconds(graceSeconds int) error {
	if graceSeconds < 0 || graceSeconds > 300 {
		return fmt.Errorf("grace_seconds %d must be 0 or within [1, 300]", graceSeconds)
	}
	return nil
}

func validateReadinessProbe(probe *ReadinessProbe) error {
	if probe == nil {
		return nil
	}
	if len(probe.Command) == 0 || strings.TrimSpace(probe.Command[0]) == "" {
		return errors.New("readiness_probe.command is required and must have a non-blank first element")
	}
	if probe.IntervalSeconds < 0 || probe.IntervalSeconds > 300 {
		return fmt.Errorf("readiness_probe.interval_seconds %d must be 0 or within [1, 300]", probe.IntervalSeconds)
	}
	if probe.TimeoutSeconds < 0 || probe.TimeoutSeconds > 60 {
		return fmt.Errorf("readiness_probe.timeout_seconds %d must be 0 or within [1, 60]", probe.TimeoutSeconds)
	}
	if probe.SuccessThreshold < 0 || probe.SuccessThreshold > 10 {
		return fmt.Errorf("readiness_probe.success_threshold %d must be 0 or within [1, 10]", probe.SuccessThreshold)
	}
	if probe.FailureThreshold < 0 || probe.FailureThreshold > 10 {
		return fmt.Errorf("readiness_probe.failure_threshold %d must be 0 or within [1, 10]", probe.FailureThreshold)
	}
	return nil
}

func validateOutputPaths(outputs []OutputArtifact) error {
	if len(outputs) > MaxOutputFiles {
		return fmt.Errorf("output_paths exceeds %d entries", MaxOutputFiles)
	}
	seenNames := make(map[string]struct{}, len(outputs))
	seenPaths := make(map[string]struct{}, len(outputs))
	for _, output := range outputs {
		if strings.TrimSpace(output.Name) == "" {
			return errors.New("output_paths entry requires a non-empty name")
		}
		if err := validateRelativePath(output.RelPath); err != nil {
			return fmt.Errorf("output_paths[%q]: %w", output.Name, err)
		}
		if _, exists := seenNames[output.Name]; exists {
			return fmt.Errorf("output_paths contains duplicate name %q", output.Name)
		}
		if _, exists := seenPaths[output.RelPath]; exists {
			return fmt.Errorf("output_paths contains duplicate rel_path %q", output.RelPath)
		}
		seenNames[output.Name] = struct{}{}
		seenPaths[output.RelPath] = struct{}{}
	}
	return nil
}

func validateRelativePath(rel string) error {
	if rel == "" || strings.TrimSpace(rel) == "" {
		return errors.New("relative path must not be empty")
	}
	if strings.ContainsAny(rel, "\\\x00\r\n") {
		return fmt.Errorf("relative path %q contains forbidden characters", rel)
	}
	if strings.HasPrefix(rel, "/") || path.IsAbs(rel) {
		return fmt.Errorf("relative path %q must be relative", rel)
	}
	if len(rel) >= 2 && isASCIIAlpha(rel[0]) && rel[1] == ':' {
		return fmt.Errorf("relative path %q must not contain a drive letter", rel)
	}
	for _, segment := range strings.Split(rel, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("relative path %q contains invalid segment %q", rel, segment)
		}
	}
	if path.Clean(rel) != rel {
		return fmt.Errorf("relative path %q must be clean", rel)
	}
	return nil
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func (p *ContainerTaskPayload) applyDefaults() {
	if p.Network == "" {
		p.Network = defaultNetwork
	}
	if p.Mode == "" {
		p.Mode = defaultMode
	}
	if p.GraceSeconds == 0 {
		p.GraceSeconds = defaultGraceSeconds
	}
	if p.ReadinessProbe == nil {
		return
	}
	if p.ReadinessProbe.IntervalSeconds == 0 {
		p.ReadinessProbe.IntervalSeconds = defaultProbeIntervalSeconds
	}
	if p.ReadinessProbe.TimeoutSeconds == 0 {
		p.ReadinessProbe.TimeoutSeconds = defaultProbeTimeoutSeconds
	}
	if p.ReadinessProbe.SuccessThreshold == 0 {
		p.ReadinessProbe.SuccessThreshold = defaultProbeSuccessThreshold
	}
	if p.ReadinessProbe.FailureThreshold == 0 {
		p.ReadinessProbe.FailureThreshold = defaultProbeFailureThreshold
	}
}
