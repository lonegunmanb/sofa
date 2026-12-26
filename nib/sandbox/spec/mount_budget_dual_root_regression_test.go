package spec_test

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const dualRootRegressionHarnessBytes = 146

func dualRootRegressionExecRoot(t *testing.T, execRootBytes int) string {
	t.Helper()
	parent := t.TempDir()
	if len(parent) >= execRootBytes-1 {
		t.Fatalf("test temp root %q is too long for %d-byte exec root", parent, execRootBytes)
	}
	root := filepath.Join(parent, strings.Repeat("x", execRootBytes-len(parent)-1))
	require.Len(t, root, execRootBytes)
	return root
}

func dualRootRegressionHarnessSource(index int) string {
	suffix := fmt.Sprintf("/.sofa/cache/plugins/github.com/org/harness-%d/1.2.3/linux_amd64", index)
	return "/home/" + strings.Repeat("u", dualRootRegressionHarnessBytes-len("/home/")-len(suffix)) + suffix
}

func dualRootRegressionDescriptors(
	t *testing.T,
	root, workspace, socket string,
	harnessCount int,
	sandboxMounts []spec.MountSpec,
	writablePaths []string,
) []spec.MountDescriptor {
	t.Helper()
	workMounts, err := sandboxruntime.ComputeWorkspaceMounts(workspace, false, writablePaths)
	require.NoError(t, err)
	descriptors := []spec.MountDescriptor{
		{Source: filepath.Join(root, "sofa-ro"), Target: "/.sofa/ro", ReadOnly: true},
		{Source: filepath.Join(root, "sofa-rw"), Target: "/.sofa/rw"},
	}
	for index := 0; index < harnessCount; index++ {
		source := dualRootRegressionHarnessSource(index)
		require.Len(t, source, dualRootRegressionHarnessBytes)
		descriptors = append(descriptors, spec.MountDescriptor{
			Source:   source,
			Target:   sandboxruntime.ContainerHarnessSlotDir(index),
			ReadOnly: true,
		})
	}
	for _, mount := range sandboxMounts {
		descriptors = append(descriptors, spec.MountDescriptor{
			Source: mount.Source, Target: mount.Target, ReadOnly: mount.ReadOnly,
		})
	}
	if socket != "" {
		descriptors = append(descriptors, spec.MountDescriptor{
			Source: socket, Target: sandboxruntime.ContainerLLMProxySocketPath, ReadOnly: true,
		})
	}
	for _, mount := range workMounts {
		descriptors = append(descriptors, spec.MountDescriptor{
			Source: mount.Source, Target: mount.Target, ReadOnly: mount.ReadOnly,
		})
	}
	return descriptors
}

