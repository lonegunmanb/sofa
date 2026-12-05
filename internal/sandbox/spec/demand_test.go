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
