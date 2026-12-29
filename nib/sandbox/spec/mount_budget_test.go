package spec

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mountBudgetWritablePaths(count int) []string {
	paths := make([]string, 0, count)
	for index := 0; index < count; index++ {
		paths = append(paths, fmt.Sprintf("generated-dir-%02d/**", index))
	}
	return paths
}

func TestNerdctlMountBudgetUnderLimitPasses(t *testing.T) {
	t.Parallel()

	// A katacontainer node container carries two extra isolated-kernel sidecar mounts, so its
	// conservative worst-case budget admits one fewer writable_paths directory than nerdctl.
	cases := map[string]int{NerdctlRuntime: 2, KataRuntime: 1}
	for _, runtimeName := range []string{NerdctlRuntime, KataRuntime} {
		runtimeName, count := runtimeName, cases[runtimeName]
		t.Run(runtimeName, func(t *testing.T) {
			t.Parallel()

			budget := NerdctlMountBudget(runtimeName, nil, mountBudgetWritablePaths(count), 0)
			assert.LessOrEqual(t, budget.LabelBytes, ContainerdMountLabelByteLimit)
			assert.False(t, budget.Exceeded())
			assert.Greater(t, budget.LabelBytes, 2000, "the fixed node container mounts alone are already substantial")
			require.NoError(t, ValidateNerdctlMountBudget(runtimeName, nil, mountBudgetWritablePaths(count), 0))
		})
	}
}

func TestNerdctlMountBudgetOverLimitFailsWithActionableDiagnostic(t *testing.T) {
	t.Parallel()

	for _, runtimeName := range []string{NerdctlRuntime, KataRuntime} {
		runtimeName := runtimeName
		t.Run(runtimeName, func(t *testing.T) {
			t.Parallel()

			budget := NerdctlMountBudget(runtimeName, nil, mountBudgetWritablePaths(20), 0)
			assert.Greater(t, budget.LabelBytes, ContainerdMountLabelByteLimit)
			assert.True(t, budget.Exceeded())

			err := ValidateNerdctlMountBudget(runtimeName, nil, mountBudgetWritablePaths(20), 0)
			require.Error(t, err)

			var exceeded *MountBudgetExceededError
			require.True(t, errors.As(err, &exceeded))
			assert.Equal(t, runtimeName, exceeded.Runtime)
			assert.Equal(t, budget.LabelBytes, exceeded.LabelBytes)
			assert.Equal(t, ContainerdMountLabelByteLimit, exceeded.Limit)
			assert.Equal(t, 20, exceeded.WritablePathCount)

			message := err.Error()
			assert.Contains(t, message, runtimeName)
			assert.Contains(t, message, ContainerdNerdctlMountsLabelKey)
			assert.Contains(t, message, fmt.Sprintf("%d bytes", budget.LabelBytes))
			assert.Contains(t, message, fmt.Sprintf("%d-byte", ContainerdMountLabelByteLimit))
			assert.Contains(t, message, "writable_paths")
			assert.Contains(t, message, `runtime = "docker"`)
			assert.Contains(t, message, `runtime = "podman"`)
		})
	}
}

func TestNerdctlMountBudgetNonNerdctlRuntimesAreUnaffected(t *testing.T) {
	t.Parallel()

	for _, runtimeName := range []string{PodmanRuntime, DockerRuntime, "host", "kirk"} {
		runtimeName := runtimeName
		t.Run(runtimeName, func(t *testing.T) {
			t.Parallel()

			assert.False(t, NerdctlMountBudgetApplies(runtimeName))

			budget := NerdctlMountBudget(runtimeName, nil, mountBudgetWritablePaths(20), 0)
			assert.False(t, budget.Exceeded())
			assert.Zero(t, budget.LabelBytes)
			assert.Zero(t, budget.MountCount)
			require.NoError(t, ValidateNerdctlMountBudget(runtimeName, nil, mountBudgetWritablePaths(20), 0))
		})
	}
}

