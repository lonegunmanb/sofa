package spec

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dualRootWritablePaths(count int) []string {
	paths := make([]string, 0, count)
	for index := 0; index < count; index++ {
		paths = append(paths, fmt.Sprintf("generated-dir-%02d/**", index))
	}
	return paths
}

func TestDualRootMountBudgetMatchesDesignTable(t *testing.T) {
	t.Parallel()

	// Stage 16's design table listed 1,105/1,353/1,601/1,849 and Kata nesting
	// 1,312/1,560/1,808/2,056 under the assumption that hostPathBytes=110 was also the
	// workspace source root. The modeled default workspace source is <execRoot>/workspace
	// (120 bytes), so each workspace mount adds 10 bytes to those figures; the reconciled
	// values below are what the default dual-root layout actually renders.
	baseByHarness := map[int]int{1: 1125, 2: 1373, 3: 1621, 4: 1869}
	kataNestingByHarness := map[int]int{1: 1332, 2: 1580, 3: 1828, 4: 2076}
	for _, distinct := range []int{1, 2, 3, 4} {
		distinct := distinct
		t.Run(fmt.Sprintf("K=%d", distinct), func(t *testing.T) {
			t.Parallel()

			base := DualRootNerdctlMountBudgetForDriver(
				NerdctlRuntime, "", nil, nil, 0,
				DualRootMountBudgetOptions{DistinctHarnesses: distinct},
			)
			assert.Equal(t, baseByHarness[distinct], base.LabelBytes)
			assert.Equal(t, distinct+4, base.MountCount)

			kata := DualRootNerdctlMountBudgetForDriver(
				KataRuntime, "", nil, nil, 0,
				DualRootMountBudgetOptions{DistinctHarnesses: distinct, HasContainerNesting: true},
			)
			assert.Equal(t, kataNestingByHarness[distinct], kata.LabelBytes)
			assert.Equal(t, distinct+5, kata.MountCount)
			require.NoError(t, ValidateDualRootNerdctlMountBudgetForDriver(
				KataRuntime, "", nil, dualRootWritablePaths(8), 0,
				DualRootMountBudgetOptions{DistinctHarnesses: distinct, HasContainerNesting: true},
			))
		})
	}
}

func TestDualRootMountBudgetClampsDistinctHarnesses(t *testing.T) {
	t.Parallel()

	one := DualRootNerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, nil, 0, DualRootMountBudgetOptions{DistinctHarnesses: 1})
	for _, raw := range []int{-10, 0} {
		budget := DualRootNerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, nil, 0, DualRootMountBudgetOptions{DistinctHarnesses: raw})
		assert.Equal(t, one.LabelBytes, budget.LabelBytes, "K=%d should clamp to 1", raw)
		assert.Equal(t, one.MountCount, budget.MountCount, "K=%d should clamp to 1", raw)
	}

	four := DualRootNerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, nil, 0, DualRootMountBudgetOptions{DistinctHarnesses: 4})
	for _, raw := range []int{5, 99} {
		budget := DualRootNerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, nil, 0, DualRootMountBudgetOptions{DistinctHarnesses: raw})
		assert.Equal(t, four.LabelBytes, budget.LabelBytes, "K=%d should clamp to 4", raw)
		assert.Equal(t, four.MountCount, budget.MountCount, "K=%d should clamp to 4", raw)
	}
}

func TestDualRootMountBudgetNestingVolumesAndDrivers(t *testing.T) {
	t.Parallel()

	for _, runtimeName := range []string{NerdctlRuntime, "gvisor"} {
		budget := DualRootNerdctlMountBudgetForDriver(
			runtimeName, "", nil, nil, 0,
			DualRootMountBudgetOptions{DistinctHarnesses: 1, HasContainerNesting: true},
		)
		assert.Equal(t, 1550, budget.LabelBytes, runtimeName)
		assert.Equal(t, 7, budget.MountCount, runtimeName)
	}
	kata := DualRootNerdctlMountBudgetForDriver(
		KataRuntime, "", nil, nil, 0,
		DualRootMountBudgetOptions{DistinctHarnesses: 1, HasContainerNesting: true},
	)
	assert.Equal(t, 1332, kata.LabelBytes)
	assert.Equal(t, 6, kata.MountCount)

	gvisorOpts := DualRootMountBudgetOptions{DistinctHarnesses: 3, HasContainerNesting: true}
	gvisor := DualRootNerdctlMountBudgetForDriver("gvisor", "", nil, dualRootWritablePaths(8), 0, gvisorOpts)
	assert.Equal(t, 4031, gvisor.LabelBytes)
	require.NoError(t, ValidateDualRootNerdctlMountBudgetForDriver("gvisor", "", nil, dualRootWritablePaths(8), 0, gvisorOpts))
	require.Error(t, ValidateDualRootNerdctlMountBudgetForDriver("gvisor", "", nil, dualRootWritablePaths(9), 0, gvisorOpts))

	for _, tc := range []struct {
		runtime string
		driver  string
	}{
		{runtime: PodmanRuntime},
		{runtime: DockerRuntime},
		{runtime: HostRuntime},
		{runtime: "kirk"},
		{runtime: KataRuntime, driver: KataDockerDriver},
	} {
		budget := DualRootNerdctlMountBudgetForDriver(
			tc.runtime, tc.driver, nil, dualRootWritablePaths(20), 0,
			DualRootMountBudgetOptions{DistinctHarnesses: 4, HasContainerNesting: true},
		)
		assert.Zero(t, budget.LabelBytes, tc.runtime)
		require.NoError(t, ValidateDualRootNerdctlMountBudgetForDriver(
			tc.runtime, tc.driver, nil, dualRootWritablePaths(20), 0,
			DualRootMountBudgetOptions{DistinctHarnesses: 4, HasContainerNesting: true},
		))
	}
}

