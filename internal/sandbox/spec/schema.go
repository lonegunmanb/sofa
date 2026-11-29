package spec

import (
	"fmt"
	"math"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/lonegunmanb/golden"
	"github.com/zclconf/go-cty/cty"
)

var memoryPattern = regexp.MustCompile(`(?i)^[1-9][0-9]*(b|k|m|g|kb|mb|gb|kib|mib|gib)?$`)

// HostRuntime is the sandbox runtime that executes workers directly on the host.
const HostRuntime = "host"

// Defaults applied to an omitted container_nesting field. They keep the nested
// engine contract deterministic across plans.
const (
	DefaultNestedPodmanImage     = "quay.io/podman/stable:v5.4"
	DefaultNestedDockerImage     = "docker:27-dind-rootless"
	DefaultNestingStartupTimeout = "45s"
)

type MountSpec struct {
	Source   string
	Target   string
	ReadOnly bool
}

type ResourcesSpec struct {
	CPUs   string `json:"cpus"`
	Memory string `json:"memory"`
}

// ContainerNestingSpec is the resolved nested container engine contract for a
// sandbox. Only the isolation sidecar may be privileged; the Worker, Gatekeeper
// and QC main containers always stay unprivileged.
type ContainerNestingSpec struct {
	Runtime        string         `json:"runtime"`
	Image          string         `json:"image"`
	Privileged     bool           `json:"privileged"`
	StartupTimeout string         `json:"startup_timeout"`
	RegistryMirror string         `json:"registry_mirror,omitempty"`
	Resources      *ResourcesSpec `json:"resources,omitempty"`
}

type SandboxConfig struct {
	Runtime          string
	Image            string
	Network          string
	Mounts           []MountSpec
	Resources        *ResourcesSpec
	ContainerNesting *ContainerNestingSpec `json:"ContainerNesting,omitempty"`
}

