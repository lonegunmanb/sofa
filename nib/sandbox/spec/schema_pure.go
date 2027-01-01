package spec

import (
	"fmt"
	"maps"
	"math"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sched"
)

var (
	memoryPattern                  = regexp.MustCompile(`(?i)^[1-9][0-9]*(b|k|m|g|kb|mb|gb|kib|mib|gib)?$`)
	containerNestingEnvNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Container sandbox runtimes. katacontainer is driven through nerdctl by default, but the optional
// `driver` attribute can select the Docker CLI instead; both keep its own scheduler-visible name.
const (
	PodmanRuntime  = "podman"
	DockerRuntime  = "docker"
	NerdctlRuntime = "nerdctl"
	KataRuntime    = "katacontainer"
	// HostRuntime is the sandbox runtime that executes workers directly on the host.
	HostRuntime = "host"
)

// Sandbox driver values. Only katacontainer accepts a driver and both values select the CLI that
// owns the Kata OCI runtime; an omitted driver keeps the historical nerdctl behaviour.
const (
	KataNerdctlDriver = "nerdctl"
	KataDockerDriver  = "docker"
)

// Defaults applied to an omitted container_nesting field. They keep the nested
// engine contract deterministic across plans.
const (
	DefaultNestedPodmanImage       = "quay.io/podman/stable:v5.4"
	DefaultNestedDockerImage       = "docker:27-dind-rootless"
	DefaultNestedIsolatedDockerImg = "docker:27-dind"
	DefaultNestingStartupTimeout   = "45s"
)

// Scheduling attributes that carry a well-known meaning for the runtime demand.
const (
	AttrRuntime       = "runtime"
	AttrCPUNestedVirt = "cpu.nested_virt"
	// AttrKataDriver is the worker capability attribute advertising which CLIs can drive the Kata
	// OCI runtime ("docker", "nerdctl", or both). A katacontainer sandbox constrains it to the
	// effective driver so a docker-driven task can never land on a nerdctl-only worker.
	AttrKataDriver = "kata.driver"
)

// IsIsolatedKernelRuntime reports whether runtimeName runs workloads inside an isolated
// guest VM kernel (Kata) controlled via nerdctl.
func IsIsolatedKernelRuntime(runtimeName string) bool {
	switch strings.ToLower(strings.TrimSpace(runtimeName)) {
	case KataRuntime:
		return true
	default:
		return false
	}
}

type MountSpec struct {
	Source   string
	Target   string
	ReadOnly bool
	Overlay  bool `json:",omitempty"`
}

// ConstraintSpec is one hard scheduling predicate over a node or device attribute.
type ConstraintSpec struct {
	Attribute string `json:"attribute"`
	Operator  string `json:"operator,omitempty"`
	Value     string `json:"value,omitempty"`
}

// AffinitySpec is one weighted soft scheduling preference. Weight is a required
// non-zero value inside [-100, 100].
type AffinitySpec struct {
	Attribute string `json:"attribute"`
	Operator  string `json:"operator,omitempty"`
	Value     string `json:"value,omitempty"`
	Weight    int    `json:"weight"`
}

// DeviceSpec requests Count identical devices matching the hierarchical device
// name grammar: "gpu", "<vendor>/gpu" or "<vendor>/gpu/<model>".
type DeviceSpec struct {
	Name        string           `json:"name"`
	Count       int              `json:"count"`
	Constraints []ConstraintSpec `json:"constraints,omitempty"`
	Affinities  []AffinitySpec   `json:"affinities,omitempty"`
}

// AllocatedDevice is one concrete device the scheduler handed to a single lease. It is never
// decoded from HCL: the scheduler produces it, and the sandbox adapters only render it as a CDI
// device flag or a CUDA_VISIBLE_DEVICES entry.
type AllocatedDevice = model.AllocatedDevice

type ResourcesSpec struct {
	CPUs    string       `json:"cpus"`
	Memory  string       `json:"memory"`
	Devices []DeviceSpec `json:"devices,omitempty"`
}

// ContainerNestingSpec is the resolved nested container engine contract for a
// sandbox. Only the isolation sidecar may be privileged; the Worker and main
// workload containers always stay unprivileged.
type ContainerNestingSpec struct {
	Runtime        string            `json:"runtime"`
	Image          string            `json:"image"`
	Privileged     bool              `json:"privileged"`
	StartupTimeout string            `json:"startup_timeout"`
	RegistryMirror string            `json:"registry_mirror,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	EnvRefs        map[string]string `json:"env_refs,omitempty"`
	Resources      *ResourcesSpec    `json:"resources,omitempty"`
}

type SandboxConfig struct {
	Runtime string
	Image   string
	Network string
	// Driver optionally selects the CLI that drives an isolated-kernel runtime. It is only valid
	// for runtime = "katacontainer" and defaults to KataNerdctlDriver when empty.
	Driver           string
	Mounts           []MountSpec
	Constraints      []ConstraintSpec `json:"constraints,omitempty"`
	Affinities       []AffinitySpec   `json:"affinities,omitempty"`
	Resources        *ResourcesSpec
	ContainerNesting *ContainerNestingSpec `json:"ContainerNesting,omitempty"`
}

// EffectiveKataDriver returns the normalized CLI that drives this sandbox, or "" for every
// non-isolated-kernel runtime. An omitted driver keeps the historical nerdctl behaviour.
func (c SandboxConfig) EffectiveKataDriver() string {
	if !IsIsolatedKernelRuntime(c.Runtime) {
		return ""
	}
	driver := strings.ToLower(strings.TrimSpace(c.Driver))
	if driver == "" {
		return KataNerdctlDriver
	}
	return driver
}

func (c SandboxConfig) Validate() error {
	if err := c.validateDriver(); err != nil {
		return err
	}
	if c.ContainerNesting != nil {
		if err := c.validateContainerNesting(); err != nil {
			return err
		}
	}
	switch c.Runtime {
	case "host":
		if c.Image != "" {
			return fmt.Errorf("sandbox with runtime %q must not set image", c.Runtime)
		}
		if len(c.Mounts) > 0 {
			return fmt.Errorf("sandbox with runtime %q must not declare mount blocks", c.Runtime)
		}
		if c.Network != "host" {
			return fmt.Errorf("sandbox with runtime %q only supports network = %q", c.Runtime, "host")
		}
		return c.validateScheduling()
	case PodmanRuntime, DockerRuntime, NerdctlRuntime, KataRuntime, "kirk":
	default:
		return fmt.Errorf("sandbox runtime must be podman, docker, nerdctl, katacontainer, kirk, or host")
	}
	if c.Image == "" {
		return fmt.Errorf("sandbox image is required")
	}
	if strings.IndexFunc(c.Image, unicode.IsSpace) >= 0 {
		return fmt.Errorf("sandbox image must not contain whitespace")
	}
	switch c.Network {
	case "none", "bridge", "host":
	default:
		return fmt.Errorf("sandbox network must be none, bridge, or host")
	}
	if IsIsolatedKernelRuntime(c.Runtime) && c.Network != "bridge" {
		return fmt.Errorf(
			"sandbox with runtime %q only supports network = %q (got %q): isolated-kernel runtimes require loopback port forwarding for harness plugins",
			c.Runtime, "bridge", c.Network,
		)
	}
	if err := c.validateMounts(); err != nil {
		return err
	}
	return c.validateScheduling()
}

func (c SandboxConfig) validateMounts() error {
	targets := map[string]struct{}{}
	for _, mount := range c.Mounts {
		if strings.TrimSpace(mount.Source) == "" {
			return fmt.Errorf("sandbox mount source is required")
		}
		if !strings.HasPrefix(mount.Target, "/") {
			return fmt.Errorf("sandbox mount target must be an absolute path")
		}
		target := path.Clean(mount.Target)
		if target == "/" {
			return fmt.Errorf("sandbox mount target must not be the container root")
		}
		if target == "/workspace" || strings.HasPrefix(target, "/workspace/") ||
			target == "/.sofa" || strings.HasPrefix(target, "/.sofa/") {
			return fmt.Errorf("sandbox mount target %q conflicts with a reserved mount", target)
		}
		if _, exists := targets[target]; exists {
			return fmt.Errorf("sandbox mount target %q is duplicated", target)
		}
		targets[target] = struct{}{}
		if mount.Overlay {
			if c.Runtime != PodmanRuntime {
				return fmt.Errorf("sandbox mount %q: overlay = true is only supported with runtime = %q", target, PodmanRuntime)
			}
			if mount.ReadOnly {
				return fmt.Errorf("sandbox mount %q cannot combine overlay = true with read_only = true", target)
			}
			if strings.Contains(mount.Source, ":") || strings.Contains(mount.Target, ":") || strings.Contains(target, ":") {
				return fmt.Errorf(
					"sandbox mount %q: overlay = true requires colon-free source and target paths because Podman renders overlay mounts as -v <source>:<target>:O",
					target,
				)
			}
		}
		if !mount.ReadOnly && !mount.Overlay {
			return fmt.Errorf("sandbox mount %q must set read_only = true", target)
		}
	}
	return nil
}

// ValidateMounts validates only the sandbox.mount entries, independent of the sandbox image or
// network. It is used by execution-side callers that must fail closed on invalid mount modes
// before handing the configuration to a container engine.
func (c SandboxConfig) ValidateMounts() error {
	return c.validateMounts()
}

// isKnownSandboxRuntime reports whether runtimeName is part of the frozen runtime set. An unknown
// runtime is rejected later with the canonical runtime diagnostic.
func isKnownSandboxRuntime(runtimeName string) bool {
	switch runtimeName {
	case PodmanRuntime, DockerRuntime, NerdctlRuntime, KataRuntime, HostRuntime, "kirk":
		return true
	default:
		return false
	}
}

// validateDriver enforces the optional driver contract: an isolated-kernel sandbox accepts ""
// (the historical nerdctl default), "nerdctl" or "docker", while every other runtime rejects the
// attribute outright because their CLI is implied by the runtime itself.
func (c SandboxConfig) validateDriver() error {
	if !isKnownSandboxRuntime(c.Runtime) {
		return nil
	}
	driver := strings.ToLower(strings.TrimSpace(c.Driver))
	if IsIsolatedKernelRuntime(c.Runtime) {
		switch driver {
		case "", KataNerdctlDriver, KataDockerDriver:
			return nil
		default:
			return fmt.Errorf("sandbox driver must be %q or %q for runtime = %q (got %q)",
				KataNerdctlDriver, KataDockerDriver, c.Runtime, driver)
		}
	}
	if driver != "" {
		return fmt.Errorf("sandbox attribute driver is only supported when runtime = %q (got runtime = %q)",
			KataRuntime, c.Runtime)
	}
	return nil
}

// validateScheduling is the single source of truth for resources plus the
// constraint/affinity/device contract. Container and host sandboxes share it.
func (c SandboxConfig) validateScheduling() error {
	if err := validateResources(c.Resources); err != nil {
		return err
	}
	for _, constraint := range c.Constraints {
		if err := validateConstraintSpec("constraint", "node", constraint); err != nil {
			return err
		}
	}
	for _, affinity := range c.Affinities {
		if err := validateAffinitySpec("affinity", "node", affinity); err != nil {
			return err
		}
	}
	if c.Resources == nil {
		return nil
	}
	return validateDeviceSpecs(c.Runtime, c.Resources.Devices)
}

// Scheduling attribute allowlists. Node constraints may additionally use any
// "meta.<key>" attribute with a non-empty key.
var (
	nodeConstraintAttributes = map[string]struct{}{
		"os":              {},
		"arch":            {},
		"hostname":        {},
		"cpu.model":       {},
		"cpu.cores":       {},
		AttrCPUNestedVirt: {},
		"memory.total":    {},
		AttrRuntime:       {},
		AttrKataDriver:    {},
	}
	deviceConstraintAttributes = map[string]struct{}{
		"vendor": {},
		"type":   {},
		"model":  {},
		"memory": {},
		"is_mig": {},
	}
)

func schedulingAttributes(domain string) map[string]struct{} {
	if domain == "device" {
		return deviceConstraintAttributes
	}
	return nodeConstraintAttributes
}

// validateConstraintAttribute enforces the non-empty/no-interpolation/no-whitespace
// rules plus the frozen per-domain attribute allowlist.
func validateConstraintAttribute(kind, domain, attribute string) error {
	if attribute == "" {
		return fmt.Errorf("sandbox %s attribute must not be empty", kind)
	}
	if strings.Contains(attribute, "${") {
		return fmt.Errorf("sandbox %s attribute %q must not use ${...} interpolation; write the bare attribute name", kind, attribute)
	}
	if strings.IndexFunc(attribute, unicode.IsSpace) >= 0 {
		return fmt.Errorf("sandbox %s attribute %q must not contain whitespace", kind, attribute)
	}
	if _, ok := schedulingAttributes(domain)[attribute]; ok {
		return nil
	}
	if domain != "device" && strings.HasPrefix(attribute, "meta.") && strings.TrimPrefix(attribute, "meta.") != "" {
		return nil
	}
	return fmt.Errorf("sandbox %s attribute %q is not a supported %s attribute", kind, attribute, domain)
}

// normalizeSchedulingOperator returns the effective operator, defaulting to "=".
func normalizeSchedulingOperator(operator string) string {
	if strings.TrimSpace(operator) == "" {
		return "="
	}
	return operator
}

func validateConstraintSpec(kind, domain string, spec ConstraintSpec) error {
	if err := validateConstraintAttribute(kind, domain, spec.Attribute); err != nil {
		return err
	}
	operator := normalizeSchedulingOperator(spec.Operator)
	switch operator {
	case "is_set", "is_not_set":
		if strings.TrimSpace(spec.Value) != "" {
			return fmt.Errorf("sandbox %s operator %q does not take a value", kind, operator)
		}
	default:
		if strings.TrimSpace(spec.Value) == "" {
			return fmt.Errorf("sandbox %s operator %q requires a value", kind, operator)
		}
	}
	// Delegate operator syntax plus regexp/version compilation to wontonsched so
	// the scheduler and the plan validator can never disagree.
	constraint := sched.Constraint{LTarget: spec.Attribute, Operand: operator, RTarget: spec.Value}
	if err := constraint.Validate(); err != nil {
		return fmt.Errorf("sandbox %s: %w", kind, err)
	}
	return nil
}

func validateAffinitySpec(kind, domain string, spec AffinitySpec) error {
	constraint := ConstraintSpec{Attribute: spec.Attribute, Operator: spec.Operator, Value: spec.Value}
	if err := validateConstraintSpec(kind, domain, constraint); err != nil {
		return err
	}
	if spec.Weight == 0 {
		return fmt.Errorf("sandbox affinity weight must not be zero")
	}
	if spec.Weight < -100 || spec.Weight > 100 {
		return fmt.Errorf("sandbox affinity weight %d must be within [-100, 100]", spec.Weight)
	}
	return nil
}

// validateDeviceName enforces the hierarchical device grammar documented by
// wontonsched: "gpu", "<vendor>/gpu" or "<vendor>/gpu/<model>".
func validateDeviceName(name string) error {
	malformed := fmt.Errorf("sandbox resources device name %q must be \"gpu\", \"<vendor>/gpu\", or \"<vendor>/gpu/<model>\"", name)
	parts := strings.Split(name, "/")
	if len(parts) < 1 || len(parts) > 3 {
		return malformed
	}
	for _, part := range parts {
		if strings.TrimSpace(part) == "" {
			return malformed
		}
	}
	typ := parts[0]
	if len(parts) > 1 {
		typ = parts[1]
	}
	if typ != "gpu" {
		return fmt.Errorf("sandbox resources device %q must use device type %q", name, "gpu")
	}
	return nil
}

func validateDeviceSpecs(runtimeName string, devices []DeviceSpec) error {
	if len(devices) == 0 {
		return nil
	}
	if runtimeName == "kirk" {
		return fmt.Errorf("sandbox runtime %q does not support resources.device blocks", runtimeName)
	}
	seen := make(map[string]struct{}, len(devices))
	for _, device := range devices {
		if err := validateDeviceName(device.Name); err != nil {
			return err
		}
		if _, exists := seen[device.Name]; exists {
			return fmt.Errorf("sandbox resources device %q is duplicated", device.Name)
		}
		seen[device.Name] = struct{}{}
		if device.Count < 1 {
			return fmt.Errorf("sandbox resources device %q count must be at least 1", device.Name)
		}
		for _, constraint := range device.Constraints {
			if err := validateConstraintSpec("constraint", "device", constraint); err != nil {
				return err
			}
		}
		for _, affinity := range device.Affinities {
			if err := validateAffinitySpec("affinity", "device", affinity); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateResources applies the frozen CPUs/Memory checks. Outer sandbox
// resources and nested container_nesting resources share this single helper.
func validateResources(resources *ResourcesSpec) error {
	if resources == nil {
		return nil
	}
	if resources.CPUs != "" {
		cpus, err := strconv.ParseFloat(resources.CPUs, 64)
		if err != nil || cpus <= 0 || math.IsNaN(cpus) || math.IsInf(cpus, 0) {
			return fmt.Errorf("sandbox resources cpus must be a positive number")
		}
	}
	if resources.Memory != "" && !memoryPattern.MatchString(resources.Memory) {
		return fmt.Errorf("sandbox resources memory must use a container memory size")
	}
	return nil
}

// validateContainerNesting enforces the nested engine contract. It runs before
// the outer runtime branch so a host or kirk sandbox that declares
// container_nesting is rejected with the nesting compatibility message.
func (c SandboxConfig) validateContainerNesting() error {
	switch c.Runtime {
	case PodmanRuntime, DockerRuntime, NerdctlRuntime, KataRuntime:
	default:
		return fmt.Errorf("sandbox container_nesting is only supported with runtime podman, docker, nerdctl, or katacontainer (got %q)", c.Runtime)
	}
	nesting := c.ContainerNesting
	// Nested engine resources only carry the sidecar CPU/memory quota.
	if nesting.Resources != nil && len(nesting.Resources.Devices) > 0 {
		return fmt.Errorf("sandbox container_nesting resources must not declare device blocks")
	}
	switch nesting.Runtime {
	case PodmanRuntime, DockerRuntime:
	default:
		return fmt.Errorf("sandbox container_nesting runtime must be podman or docker")
	}
	if IsIsolatedKernelRuntime(c.Runtime) && nesting.Runtime != DockerRuntime {
		return fmt.Errorf("sandbox with runtime %q only supports container_nesting runtime %q (got %q)", c.Runtime, DockerRuntime, nesting.Runtime)
	}
	if nesting.Image == "" {
		return fmt.Errorf("sandbox container_nesting image is required")
	}
	if strings.IndexFunc(nesting.Image, unicode.IsSpace) >= 0 {
		return fmt.Errorf("sandbox container_nesting image must not contain whitespace")
	}
	if timeout, err := time.ParseDuration(nesting.StartupTimeout); err != nil || timeout <= 0 {
		return fmt.Errorf("sandbox container_nesting startup_timeout must be a positive duration")
	}
	if nesting.RegistryMirror != "" {
		if err := validateRegistryMirror(nesting.RegistryMirror); err != nil {
			return err
		}
	}
	if err := validateResources(nesting.Resources); err != nil {
		return err
	}
	return validateContainerNestingEnv(nesting)
}

// validateContainerNestingEnv validates the opt-in sidecar environment maps. Literal
// values must be non-empty and free of newlines/NUL bytes; env_refs maps container
// variable names to managed environment variable names and must not overlap env.
func validateContainerNestingEnv(nesting *ContainerNestingSpec) error {
	if err := validateNestingEnvValues(nesting.Env); err != nil {
		return err
	}
	if err := validateNestingEnvRefs(nesting.EnvRefs); err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(nesting.Env)) {
		if _, exists := nesting.EnvRefs[key]; exists {
			return fmt.Errorf("sandbox container_nesting env and env_refs must not both set %q", key)
		}
	}
	return nil
}

func validateNestingEnvValues(env map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(env)) {
		if !containerNestingEnvNamePattern.MatchString(key) {
			return fmt.Errorf("sandbox container_nesting env key %q is not a valid environment variable name", key)
		}
		value := env[key]
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("sandbox container_nesting env value for key %q must not be empty", key)
		}
		if strings.ContainsAny(value, "\x00\r\n") {
			return fmt.Errorf("sandbox container_nesting env value for key %q must not contain newlines or NUL bytes", key)
		}
	}
	return nil
}

func validateNestingEnvRefs(envRefs map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(envRefs)) {
		if !containerNestingEnvNamePattern.MatchString(key) {
			return fmt.Errorf("sandbox container_nesting env_refs key %q is not a valid environment variable name", key)
		}
		ref := envRefs[key]
		if strings.TrimSpace(ref) == "" {
			return fmt.Errorf("sandbox container_nesting env_refs value for key %q must not be empty", key)
		}
		if !containerNestingEnvNamePattern.MatchString(ref) {
			return fmt.Errorf("sandbox container_nesting env_refs value %q for key %q is not a valid environment variable name", ref, key)
		}
	}
	return nil
}

// validateRegistryMirror accepts only absolute http(s) URLs without plaintext
// credentials so mirror passwords can never be committed in HCL.
func validateRegistryMirror(raw string) error {
	if strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return fmt.Errorf("sandbox container_nesting registry_mirror must be a valid http(s) URL")
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("sandbox container_nesting registry_mirror must be a valid http(s) URL")
	}
	if parsed.User != nil {
		return fmt.Errorf("sandbox container_nesting registry_mirror must not include credentials")
	}
	return nil
}

// ValidateConstraintAttribute exposes the frozen per-domain scheduling attribute
// validation for callers that own the HCL block schema.
func ValidateConstraintAttribute(kind, domain, attribute string) error {
	return validateConstraintAttribute(kind, domain, attribute)
}