func TestDualRootWorkspaceBudgetMatchesModeledWorkspaceRoot(t *testing.T) {
	const execRootBytes = 110
	root := dualRootRegressionExecRoot(t, execRootBytes)
	workspace := filepath.Join(root, "workspace")
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	paths := make([]string, 12)
	for index := range paths {
		paths[index] = fmt.Sprintf("generated-dir-%02d/**", index)
	}
	descriptors := dualRootRegressionDescriptors(t, root, workspace, "", 1, nil, paths)
	rendered := spec.RenderedNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", descriptors)
	opts := spec.DualRootMountBudgetOptions{DistinctHarnesses: 1}
	estimated := spec.DualRootNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", nil, paths, execRootBytes, opts)
	assert.Equal(t, rendered.LabelBytes, estimated.LabelBytes)
	assert.True(t, estimated.Exceeded(), "estimated=%d rendered=%d", estimated.LabelBytes, rendered.LabelBytes)
	assert.True(t, rendered.Exceeded(), "estimated=%d rendered=%d", estimated.LabelBytes, rendered.LabelBytes)
	require.Error(t, spec.ValidateDualRootNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", nil, paths, execRootBytes, opts))
	require.Error(t, spec.ValidateRenderedNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", descriptors))
}

func TestDualRootProxyBudgetMatchesResolvedSocketSource(t *testing.T) {
	const execRootBytes = 110
	root := dualRootRegressionExecRoot(t, execRootBytes)
	workspace := filepath.Join(root, "workspace")
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	paths := make([]string, 6)
	for index := range paths {
		paths[index] = fmt.Sprintf("generated-dir-%02d/**", index)
	}
	mounts := make([]spec.MountSpec, 0, 5)
	for index := 0; index < 5; index++ {
		mounts = append(mounts, spec.MountSpec{
			Source:   fmt.Sprintf("/opt/toolchains/go%d", index),
			Target:   fmt.Sprintf("/usr/local/go%d", index),
			ReadOnly: true,
		})
	}
	dir, err := os.MkdirTemp("/tmp", "l-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "p.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	descriptors := dualRootRegressionDescriptors(t, root, workspace, socket, 4, mounts, paths)
	rendered := spec.RenderedNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", descriptors)
	require.False(t, rendered.Exceeded(), "rendered=%d", rendered.LabelBytes)
	opts := spec.DualRootMountBudgetOptions{
		DistinctHarnesses:  4,
		HasLLMProxy:        true,
		LLMProxySocketPath: socket,
	}
	estimated := spec.DualRootNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", mounts, paths, execRootBytes, opts)
	assert.Equal(t, rendered.LabelBytes, estimated.LabelBytes)
	require.NoError(t, spec.ValidateDualRootNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", mounts, paths, execRootBytes, opts))
	require.NoError(t, spec.ValidateRenderedNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", descriptors))

	fallbackOpts := opts
	fallbackOpts.LLMProxySocketPath = ""
	fallback := spec.DualRootNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", mounts, paths, execRootBytes, fallbackOpts)
	assert.LessOrEqual(t, fallback.LabelBytes, estimated.LabelBytes)
	require.NoError(t, spec.ValidateDualRootNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", mounts, paths, execRootBytes, fallbackOpts))
}

func TestDualRootProxyBudgetTracksResolvedSocketLength(t *testing.T) {
	shortPath := "/tmp/l-0000000000/p.sock"
	longPath := "/tmp/" + strings.Repeat("x", 40) + "/l-0000000000/p.sock"
	short := spec.DualRootNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", nil, nil, 0, spec.DualRootMountBudgetOptions{
		DistinctHarnesses: 1, HasLLMProxy: true, LLMProxySocketPath: shortPath,
	})
	long := spec.DualRootNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", nil, nil, 0, spec.DualRootMountBudgetOptions{
		DistinctHarnesses: 1, HasLLMProxy: true, LLMProxySocketPath: longPath,
	})
	assert.Equal(t, len(longPath)-len(shortPath), long.LabelBytes-short.LabelBytes)
	fallback := spec.DualRootNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", nil, nil, 0, spec.DualRootMountBudgetOptions{
		DistinctHarnesses: 1, HasLLMProxy: true,
	})
	assert.LessOrEqual(t, fallback.LabelBytes, short.LabelBytes)
}

func TestDualRootWorkspaceRootOverrideUsesResolvedPath(t *testing.T) {
	const hostPathBytes = 110
	defaultRootBytes := hostPathBytes + len("/workspace")
	customRoot := "/srv/custom/workspace"
	defaultBudget := spec.DualRootNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", nil, nil, hostPathBytes, spec.DualRootMountBudgetOptions{
		DistinctHarnesses: 1,
	})
	customBudget := spec.DualRootNerdctlMountBudgetForDriver(spec.NerdctlRuntime, "", nil, nil, hostPathBytes, spec.DualRootMountBudgetOptions{
		DistinctHarnesses: 1,
		WorkspaceRoot:     customRoot,
	})
	assert.Equal(t, (len(customRoot)-defaultRootBytes)*2, customBudget.LabelBytes-defaultBudget.LabelBytes)
}