func (c SandboxConfig) Validate() error {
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
		if c.Resources != nil {
			return fmt.Errorf("sandbox with runtime %q must not declare resources", c.Runtime)
		}
		if c.Network != "host" {
			return fmt.Errorf("sandbox with runtime %q only supports network = %q", c.Runtime, "host")
		}
		return nil
	case "podman", "docker", "nerdctl", "kirk":
	default:
		return fmt.Errorf("sandbox runtime must be podman, docker, nerdctl, kirk, or host")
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
		if !mount.ReadOnly {
			return fmt.Errorf("sandbox mount %q must set read_only = true", target)
		}
	}
	return validateResources(c.Resources)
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
	case "podman", "docker", "nerdctl":
	default:
		return fmt.Errorf("sandbox container_nesting is only supported with runtime podman, docker, or nerdctl (got %q)", c.Runtime)
	}
	nesting := c.ContainerNesting
	switch nesting.Runtime {
	case "podman", "docker":
	default:
		return fmt.Errorf("sandbox container_nesting runtime must be podman or docker")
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
	return validateResources(nesting.Resources)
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

type MountBlock struct {
	Source   string `hcl:"source"`
	Target   string `hcl:"target"`
	ReadOnly *bool  `hcl:"read_only,optional"`
}

type ResourcesBlock struct {
	CPUs   string `hcl:"cpus,optional"`
	Memory string `hcl:"memory,optional"`
}

type ContainerNestingBlock struct {
	Runtime        *string          `hcl:"runtime,optional"`
	Image          *string          `hcl:"image,optional"`
	Privileged     *bool            `hcl:"privileged,optional"`
	StartupTimeout *string          `hcl:"startup_timeout,optional"`
	RegistryMirror *string          `hcl:"registry_mirror,optional"`
	ResourceBlocks []ResourcesBlock `hcl:"resources,block"`
}

type SandboxBlock struct {
	*golden.BaseBlock
	Runtime        string                  `hcl:"runtime"`
	Image          *string                 `hcl:"image,optional"`
	Network        *string                 `hcl:"network,optional"`
	MountBlocks    []MountBlock            `hcl:"mount,block"`
	ResourceBlocks []ResourcesBlock        `hcl:"resources,block"`
	NestingBlocks  []ContainerNestingBlock `hcl:"container_nesting,block"`
	planned        cty.Value
	plannedConfig  *SandboxConfig
}

func (b *SandboxBlock) Type() string            { return "" }
func (b *SandboxBlock) BlockType() string       { return "sandbox" }
func (b *SandboxBlock) AddressLength() int      { return 2 }
func (b *SandboxBlock) CanExecutePrePlan() bool { return false }

// image returns the configured image or the empty string when the attribute is absent.
func (b *SandboxBlock) image() string {
	if b.Image == nil {
		return ""
	}
	return *b.Image
}

// defaultNetwork returns the runtime-specific default network.
func (b *SandboxBlock) defaultNetwork() string {
	if b.Runtime == HostRuntime {
		return HostRuntime
	}
	return "bridge"
}

func (b *SandboxBlock) network() string {
	if b.Network != nil {
		return *b.Network
	}
	return b.defaultNetwork()
}

// containerNestingSpec resolves the optional container_nesting block into the
// effective nested engine contract. It is the single source of truth shared by
// ExecuteDuringPlan and SandboxConfig so defaults can never drift.
func containerNestingSpec(b *SandboxBlock) (*ContainerNestingSpec, error) {
	if len(b.NestingBlocks) == 0 {
		return nil, nil
	}
	if len(b.NestingBlocks) > 1 {
		return nil, fmt.Errorf("sandbox must have at most one container_nesting block")
	}
	nesting := b.NestingBlocks[0]
	if len(nesting.ResourceBlocks) > 1 {
		return nil, fmt.Errorf("sandbox container_nesting must have at most one resources block")
	}

	runtimeName := "podman"
	if b.Runtime == "docker" {
		runtimeName = "docker"
	}
	if nesting.Runtime != nil {
		runtimeName = *nesting.Runtime
	}

	image := DefaultNestedPodmanImage
	if runtimeName == "docker" {
		image = DefaultNestedDockerImage
	}
	if nesting.Image != nil {
		image = *nesting.Image
	}

	privileged := true
	if nesting.Privileged != nil {
		privileged = *nesting.Privileged
	}

	startupTimeout := DefaultNestingStartupTimeout
	if nesting.StartupTimeout != nil {
		startupTimeout = *nesting.StartupTimeout
	}

	spec := &ContainerNestingSpec{
		Runtime:        runtimeName,
		Image:          image,
		Privileged:     privileged,
		StartupTimeout: startupTimeout,
	}
	if nesting.RegistryMirror != nil {
		spec.RegistryMirror = *nesting.RegistryMirror
	}
	if len(nesting.ResourceBlocks) == 1 {
		spec.Resources = &ResourcesSpec{
			CPUs:   nesting.ResourceBlocks[0].CPUs,
			Memory: nesting.ResourceBlocks[0].Memory,
		}
	}
	return spec, nil
}

func (b *SandboxBlock) ExecuteDuringPlan() error {
	if b.Runtime == HostRuntime {
		if b.Image != nil {
			return fmt.Errorf("sandbox with runtime %q must not set image", b.Runtime)
		}
		if len(b.MountBlocks) > 0 {
			return fmt.Errorf("sandbox with runtime %q must not declare mount blocks", b.Runtime)
		}
		if len(b.ResourceBlocks) > 0 {
			return fmt.Errorf("sandbox with runtime %q must not declare resources", b.Runtime)
		}
	}
	if len(b.ResourceBlocks) > 1 {
		return fmt.Errorf("sandbox must have at most one resources block")
	}
	nesting, err := containerNestingSpec(b)
	if err != nil {
		return err
	}
	network := b.network()
	mounts := make([]MountSpec, len(b.MountBlocks))
	for index, mount := range b.MountBlocks {
		readOnly := true
		if mount.ReadOnly != nil {
			readOnly = *mount.ReadOnly
		}
		mounts[index] = MountSpec{Source: mount.Source, Target: mount.Target, ReadOnly: readOnly}
	}
	var resources *ResourcesSpec
	if len(b.ResourceBlocks) == 1 {
		resources = &ResourcesSpec{
			CPUs:   b.ResourceBlocks[0].CPUs,
			Memory: b.ResourceBlocks[0].Memory,
		}
	}
	config := SandboxConfig{
		Runtime:          b.Runtime,
		Image:            b.image(),
		Network:          network,
		Mounts:           mounts,
		Resources:        resources,
		ContainerNesting: nesting,
	}
	if err := config.Validate(); err != nil {
		return err
	}
	plannedConfig := cloneSandboxConfig(config)
	b.plannedConfig = &plannedConfig
	b.planned = cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal(b.CanonicalAddress()),
		"kind":    cty.StringVal("sandbox"),
		"name":    cty.StringVal(b.Name()),
		"runtime": cty.StringVal(config.Runtime),
		"image":   cty.StringVal(config.Image),
		"network": cty.StringVal(config.Network),
	})
	return nil
}