func TestNerdctlMountBudgetDeduplicatesTopLevelWritableDirectories(t *testing.T) {
	t.Parallel()

	unique := NerdctlMountBudget(NerdctlRuntime, nil, []string{"docs/**", "docs/a.md", "docs/sub/b.md"}, 0)
	once := NerdctlMountBudget(NerdctlRuntime, nil, []string{"docs/**"}, 0)
	assert.Equal(t, once.LabelBytes, unique.LabelBytes, "only the top-level directory becomes a mount")
	assert.Equal(t, once.MountCount, unique.MountCount)

	two := NerdctlMountBudget(NerdctlRuntime, nil, []string{"docs/**", "specs/**"}, 0)
	assert.Greater(t, two.LabelBytes, once.LabelBytes)
	assert.Equal(t, once.MountCount+1, two.MountCount)
}

func TestNerdctlMountBudgetRootWildcardCollapsesToWorkspaceMounts(t *testing.T) {
	t.Parallel()

	// A root-level wildcard makes ComputeWorkspaceMounts fall back to a writable /workspace
	// plus the protective .git mount instead of one sub-mount per entry.
	for _, wildcard := range []string{"./**", "**", "*"} {
		wildcard := wildcard
		t.Run(wildcard, func(t *testing.T) {
			t.Parallel()

			budget := NerdctlMountBudget(NerdctlRuntime, nil, []string{wildcard}, 0)
			assert.False(t, budget.Exceeded())
			assert.LessOrEqual(t, budget.MountCount, 15+2)
		})
	}
}

func TestNerdctlMountBudgetCountsSandboxMounts(t *testing.T) {
	t.Parallel()

	sandboxMounts := []MountSpec{
		{Source: "/opt/toolchains/go", Target: "/usr/local/go", ReadOnly: true},
		{Source: "/opt/toolchains/node", Target: "/usr/local/node", ReadOnly: true},
	}
	without := NerdctlMountBudget(NerdctlRuntime, nil, mountBudgetWritablePaths(2), 0)
	with := NerdctlMountBudget(NerdctlRuntime, sandboxMounts, mountBudgetWritablePaths(2), 0)
	assert.Equal(t, without.MountCount+len(sandboxMounts), with.MountCount)
	assert.Greater(t, with.LabelBytes, without.LabelBytes)
}

func TestNerdctlMountBudgetKataReplacesPluginSocketWithSidecarMounts(t *testing.T) {
	t.Parallel()

	nerdctl := NerdctlMountBudget(NerdctlRuntime, nil, nil, 0)
	kata := NerdctlMountBudget(KataRuntime, nil, nil, 0)
	assert.NotEqual(t, nerdctl.MountCount, kata.MountCount)
	assert.False(t, nerdctl.Exceeded())
	assert.False(t, kata.Exceeded())
}

func TestNerdctlMountBudgetGrowsMonotonicallyWithWritablePaths(t *testing.T) {
	t.Parallel()

	previous := NerdctlMountBudget(NerdctlRuntime, nil, nil, 0)
	for count := 1; count <= 8; count++ {
		current := NerdctlMountBudget(NerdctlRuntime, nil, mountBudgetWritablePaths(count), 0)
		assert.Greater(t, current.LabelBytes, previous.LabelBytes)
		previous = current
	}
}

func TestNerdctlMountBudgetHostPathBudgetDrivesTheEstimate(t *testing.T) {
	t.Parallel()

	short := NerdctlMountBudget(NerdctlRuntime, nil, mountBudgetWritablePaths(6), 64)
	long := NerdctlMountBudget(NerdctlRuntime, nil, mountBudgetWritablePaths(6), 200)
	assert.Greater(t, long.LabelBytes, short.LabelBytes)
	assert.False(t, short.Exceeded())
	assert.True(t, long.Exceeded())
}