func TestDualRootMountBudgetLLMProxyAndSandboxMounts(t *testing.T) {
	t.Parallel()

	base := DualRootNerdctlMountBudgetForDriver(
		NerdctlRuntime, "", nil, nil, 0,
		DualRootMountBudgetOptions{DistinctHarnesses: 3},
	)
	withProxy := DualRootNerdctlMountBudgetForDriver(
		NerdctlRuntime, "", nil, nil, 0,
		DualRootMountBudgetOptions{DistinctHarnesses: 3, HasLLMProxy: true},
	)
	assert.Equal(t, 1621, base.LabelBytes)
	assert.Equal(t, 1737, withProxy.LabelBytes)
	assert.Equal(t, base.MountCount+1, withProxy.MountCount)

	sandboxMounts := []MountSpec{{Source: "/opt/toolchains/go", Target: "/usr/local/go", ReadOnly: true}}
	withSandbox := DualRootNerdctlMountBudgetForDriver(
		NerdctlRuntime, "", sandboxMounts, nil, 0,
		DualRootMountBudgetOptions{DistinctHarnesses: 3},
	)
	withBoth := DualRootNerdctlMountBudgetForDriver(
		NerdctlRuntime, "", sandboxMounts, nil, 0,
		DualRootMountBudgetOptions{DistinctHarnesses: 3, HasLLMProxy: true},
	)
	assert.Equal(t, 1737, withSandbox.LabelBytes)
	assert.Equal(t, 1853, withBoth.LabelBytes)
	assert.Equal(t, base.MountCount+2, withBoth.MountCount)
}

func TestDualRootMountBudgetWritablePathLimits(t *testing.T) {
	t.Parallel()

	nerdctlBase := DualRootMountBudgetOptions{DistinctHarnesses: 1}
	under := DualRootNerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, dualRootWritablePaths(11), 0, nerdctlBase)
	assert.Equal(t, 3854, under.LabelBytes)
	require.NoError(t, ValidateDualRootNerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, dualRootWritablePaths(11), 0, nerdctlBase))

	over := DualRootNerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, dualRootWritablePaths(12), 0, nerdctlBase)
	assert.Equal(t, 4102, over.LabelBytes)
	assert.True(t, over.Exceeded())
	err := ValidateDualRootNerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, dualRootWritablePaths(12), 0, nerdctlBase)
	require.Error(t, err)
	var exceeded *MountBudgetExceededError
	require.True(t, errors.As(err, &exceeded))
	assert.Equal(t, NerdctlRuntime, exceeded.Runtime)
	assert.Equal(t, 4102, exceeded.LabelBytes)
	assert.Equal(t, ContainerdMountLabelByteLimit, exceeded.Limit)
	assert.Equal(t, 17, exceeded.MountCount)
	assert.Equal(t, 12, exceeded.WritablePathCount)
	assert.Contains(t, err.Error(), ContainerdNerdctlMountsLabelKey)
	assert.Contains(t, err.Error(), "writable_paths")
	assert.Contains(t, err.Error(), `runtime = "docker"`)
	assert.Contains(t, err.Error(), `runtime = "podman"`)
}

func TestDualRootMountBudgetKataDuoReviewNestingFitsEightWritablePaths(t *testing.T) {
	t.Parallel()

	opts := DualRootMountBudgetOptions{DistinctHarnesses: 3, HasContainerNesting: true}
	kata := DualRootNerdctlMountBudgetForDriver(KataRuntime, "", nil, dualRootWritablePaths(8), 0, opts)
	assert.Equal(t, 3813, kata.LabelBytes)
	require.NoError(t, ValidateDualRootNerdctlMountBudgetForDriver(KataRuntime, "", nil, dualRootWritablePaths(8), 0, opts))

	assert.Equal(t, 4061, DualRootNerdctlMountBudgetForDriver(KataRuntime, "", nil, dualRootWritablePaths(9), 0, opts).LabelBytes)
	require.NoError(t, ValidateDualRootNerdctlMountBudgetForDriver(KataRuntime, "", nil, dualRootWritablePaths(9), 0, opts))
	require.Error(t, ValidateDualRootNerdctlMountBudgetForDriver(KataRuntime, "", nil, dualRootWritablePaths(10), 0, opts))

	proxyOpts := opts
	proxyOpts.HasLLMProxy = true
	withProxy := DualRootNerdctlMountBudgetForDriver(KataRuntime, "", nil, dualRootWritablePaths(8), 0, proxyOpts)
	assert.Equal(t, 3929, withProxy.LabelBytes)
	require.NoError(t, ValidateDualRootNerdctlMountBudgetForDriver(KataRuntime, "", nil, dualRootWritablePaths(8), 0, proxyOpts))
	require.Error(t, ValidateDualRootNerdctlMountBudgetForDriver(KataRuntime, "", nil, dualRootWritablePaths(9), 0, proxyOpts))
}

func TestDualRootMountBudgetHostPathBudgetDrivesTheEstimate(t *testing.T) {
	t.Parallel()

	short := DualRootNerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, dualRootWritablePaths(12), 64, DualRootMountBudgetOptions{DistinctHarnesses: 1})
	long := DualRootNerdctlMountBudgetForDriver(NerdctlRuntime, "", nil, dualRootWritablePaths(12), 200, DualRootMountBudgetOptions{DistinctHarnesses: 1})
	assert.Greater(t, long.LabelBytes, short.LabelBytes)
	assert.False(t, short.Exceeded())
	assert.True(t, long.Exceeded())
}