// CanonicalAddress returns the module-qualified canonical address when nested in a child module.
func (b *SandboxBlock) CanonicalAddress() string {
	if b.BaseBlock != nil {
		if provider, ok := b.Config().(interface{ CanonicalAddress(string) string }); ok {
			return provider.CanonicalAddress(b.Address())
		}
	}
	return b.Address()
}

func (b *SandboxBlock) Value() cty.Value {
	if b.planned == cty.NilVal {
		return cty.DynamicVal
	}
	return b.planned
}

func (b *SandboxBlock) SandboxConfig() SandboxConfig {
	if b.plannedConfig != nil {
		return cloneSandboxConfig(*b.plannedConfig)
	}
	network := b.network()
	mounts := make([]MountSpec, len(b.MountBlocks))
	for index, mount := range b.MountBlocks {
		readOnly := true
		if mount.ReadOnly != nil {
			readOnly = *mount.ReadOnly
		}
		mounts[index] = MountSpec{Source: mount.Source, Target: mount.Target, ReadOnly: readOnly}
	}
	var resources *ResourcesSpec
	if len(b.ResourceBlocks) == 1 {
		resources = &ResourcesSpec{CPUs: b.ResourceBlocks[0].CPUs, Memory: b.ResourceBlocks[0].Memory}
	}
	// SandboxConfig has no error channel; the authoritative rejection path is
	// ExecuteDuringPlan. An unresolvable nesting block simply yields nil here.
	nesting, err := containerNestingSpec(b)
	if err != nil {
		nesting = nil
	}
	return SandboxConfig{
		Runtime: b.Runtime, Image: b.image(),
		Network: network, Mounts: mounts, Resources: resources,
		ContainerNesting: nesting,
	}
}

func cloneSandboxConfig(config SandboxConfig) SandboxConfig {
	result := config
	result.Mounts = append([]MountSpec{}, config.Mounts...)
	result.Resources = cloneResourcesSpec(config.Resources)
	result.ContainerNesting = cloneContainerNestingSpec(config.ContainerNesting)
	return result
}

func cloneResourcesSpec(resources *ResourcesSpec) *ResourcesSpec {
	if resources == nil {
		return nil
	}
	cloned := *resources
	return &cloned
}

func cloneContainerNestingSpec(nesting *ContainerNestingSpec) *ContainerNestingSpec {
	if nesting == nil {
		return nil
	}
	cloned := *nesting
	cloned.Resources = cloneResourcesSpec(nesting.Resources)
	return &cloned
}

var _ golden.PlanBlock = (*SandboxBlock)(nil)
var _ golden.SingleValueBlock = (*SandboxBlock)(nil)
