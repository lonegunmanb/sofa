package runtime

import (
	"path/filepath"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testQCReprosTarget = "/.sofa/qc-repros"

func TestQCReprosContainerMounts(t *testing.T) {
	root := t.TempDir()
	wsDir := filepath.Join(root, "workspace")
	reproDir := filepath.Join(root, "qc-repros")

	baseSandbox := sandboxspec.SandboxConfig{
		Runtime: "docker",
		Image:   "alpine:3.20",
		Network: "bridge",
	}

	t.Run("QC layout mounts workspace ro and qc-repros rw", func(t *testing.T) {
		args, err := BuildRunArgs(SessionMountLayout{
			Sandbox:           baseSandbox,
			HostOS:            "linux",
			HostWorkspaceDir:  wsDir,
			ReadOnlyWorkspace: true,
			ExtraMounts:       []BindMount{{Source: reproDir, Target: testQCReprosTarget, ReadOnly: false}},
		})
		require.NoError(t, err)
		assert.Contains(t, args, filepath.Clean(wsDir)+":"+DefaultContainerWorkingDir+":ro")
		assert.Contains(t, args, filepath.Clean(reproDir)+":"+testQCReprosTarget+":rw")
	})

	t.Run("Worker layout mounts qc-repros ro", func(t *testing.T) {
		args, err := BuildRunArgs(SessionMountLayout{
			Sandbox:           baseSandbox,
			HostOS:            "linux",
			HostWorkspaceDir:  wsDir,
			ReadOnlyWorkspace: false,
			ExtraMounts:       []BindMount{{Source: reproDir, Target: testQCReprosTarget, ReadOnly: true}},
		})
		require.NoError(t, err)
		assert.Contains(t, args, filepath.Clean(reproDir)+":"+testQCReprosTarget+":ro")
	})

	t.Run("DuoReview expert layout mounts workspace ro and qc-repros ro", func(t *testing.T) {
		args, err := BuildRunArgs(SessionMountLayout{
			Sandbox:           baseSandbox,
			HostOS:            "linux",
			HostWorkspaceDir:  wsDir,
			ReadOnlyWorkspace: true,
			ExtraMounts:       []BindMount{{Source: reproDir, Target: testQCReprosTarget, ReadOnly: true}},
		})
		require.NoError(t, err)
		assert.Contains(t, args, filepath.Clean(wsDir)+":"+DefaultContainerWorkingDir+":ro")
		assert.Contains(t, args, filepath.Clean(reproDir)+":"+testQCReprosTarget+":ro")
	})

	t.Run("Empty QCReprosDir omits qc-repros mount", func(t *testing.T) {
		args, err := BuildRunArgs(SessionMountLayout{
			Sandbox:          baseSandbox,
			HostOS:           "linux",
			HostWorkspaceDir: wsDir,
		})
		require.NoError(t, err)
		for _, arg := range args {
			assert.NotContains(t, arg, testQCReprosTarget)
		}
	})

	t.Run("ManagedContainerLayout and descriptors include qc-repros rw", func(t *testing.T) {
		sockDir := filepath.Join(root, "plugin-sock")
		spec := ManagedContainerSpec{
			Sandbox:          baseSandbox,
			HostOS:           "linux",
			ContainerName:    "nib-managed-test",
			HostWorkspaceDir: wsDir,
			PluginSocketDir:  sockDir,
			SystemMounts:     []BindMount{{Source: reproDir, Target: testQCReprosTarget, ReadOnly: false}},
		}
		layout, err := ManagedContainerLayout(spec)
		require.NoError(t, err)
		assert.Contains(t, layout.ExtraMounts, BindMount{Source: reproDir, Target: testQCReprosTarget, ReadOnly: false})

		descs, err := ManagedContainerMountDescriptors(spec, "")
		require.NoError(t, err)
		var found bool
		for _, d := range descs {
			if d.Target == testQCReprosTarget {
				found = true
				assert.Equal(t, filepath.Clean(reproDir), d.Source)
				assert.False(t, d.ReadOnly)
			}
		}
		assert.True(t, found, "expected %s in ManagedContainerMountDescriptors", testQCReprosTarget)
	})
}
