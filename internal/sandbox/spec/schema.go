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
	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
	"github.com/zclconf/go-cty/cty"
)

var memoryPattern = regexp.MustCompile(`(?i)^[1-9][0-9]*(b|k|m|g|kb|mb|gb|kib|mib|gib)?$`)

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
type AllocatedDevice struct {
	Vendor string `json:"vendor"` // e.g. "nvidia", "apple"
	Type   string `json:"type"`   // e.g. "gpu"
	ID     string `json:"id"`     // CDI device id, e.g. "0", "GPU-<uuid>"
}

type ResourcesSpec struct {
	CPUs    string       `json:"cpus"`
	Memory  string       `json:"memory"`
	Devices []DeviceSpec `json:"devices,omitempty"`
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
	return c.validateScheduling()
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
	constraint := wontonsched.Constraint{LTarget: spec.Attribute, Operand: operator, RTarget: spec.Value}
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
	CPUs         string        `hcl:"cpus,optional"`
	Memory       string        `hcl:"memory,optional"`
	DeviceBlocks []DeviceBlock `hcl:"device,block"`
}

// ConstraintBlock decodes one `constraint {}` block.
type ConstraintBlock struct {
	Attribute string  `hcl:"attribute"`
	Operator  *string `hcl:"operator,optional"`
	Value     *string `hcl:"value,optional"`
}

// AffinityBlock decodes one `affinity {}` block.
type AffinityBlock struct {
	Attribute string  `hcl:"attribute"`
	Operator  *string `hcl:"operator,optional"`
	Value     *string `hcl:"value,optional"`
	Weight    int     `hcl:"weight"`
}

// DeviceBlock decodes one labeled `device "<name>"` block. `dynamic "device"` is
// intentionally unsupported: golden expands dynamic blocks without the label,
// which would lose the device name.
type DeviceBlock struct {
	Name             string            `hcl:",label"`
	Count            *int              `hcl:"count,optional"`
	ConstraintBlocks []ConstraintBlock `hcl:"constraint,block"`
	AffinityBlocks   []AffinityBlock   `hcl:"affinity,block"`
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
	Runtime          string                  `hcl:"runtime"`
	Image            *string                 `hcl:"image,optional"`
	Network          *string                 `hcl:"network,optional"`
	Driver           *string                 `hcl:"driver,optional"`
	MountBlocks      []MountBlock            `hcl:"mount,block"`
	ConstraintBlocks []ConstraintBlock       `hcl:"constraint,block"`
	AffinityBlocks   []AffinityBlock         `hcl:"affinity,block"`
	ResourceBlocks   []ResourcesBlock        `hcl:"resources,block"`
	NestingBlocks    []ContainerNestingBlock `hcl:"container_nesting,block"`
	planned          cty.Value
	plannedConfig    *SandboxConfig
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

// driver returns the normalized sandbox driver, or the empty string when the attribute is absent or
// blank. Normalization keeps the planned value canonical regardless of source formatting.
func (b *SandboxBlock) driver() string {
	if b.Driver == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(*b.Driver))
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

	runtimeName := PodmanRuntime
	if b.Runtime == DockerRuntime || IsIsolatedKernelRuntime(b.Runtime) {
		runtimeName = DockerRuntime
	}
	if nesting.Runtime != nil {
		runtimeName = *nesting.Runtime
	}

	image := DefaultNestedPodmanImage
	if runtimeName == DockerRuntime {
		if IsIsolatedKernelRuntime(b.Runtime) {
			image = DefaultNestedIsolatedDockerImg
		} else {
			image = DefaultNestedDockerImage
		}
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
		if len(nesting.ResourceBlocks[0].DeviceBlocks) > 0 {
			return nil, fmt.Errorf("sandbox container_nesting resources must not declare device blocks")
		}
		spec.Resources = &ResourcesSpec{
			CPUs:   nesting.ResourceBlocks[0].CPUs,
			Memory: nesting.ResourceBlocks[0].Memory,
		}
	}
	return spec, nil
}

// operatorOrDefault resolves an optional operator attribute, defaulting to "=".
func operatorOrDefault(operator *string) string {
	if operator == nil {
		return "="
	}
	return normalizeSchedulingOperator(*operator)
}

