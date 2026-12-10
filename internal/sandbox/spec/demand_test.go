package spec_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
)

const testGiB = 1024 * 1024 * 1024

// TestSchedulerDemandForNestingOnlyAddsToFloor pins blueprint 066 §3.1 for QC-001: a
// nesting-only declaration must be charged ON TOP of the main floor, never instead of it.
func TestSchedulerDemandForNestingOnlyAddsToFloor(t *testing.T) {
	t.Parallel()

	demand := spec.SchedulerDemandFor(spec.SandboxConfig{
		ContainerNesting: &spec.ContainerNestingSpec{
			Resources: &spec.ResourcesSpec{CPUs: "2", Memory: "4g"},
		},
	})

	assert.Equal(t, int64(wontonsched.DefaultFloorMilliCPU)+2000, demand.MilliCPU,
		"nesting-only demand must be floor + explicit nesting")
	assert.Equal(t, uint64(wontonsched.DefaultFloorMemoryBytes)+4*testGiB, demand.MemoryBytes)
	assert.Empty(t, demand.Devices)
	assert.Empty(t, demand.Constraints)
	assert.Empty(t, demand.Affinities)
}

// TestSchedulerDemandForPartiallyOmittedMainDimensions pins the two independent
// under-accounting cases: only CPUs omitted, and only memory omitted.
func TestSchedulerDemandForPartiallyOmittedMainDimensions(t *testing.T) {
	t.Parallel()

	t.Run("only memory omitted", func(t *testing.T) {
		t.Parallel()
		demand := spec.SchedulerDemandFor(spec.SandboxConfig{
			Resources: &spec.ResourcesSpec{CPUs: "3"},
			ContainerNesting: &spec.ContainerNestingSpec{
				Resources: &spec.ResourcesSpec{CPUs: "2", Memory: "4g"},
			},
		})
		assert.Equal(t, int64(3000+2000), demand.MilliCPU)
		assert.Equal(t, uint64(wontonsched.DefaultFloorMemoryBytes)+4*testGiB, demand.MemoryBytes,
			"an omitted main memory dimension must still take the floor")
	})

	t.Run("only cpus omitted", func(t *testing.T) {
		t.Parallel()
		demand := spec.SchedulerDemandFor(spec.SandboxConfig{
			Resources: &spec.ResourcesSpec{Memory: "2g"},
			ContainerNesting: &spec.ContainerNestingSpec{
				Resources: &spec.ResourcesSpec{CPUs: "2", Memory: "4g"},
			},
		})
		assert.Equal(t, int64(wontonsched.DefaultFloorMilliCPU)+2000, demand.MilliCPU,
			"an omitted main cpu dimension must still take the floor")
		assert.Equal(t, uint64(2*testGiB+4*testGiB), demand.MemoryBytes)
	})
}

// TestSchedulerDemandForOmittedNestingNeverAddsAFloor pins the mirror rule: an omitted
// nesting dimension contributes nothing, so main-only demand is charged exactly once.
func TestSchedulerDemandForOmittedNestingNeverAddsAFloor(t *testing.T) {
	t.Parallel()

	demand := spec.SchedulerDemandFor(spec.SandboxConfig{
		Resources:        &spec.ResourcesSpec{CPUs: "1"},
		ContainerNesting: &spec.ContainerNestingSpec{Runtime: "podman"},
	})
	assert.Equal(t, int64(1000), demand.MilliCPU)
	assert.Equal(t, uint64(wontonsched.DefaultFloorMemoryBytes), demand.MemoryBytes)
}

// TestSchedulerDemandForEmptyConfigUsesFloors pins the zero-value fallback.
func TestSchedulerDemandForEmptyConfigUsesFloors(t *testing.T) {
	t.Parallel()

	demand := spec.SchedulerDemandFor(spec.SandboxConfig{})
	assert.Equal(t, int64(wontonsched.DefaultFloorMilliCPU), demand.MilliCPU)
	assert.Equal(t, uint64(wontonsched.DefaultFloorMemoryBytes), demand.MemoryBytes)
}

