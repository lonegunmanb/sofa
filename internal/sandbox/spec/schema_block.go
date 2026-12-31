package spec

import (
	"fmt"
	"maps"
	"strings"

	"github.com/lonegunmanb/golden"
	"github.com/zclconf/go-cty/cty"
)

type MountBlock struct {
	Source   string `hcl:"source"`
	Target   string `hcl:"target"`
	ReadOnly *bool  `hcl:"read_only,optional"`
	Overlay  *bool  `hcl:"overlay,optional"`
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
	Env            cty.Value        `hcl:"env,optional"`
	EnvRefs        cty.Value        `hcl:"env_refs,optional"`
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
	env, err := decodeNestingStringMap(nesting.Env, "env")
	if err != nil {
		return nil, err
	}
	envRefs, err := decodeNestingStringMap(nesting.EnvRefs, "env_refs")
	if err != nil {
		return nil, err
	}
	spec.Env = env
	spec.EnvRefs = envRefs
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

// decodeNestingStringMap decodes an optional map(string) attribute inside
// container_nesting. An omitted or null attribute yields nil so callers keep the
// historical empty-map behavior without changing planned values.
func decodeNestingStringMap(value cty.Value, field string) (map[string]string, error) {
	if value == cty.NilVal {
		return nil, nil
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() {
		return nil, nil
	}
	if !unmarked.IsWhollyKnown() {
		return nil, fmt.Errorf("sandbox container_nesting %s must be wholly known during plan", field)
	}
	if !unmarked.Type().IsObjectType() && !unmarked.Type().IsMapType() {
		return nil, fmt.Errorf("sandbox container_nesting %s must be map(string)", field)
	}
	result := make(map[string]string, unmarked.LengthInt())
	for iterator := unmarked.ElementIterator(); iterator.Next(); {
		key, element := iterator.Element()
		if element.IsNull() {
			return nil, fmt.Errorf("sandbox container_nesting %s value for %q must not be null", field, key.AsString())
		}
		if !element.Type().Equals(cty.String) {
			return nil, fmt.Errorf("sandbox container_nesting %s value for %q must be a string", field, key.AsString())
		}
		result[key.AsString()] = element.AsString()
	}
	return result, nil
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
		mounts[index] = mountSpecFromBlock(mount)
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
		mounts[index] = mountSpecFromBlock(mount)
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

func mountSpecFromBlock(mount MountBlock) MountSpec {
	overlay := mount.Overlay != nil && *mount.Overlay
	readOnly := !overlay
	if mount.ReadOnly != nil {
		readOnly = *mount.ReadOnly
	}
	return MountSpec{
		Source:   mount.Source,
		Target:   mount.Target,
		ReadOnly: readOnly,
		Overlay:  overlay,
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
	cloned.Env = maps.Clone(nesting.Env)
	cloned.EnvRefs = maps.Clone(nesting.EnvRefs)
	cloned.Resources = cloneResourcesSpec(nesting.Resources)
	return &cloned
}

var _ golden.PlanBlock = (*SandboxBlock)(nil)
var _ golden.SingleValueBlock = (*SandboxBlock)(nil)

// normalizeSchedulingOperator returns the effective operator, defaulting to "=".
func normalizeSchedulingOperator(operator string) string {
	if strings.TrimSpace(operator) == "" {
		return "="
	}
	return operator
}