func stringOrDefault(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// constraintSpecs resolves constraint blocks into planned specs. It is the single
// source of truth shared by ExecuteDuringPlan and SandboxConfig.
func constraintSpecs(blocks []ConstraintBlock) []ConstraintSpec {
	if len(blocks) == 0 {
		return nil
	}
	specs := make([]ConstraintSpec, len(blocks))
	for index, block := range blocks {
		specs[index] = ConstraintSpec{
			Attribute: block.Attribute,
			Operator:  operatorOrDefault(block.Operator),
			Value:     stringOrDefault(block.Value),
		}
	}
	return specs
}

func affinitySpecs(blocks []AffinityBlock) []AffinitySpec {
	if len(blocks) == 0 {
		return nil
	}
	specs := make([]AffinitySpec, len(blocks))
	for index, block := range blocks {
		specs[index] = AffinitySpec{
			Attribute: block.Attribute,
			Operator:  operatorOrDefault(block.Operator),
			Value:     stringOrDefault(block.Value),
			Weight:    block.Weight,
		}
	}
	return specs
}

// deviceSpecs resolves labeled device blocks into planned specs, defaulting an
// omitted count to 1 while keeping an explicit `count = 0` so validation rejects it.
func deviceSpecs(blocks []DeviceBlock) []DeviceSpec {
	if len(blocks) == 0 {
		return nil
	}
	specs := make([]DeviceSpec, len(blocks))
	for index, block := range blocks {
		count := 1
		if block.Count != nil {
			count = *block.Count
		}
		specs[index] = DeviceSpec{
			Name:        block.Name,
			Count:       count,
			Constraints: constraintSpecs(block.ConstraintBlocks),
			Affinities:  affinitySpecs(block.AffinityBlocks),
		}
	}
	return specs
}

// resourcesSpec resolves the single outer resources block for both the planned
// and unplanned paths.
func resourcesSpec(blocks []ResourcesBlock) *ResourcesSpec {
	if len(blocks) != 1 {
		return nil
	}
	return &ResourcesSpec{
		CPUs:    blocks[0].CPUs,
		Memory:  blocks[0].Memory,
		Devices: deviceSpecs(blocks[0].DeviceBlocks),
	}
}

func (b *SandboxBlock) ExecuteDuringPlan() error {
	if b.Runtime == HostRuntime {
		if b.Image != nil {
			return fmt.Errorf("sandbox with runtime %q must not set image", b.Runtime)
		}
		if len(b.MountBlocks) > 0 {
			return fmt.Errorf("sandbox with runtime %q must not declare mount blocks", b.Runtime)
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
	config := SandboxConfig{
		Runtime:          b.Runtime,
		Image:            b.image(),
		Network:          network,
		Driver:           b.driver(),
		Mounts:           mounts,
		Constraints:      constraintSpecs(b.ConstraintBlocks),
		Affinities:       affinitySpecs(b.AffinityBlocks),
		Resources:        resourcesSpec(b.ResourceBlocks),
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
	// SandboxConfig has no error channel; the authoritative rejection path is
	// ExecuteDuringPlan. An unresolvable nesting block simply yields nil here.
	nesting, err := containerNestingSpec(b)
	if err != nil {
		nesting = nil
	}
	return SandboxConfig{
		Runtime: b.Runtime, Image: b.image(),
		Network: network, Driver: b.driver(), Mounts: mounts,
		Constraints:      constraintSpecs(b.ConstraintBlocks),
		Affinities:       affinitySpecs(b.AffinityBlocks),
		Resources:        resourcesSpec(b.ResourceBlocks),
		ContainerNesting: nesting,
	}
}

func cloneSandboxConfig(config SandboxConfig) SandboxConfig {
	result := config
	result.Mounts = append([]MountSpec{}, config.Mounts...)
	result.Constraints = cloneConstraintSpecs(config.Constraints)
	result.Affinities = cloneAffinitySpecs(config.Affinities)
	result.Resources = cloneResourcesSpec(config.Resources)
	result.ContainerNesting = cloneContainerNestingSpec(config.ContainerNesting)
	return result
}

func cloneConstraintSpecs(specs []ConstraintSpec) []ConstraintSpec {
	if specs == nil {
		return nil
	}
	return append([]ConstraintSpec{}, specs...)
}

func cloneAffinitySpecs(specs []AffinitySpec) []AffinitySpec {
	if specs == nil {
		return nil
	}
	return append([]AffinitySpec{}, specs...)
}

func cloneDeviceSpecs(specs []DeviceSpec) []DeviceSpec {
	if specs == nil {
		return nil
	}
	cloned := make([]DeviceSpec, len(specs))
	for index, spec := range specs {
		cloned[index] = spec
		cloned[index].Constraints = cloneConstraintSpecs(spec.Constraints)
		cloned[index].Affinities = cloneAffinitySpecs(spec.Affinities)
	}
	return cloned
}

func cloneResourcesSpec(resources *ResourcesSpec) *ResourcesSpec {
	if resources == nil {
		return nil
	}
	cloned := *resources
	cloned.Devices = cloneDeviceSpecs(resources.Devices)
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
