package runtime_test

import (
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/sandbox/spec"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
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
	assertFlagPair(t, args, "-v", abs+":/.nib/prev_epoch:ro")
}

func TestManagedContainerLayoutCarriesPreviousEpochReference(t *testing.T) {
	prev := t.TempDir()
	layout, err := sandboxruntime.ManagedContainerLayout(sandboxruntime.ManagedContainerSpec{
		Sandbox:          spec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostOS:           "linux",
		ContainerName:    "nib-managed-test",
		HostWorkspaceDir: newFakeGitDir(t),
		PluginSocketDir:  t.TempDir(),
		SystemMounts: []sandboxruntime.BindMount{{
			Source:   prev,
			Target:   "/.nib/prev_epoch",
			ReadOnly: true,
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, []sandboxruntime.BindMount{{
		Source:   prev,
		Target:   "/.nib/prev_epoch",
		ReadOnly: true,
	}}, layout.ExtraMounts)
}

func TestManagedContainerLayoutCarriesSidecarOnlyNestingEnv(t *testing.T) {
	layout, err := sandboxruntime.ManagedContainerLayout(sandboxruntime.ManagedContainerSpec{
		Sandbox:          spec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostOS:           "linux",
		ContainerName:    "nib-managed-env-test",
		HostWorkspaceDir: newFakeGitDir(t),
		PluginSocketDir:  t.TempDir(),
		NestingEnv:       map[string]string{"HTTPS_PROXY": "http://resolved-proxy.internal:3128"},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"HTTPS_PROXY": "http://resolved-proxy.internal:3128"}, layout.NestingEnv)
}
