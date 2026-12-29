package runner

import (
	"testing"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/require"
)

func TestStage301cSofaRunnerKeepsHistoricalDualRootBinds(t *testing.T) {
	t.Parallel()
	spec := newSofaNodeSpecFor283b(t, "linux")
	spec.SofaRORootDir = t.TempDir()
	spec.SofaRWRootDir = t.TempDir()
	managed := BuildManagedContainerSpec(spec)
	require.Equal(t, "/.sofa", managed.ContainerRoot)
	require.True(t, managed.DualRootLayout)
	layout, err := sandboxruntime.ManagedContainerLayout(managed)
	require.NoError(t, err)
	args, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	mounts := stage16ExtractVolumes(t, args)
	require.Contains(t, mounts, stage16Volume{source: spec.SofaRORootDir, target: "/.sofa/ro", mode: "ro"})
	require.Contains(t, mounts, stage16Volume{source: spec.SofaRWRootDir, target: "/.sofa/rw", mode: "rw"})
	for _, mount := range mounts {
		require.NotEqual(t, "/.nib/ro", mount.target)
		require.NotEqual(t, "/.nib/rw", mount.target)
	}
}