func TestMountBudgetExceededErrorMentionsMountCount(t *testing.T) {
	t.Parallel()

	err := ValidateNerdctlMountBudget(NerdctlRuntime, nil, mountBudgetWritablePaths(20), 0)
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "mount"), err.Error())
}

func TestNerdctlMountBudgetAccountsForRoleAndExtraMounts(t *testing.T) {
	t.Parallel()

	for _, runtimeName := range []string{NerdctlRuntime, KataRuntime} {
		opts := NodeContainerMountOptions{
			RoleNames:     []string{"work", "reporter"},
			RoleMountRoot: "/brand-root",
			ExtraMounts: []MountDescriptor{{
				Source: "/extra-reports",
				Target: "/brand-root/reports",
			}},
		}
		mounts := nodeContainerSystemMounts(runtimeName, opts)
		foundWork, foundReporter := false, false
		for _, m := range mounts {
			switch m.target {
			case "/brand-root/harness/work":
				foundWork = true
				assert.Equal(t, "/harness/work", m.source)
				assert.True(t, m.readOnly)
			case "/brand-root/session-store/reporter":
				foundReporter = true
				assert.Equal(t, "/reporter-session-store", m.source)
				assert.False(t, m.readOnly)
			}
		}
		assert.True(t, foundWork, "expected the work role mount in nodeContainerSystemMounts(%q)", runtimeName)
		assert.True(t, foundReporter, "expected the reporter role mount in nodeContainerSystemMounts(%q)", runtimeName)
	}
}

// TestNerdctlMountBudgetKataDriverGating pins Issue #48: only the nerdctl-driven Kata sandbox
// stores mounts in containerd's nerdctl/mounts label, so a docker-driven Kata sandbox must never
// fail the 4096-byte budget check.
func TestNerdctlMountBudgetKataDriverGating(t *testing.T) {
	t.Parallel()

	t.Run("docker driver skips the label budget", func(t *testing.T) {
		t.Parallel()

		assert.False(t, NerdctlMountBudgetAppliesForDriver(KataRuntime, KataDockerDriver))
		assert.False(t, NerdctlMountBudgetAppliesForDriver(KataRuntime, " Docker "))
		budget := NerdctlMountBudgetForDriver(KataRuntime, KataDockerDriver, nil, mountBudgetWritablePaths(20), 0, NodeContainerMountOptions{})
		assert.Zero(t, budget.LabelBytes)
		assert.Zero(t, budget.MountCount)
		require.NoError(t, ValidateNerdctlMountBudgetForDriver(KataRuntime, KataDockerDriver, nil, mountBudgetWritablePaths(20), 0, NodeContainerMountOptions{}))
	})

	t.Run("nerdctl and omitted drivers keep the label budget", func(t *testing.T) {
		t.Parallel()

		for _, driver := range []string{"", KataNerdctlDriver, "NERDCTL"} {
			assert.True(t, NerdctlMountBudgetAppliesForDriver(KataRuntime, driver), driver)
			err := ValidateNerdctlMountBudgetForDriver(KataRuntime, driver, nil, mountBudgetWritablePaths(20), 0, NodeContainerMountOptions{})
			require.Error(t, err, driver)
			var exceeded *MountBudgetExceededError
			require.True(t, errors.As(err, &exceeded), driver)
			assert.Equal(t, KataRuntime, exceeded.Runtime)
		}
	})

	t.Run("a non-empty driver never changes other runtimes", func(t *testing.T) {
		t.Parallel()

		assert.True(t, NerdctlMountBudgetAppliesForDriver(NerdctlRuntime, KataDockerDriver))
		assert.False(t, NerdctlMountBudgetAppliesForDriver(DockerRuntime, KataDockerDriver))
		assert.False(t, NerdctlMountBudgetAppliesForDriver(PodmanRuntime, ""))
		assert.False(t, NerdctlMountBudgetAppliesForDriver(HostRuntime, KataDockerDriver))
	})
}