// TestSchedulerDemandForMapsDevicesConstraintsAndAffinities pins the shared conversion so the
// node and merge dispatch surfaces cannot drift on operator defaults.
func TestSchedulerDemandForMapsDevicesConstraintsAndAffinities(t *testing.T) {
	t.Parallel()

	demand := spec.SchedulerDemandFor(spec.SandboxConfig{
		Resources: &spec.ResourcesSpec{
			CPUs:   "1",
			Memory: "1g",
			Devices: []spec.DeviceSpec{{
				Name:        "nvidia/gpu",
				Count:       2,
				Constraints: []spec.ConstraintSpec{{Attribute: "gpu.model", Value: "a100"}},
				Affinities:  []spec.AffinitySpec{{Attribute: "gpu.numa", Operator: "!=", Value: "1", Weight: -50}},
			}},
		},
		Constraints: []spec.ConstraintSpec{{Attribute: "os", Operator: "=", Value: "linux"}},
		Affinities:  []spec.AffinitySpec{{Attribute: "zone", Value: "a", Weight: 100}},
	})

	require.Len(t, demand.Devices, 1)
	assert.Equal(t, "nvidia/gpu", demand.Devices[0].Name)
	assert.Equal(t, 2, demand.Devices[0].Count)
	require.Len(t, demand.Devices[0].Constraints, 1)
	assert.Equal(t, "=", demand.Devices[0].Constraints[0].Operand,
		"an omitted operator must default to equality")
	assert.Equal(t, "gpu.model", demand.Devices[0].Constraints[0].LTarget)
	assert.Equal(t, "a100", demand.Devices[0].Constraints[0].RTarget)
	require.Len(t, demand.Devices[0].Affinities, 1)
	assert.Equal(t, -50, demand.Devices[0].Affinities[0].Weight)
	assert.Equal(t, "!=", demand.Devices[0].Affinities[0].Constraint.Operand)

	require.Len(t, demand.Constraints, 1)
	assert.Equal(t, "linux", demand.Constraints[0].RTarget)
	require.Len(t, demand.Affinities, 1)
	assert.Equal(t, 100, demand.Affinities[0].Weight)
	assert.Equal(t, "=", demand.Affinities[0].Constraint.Operand,
		"an omitted affinity operator must default to equality")
}

// TestDefaultSchedulerDemand pins the unresolvable-sandbox fallback.
func TestDefaultSchedulerDemand(t *testing.T) {
	t.Parallel()

	demand := spec.DefaultSchedulerDemand()
	assert.Equal(t, int64(wontonsched.DefaultFloorMilliCPU), demand.MilliCPU)
	assert.Equal(t, uint64(wontonsched.DefaultFloorMemoryBytes), demand.MemoryBytes)
	assert.Empty(t, demand.Devices)
	assert.Empty(t, demand.Constraints)
	assert.Empty(t, demand.Affinities)
}

