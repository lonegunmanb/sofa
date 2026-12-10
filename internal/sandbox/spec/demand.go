package spec

import (
	"strings"

	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
)

// SchedulerDemand is the flattened multi-dimensional resource demand a sandbox places on the
// process registry scheduler. NodeActor and MergeActor both derive it through
// SchedulerDemandFor so the two dispatch surfaces can never drift.
type SchedulerDemand struct {
	MilliCPU    int64
	MemoryBytes uint64
	Devices     []wontonsched.RequestedDevice
	Constraints []wontonsched.Constraint
	Affinities  []wontonsched.Affinity
}

// DefaultSchedulerDemand is the demand charged for a sandbox that cannot be resolved: the
// main dimensions take the wontonsched floors and no device/constraint/affinity is requested.
func DefaultSchedulerDemand() SchedulerDemand {
	return SchedulerDemand{
		MilliCPU:    wontonsched.DefaultFloorMilliCPU,
		MemoryBytes: uint64(wontonsched.DefaultFloorMemoryBytes),
	}
}

// SchedulerDemandFor maps a sandbox configuration onto scheduler demand. Each MAIN dimension
// is resolved to its explicit value or the wontonsched floor FIRST, and only explicitly
// declared container-nesting resources are then added on top; an omitted nesting dimension
// never contributes another floor. Blueprint 066 §3.1 therefore charges
// main-empty + nesting `cpus = "2", memory = "4g"` as 2500m / 5 GiB.
func SchedulerDemandFor(cfg SandboxConfig) SchedulerDemand {
	demand := DefaultSchedulerDemand()
	nestingCPUs, nestingMemory := "", ""

	if cfg.Resources != nil {
		if resolved, ok := resolveMilliCPU(cfg.Resources.CPUs); ok {
			demand.MilliCPU = resolved
		}
		if resolved, ok := resolveMemoryBytes(cfg.Resources.Memory); ok {
			demand.MemoryBytes = resolved
		}
		demand.Devices = MapRequestedDevices(cfg.Resources.Devices)
	}
	if cfg.ContainerNesting != nil && cfg.ContainerNesting.Resources != nil {
		nestingCPUs = cfg.ContainerNesting.Resources.CPUs
		nestingMemory = cfg.ContainerNesting.Resources.Memory
	}
	if resolved, ok := resolveMilliCPU(nestingCPUs); ok {
		demand.MilliCPU += resolved
	}
	if resolved, ok := resolveMemoryBytes(nestingMemory); ok {
		demand.MemoryBytes += resolved
	}

	demand.Constraints = mergeConstraints(implicitSystemConstraints(cfg), MapConstraints(cfg.Constraints))
	demand.Affinities = MapAffinities(cfg.Affinities)
	return demand
}

// implicitSystemConstraints injects the runtime placement predicate a container sandbox cannot
// express in HCL. podman is intentionally absent: it stays the default of legacy stub tests whose
// node attribute tables carry no "runtime" entry at all. cpu.nested_virt is NEVER injected, because
// the two parallel L1 Kata MicroVMs run directly on the hypervisor. An isolated-kernel sandbox also
// pins its effective CLI through AttrKataDriver so a docker-driven task never lands on a
// nerdctl-only worker (and vice versa); an omitted driver keeps matching legacy workers through the
// historical nerdctl default.
func implicitSystemConstraints(cfg SandboxConfig) []wontonsched.Constraint {
	rt := strings.TrimSpace(cfg.Runtime)
	switch rt {
	case DockerRuntime, NerdctlRuntime:
		return []wontonsched.Constraint{{
			LTarget: AttrRuntime,
			Operand: "set_contains",
			RTarget: rt,
		}}
	case KataRuntime:
		return []wontonsched.Constraint{
			{
				LTarget: AttrRuntime,
				Operand: "set_contains",
				RTarget: rt,
			},
			{
				LTarget: AttrKataDriver,
				Operand: "set_contains",
				RTarget: cfg.EffectiveKataDriver(),
			},
		}
	default:
		return nil
	}
}

// mergeConstraints concatenates the implicit predicates with the user predicates in order,
// dropping only exact duplicates so an explicit runtime predicate is not applied twice.
func mergeConstraints(system, user []wontonsched.Constraint) []wontonsched.Constraint {
	if len(system) == 0 && len(user) == 0 {
		return nil
	}
	out := make([]wontonsched.Constraint, 0, len(system)+len(user))
	seen := make(map[wontonsched.Constraint]struct{}, len(system)+len(user))
	for _, c := range system {
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	for _, c := range user {
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out
}

// MapRequestedDevices converts device specs onto wontonsched request descriptors.
func MapRequestedDevices(in []DeviceSpec) []wontonsched.RequestedDevice {
	if len(in) == 0 {
		return nil
	}
	out := make([]wontonsched.RequestedDevice, 0, len(in))
	for _, device := range in {
		out = append(out, wontonsched.RequestedDevice{
			Name:        device.Name,
			Count:       device.Count,
			Constraints: MapConstraints(device.Constraints),
			Affinities:  MapAffinities(device.Affinities),
		})
	}
	return out
}

// MapConstraints converts hard constraint specs onto wontonsched constraints. An omitted
// operator means equality, matching the sandbox spec default.
func MapConstraints(in []ConstraintSpec) []wontonsched.Constraint {
	if len(in) == 0 {
		return nil
	}
	out := make([]wontonsched.Constraint, 0, len(in))
	for _, c := range in {
		out = append(out, wontonsched.Constraint{
			LTarget: c.Attribute,
			Operand: Operator(c.Operator),
			RTarget: c.Value,
		})
	}
	return out
}

// MapAffinities converts soft preference specs onto wontonsched affinities.
func MapAffinities(in []AffinitySpec) []wontonsched.Affinity {
	if len(in) == 0 {
		return nil
	}
	out := make([]wontonsched.Affinity, 0, len(in))
	for _, a := range in {
		out = append(out, wontonsched.Affinity{
			Constraint: wontonsched.Constraint{
				LTarget: a.Attribute,
				Operand: Operator(a.Operator),
				RTarget: a.Value,
			},
			Weight: a.Weight,
		})
	}
	return out
}

// Operator mirrors the sandbox spec default: an omitted operator means equality.
func Operator(operator string) string {
	if strings.TrimSpace(operator) == "" {
		return "="
	}
	return operator
}

func resolveMilliCPU(raw string) (int64, bool) {
	if strings.TrimSpace(raw) == "" {
		return 0, false
	}
	parsed, err := wontonsched.ParseMilliCPU(raw)
	if err != nil || parsed <= 0 {
		return 0, false
	}
	return parsed, true
}

func resolveMemoryBytes(raw string) (uint64, bool) {
	if strings.TrimSpace(raw) == "" {
		return 0, false
	}
	parsed, err := wontonsched.ParseMemoryBytes(raw)
	if err != nil || parsed <= 0 {
		return 0, false
	}
	return uint64(parsed), true
}
