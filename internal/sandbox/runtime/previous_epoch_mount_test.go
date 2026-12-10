package runtime_test

import (
	"path/filepath"
	"testing"

	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	"github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildRunArgsMountsPreviousEpochReferenceReadOnly(t *testing.T) {
	prev := t.TempDir()
	layout := deviceLayout(newFakeGitDir(t))
	layout.PreviousEpochDir = prev

	args, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)

	abs, err := filepath.Abs(prev)
	require.NoError(t, err)
	assertFlagPair(t, args, "-v", abs+":"+sandboxruntime.ContainerPreviousEpochDir+":ro")
}

func TestNodeContainerLayoutCarriesPreviousEpochReference(t *testing.T) {
	prev := t.TempDir()
	layout, err := sandboxruntime.NodeContainerLayout(sandboxruntime.NodeContainerSpec{
		Sandbox:          spec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostOS:           "linux",
		ContainerName:    "sofa-node-test",
		HostWorkspaceDir: newFakeGitDir(t),
		PluginSocketDir:  t.TempDir(),
		PreviousEpochDir: prev,
	})
	require.NoError(t, err)
	assert.Equal(t, prev, layout.PreviousEpochDir)
}