// TestSchedulerDemandForImplicitRuntimeAndExplicitNestedVirtConstraints pins blueprint
// 135: a container runtime is an implicit hard constraint, while L2 KVM support stays
// an explicit, user-declared `cpu.nested_virt` predicate.
func TestSchedulerDemandForImplicitRuntimeAndExplicitNestedVirtConstraints(t *testing.T) {
	t.Parallel()

	t.Run("podman keeps the legacy empty demand", func(t *testing.T) {
		t.Parallel()
		demand := spec.SchedulerDemandFor(spec.SandboxConfig{
			Runtime:          "podman",
			ContainerNesting: &spec.ContainerNestingSpec{Runtime: "podman"},
		})
		assert.Empty(t, demand.Constraints,
			"podman must not gain an implicit constraint: stub tests carry no runtime attribute")
	})

	t.Run("docker and nerdctl inject exactly one runtime constraint", func(t *testing.T) {
		t.Parallel()
		for _, rt := range []string{"docker", "nerdctl"} {
			demand := spec.SchedulerDemandFor(spec.SandboxConfig{Runtime: rt})
			require.Equal(t, []wontonsched.Constraint{{
				LTarget: "runtime",
				Operand: "set_contains",
				RTarget: rt,
			}}, demand.Constraints)
		}
	})

	t.Run("katacontainer injects runtime plus the effective driver", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			cfg  spec.SandboxConfig
			want string
		}{
			{name: "default driver", cfg: spec.SandboxConfig{Runtime: "katacontainer"}, want: "nerdctl"},
			{name: "explicit nerdctl", cfg: spec.SandboxConfig{Runtime: "katacontainer", Driver: "nerdctl"}, want: "nerdctl"},
			{name: "explicit docker", cfg: spec.SandboxConfig{Runtime: "katacontainer", Driver: "docker"}, want: "docker"},
			{
				name: "katacontainer with nesting",
				cfg: spec.SandboxConfig{
					Runtime:          "katacontainer",
					ContainerNesting: &spec.ContainerNestingSpec{Runtime: "docker"},
				},
				want: "nerdctl",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				demand := spec.SchedulerDemandFor(tc.cfg)
				require.Equal(t, []wontonsched.Constraint{
					{LTarget: "runtime", Operand: "set_contains", RTarget: "katacontainer"},
					{LTarget: spec.AttrKataDriver, Operand: "set_contains", RTarget: tc.want},
				}, demand.Constraints, "isolated kernels must never auto-lock cpu.nested_virt")
			})
		}
	})

	t.Run("explicit cpu nested virt merges after the implicit runtime constraint", func(t *testing.T) {
		t.Parallel()
		demand := spec.SchedulerDemandFor(spec.SandboxConfig{
			Runtime: "katacontainer",
			Constraints: []spec.ConstraintSpec{{
				Attribute: "cpu.nested_virt",
				Operator:  "=",
				Value:     "true",
			}},
		})
		require.Equal(t, []wontonsched.Constraint{
			{LTarget: "runtime", Operand: "set_contains", RTarget: "katacontainer"},
			{LTarget: spec.AttrKataDriver, Operand: "set_contains", RTarget: "nerdctl"},
			{LTarget: "cpu.nested_virt", Operand: "=", RTarget: "true"},
		}, demand.Constraints)

		runtimeConstraint := demand.Constraints[0]
		nestedVirtConstraint := demand.Constraints[2]
		assert.True(t, runtimeConstraint.Evaluate(map[string]string{
			"runtime":         "katacontainer,nerdctl",
			"cpu.nested_virt": "false",
		}))
		assert.False(t, nestedVirtConstraint.Evaluate(map[string]string{
			"runtime":         "katacontainer,nerdctl",
			"cpu.nested_virt": "false",
		}), "a worker without L2 KVM must be rejected")
		assert.True(t, nestedVirtConstraint.Evaluate(map[string]string{
			"runtime":         "katacontainer,nerdctl",
			"cpu.nested_virt": "true",
		}), "a worker with L2 KVM must be accepted")
	})

	t.Run("an explicit duplicate runtime constraint is deduplicated", func(t *testing.T) {
		t.Parallel()
		demand := spec.SchedulerDemandFor(spec.SandboxConfig{
			Runtime: "katacontainer",
			Constraints: []spec.ConstraintSpec{{
				Attribute: "runtime",
				Operator:  "set_contains",
				Value:     "katacontainer",
			}},
		})
		require.Equal(t, []wontonsched.Constraint{
			{LTarget: "runtime", Operand: "set_contains", RTarget: "katacontainer"},
			{LTarget: spec.AttrKataDriver, Operand: "set_contains", RTarget: "nerdctl"},
		}, demand.Constraints)

		// A different runtime predicate is not a duplicate and keeps its user order.
		demand = spec.SchedulerDemandFor(spec.SandboxConfig{
			Runtime: "katacontainer",
			Constraints: []spec.ConstraintSpec{{
				Attribute: "runtime",
				Operator:  "is_set",
			}},
		})
		require.Equal(t, []wontonsched.Constraint{
			{LTarget: "runtime", Operand: "set_contains", RTarget: "katacontainer"},
			{LTarget: spec.AttrKataDriver, Operand: "set_contains", RTarget: "nerdctl"},
			{LTarget: "runtime", Operand: "is_set", RTarget: ""},
		}, demand.Constraints)
	})
}

// TestSchedulerDemandForKataDriverNeverCrossSchedules pins the driver-aware placement contract:
// a docker-driven Kata sandbox can never run on a nerdctl-only worker and vice versa.
func TestSchedulerDemandForKataDriverNeverCrossSchedules(t *testing.T) {
	t.Parallel()

	matches := func(cfg spec.SandboxConfig, attrs map[string]string) bool {
		for _, c := range spec.SchedulerDemandFor(cfg).Constraints {
			if !c.Evaluate(attrs) {
				return false
			}
		}
		return true
	}

	docker := spec.SandboxConfig{Runtime: "katacontainer", Driver: "docker"}
	nerdctl := spec.SandboxConfig{Runtime: "katacontainer"}

	dockerOnly := map[string]string{"runtime": "docker,katacontainer", "kata.driver": "docker"}
	nerdctlOnly := map[string]string{"runtime": "katacontainer,nerdctl", "kata.driver": "nerdctl"}
	both := map[string]string{"runtime": "docker,katacontainer,nerdctl", "kata.driver": "docker,nerdctl"}

	assert.True(t, matches(docker, dockerOnly), "docker driver must accept a docker-only worker")
	assert.True(t, matches(docker, both), "docker driver must accept a dual-driver worker")
	assert.False(t, matches(docker, nerdctlOnly), "docker driver must reject a nerdctl-only worker")

	assert.True(t, matches(nerdctl, nerdctlOnly), "the default nerdctl driver must keep matching nerdctl workers")
	assert.True(t, matches(nerdctl, both))
	assert.False(t, matches(nerdctl, dockerOnly), "the default nerdctl driver must reject a docker-only worker")
}
