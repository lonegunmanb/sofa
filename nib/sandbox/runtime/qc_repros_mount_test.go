package runtime

import (
	"path/filepath"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
			QCReprosDir:       reproDir,
			ReadOnlyQCRepros:  false,
		})
		require.NoError(t, err)
		assert.Contains(t, args, filepath.Clean(wsDir)+":"+DefaultContainerWorkingDir+":ro")
		assert.Contains(t, args, filepath.Clean(reproDir)+":"+ContainerQCReprosDir+":rw")
	})

	t.Run("Worker layout mounts qc-repros ro", func(t *testing.T) {
		args, err := BuildRunArgs(SessionMountLayout{
			Sandbox:           baseSandbox,
			HostOS:            "linux",
			HostWorkspaceDir:  wsDir,
			ReadOnlyWorkspace: false,
			QCReprosDir:       reproDir,
			ReadOnlyQCRepros:  true,
		})
		require.NoError(t, err)
		assert.Contains(t, args, filepath.Clean(reproDir)+":"+ContainerQCReprosDir+":ro")
	})

	t.Run("DuoReview expert layout mounts workspace ro and qc-repros ro", func(t *testing.T) {
		args, err := BuildRunArgs(SessionMountLayout{
			Sandbox:           baseSandbox,
			HostOS:            "linux",
			HostWorkspaceDir:  wsDir,
			ReadOnlyWorkspace: true,
			QCReprosDir:       reproDir,
			ReadOnlyQCRepros:  true,
		})
		require.NoError(t, err)
		assert.Contains(t, args, filepath.Clean(wsDir)+":"+DefaultContainerWorkingDir+":ro")
		assert.Contains(t, args, filepath.Clean(reproDir)+":"+ContainerQCReprosDir+":ro")
	})

	t.Run("Empty QCReprosDir omits qc-repros mount", func(t *testing.T) {
		args, err := BuildRunArgs(SessionMountLayout{
			Sandbox:          baseSandbox,
			HostOS:           "linux",
			HostWorkspaceDir: wsDir,
		})
		require.NoError(t, err)
		for _, arg := range args {
			assert.NotContains(t, arg, ContainerQCReprosDir)
		}
	})

	t.Run("NodeContainerLayout and descriptors include qc-repros rw", func(t *testing.T) {
		sockDir := filepath.Join(root, "plugin-sock")
		spec := NodeContainerSpec{
			Sandbox:          baseSandbox,
			HostOS:           "linux",
			ContainerName:    "sofa-node-test",
			HostWorkspaceDir: wsDir,
			PluginSocketDir:  sockDir,
			QCReprosDir:      reproDir,
		}
		layout, err := NodeContainerLayout(spec)
		require.NoError(t, err)
		assert.Equal(t, reproDir, layout.QCReprosDir)
		assert.False(t, layout.ReadOnlyQCRepros)

		descs, err := NodeContainerMountDescriptors(spec, "")
		require.NoError(t, err)
		var found bool
		for _, d := range descs {
			if d.Target == ContainerQCReprosDir {
				found = true
				assert.Equal(t, filepath.Clean(reproDir), d.Source)
				assert.False(t, d.ReadOnly)
			}
		}
		assert.True(t, found, "expected %s in NodeContainerMountDescriptors", ContainerQCReprosDir)
	})

	t.Run("Sibling role mounts consolidate skills tools and tool-ipc to preserve nerdctl label budget", func(t *testing.T) {
		execRoot := t.TempDir()
		spec := NodeContainerSpec{
			Sandbox:             baseSandbox,
			HostOS:              "linux",
			ContainerName:       "sofa-node-consolidated",
			HostWorkspaceDir:    wsDir,
			PluginSocketDir:     filepath.Join(execRoot, "plugin-sock"),
			WorkHarnessDir:      filepath.Join(execRoot, "h-work"),
			QCHarnessDir:        filepath.Join(execRoot, "h-qc"),
			WorkSkillsDir:       filepath.Join(execRoot, "skills", NodeWorkRole),
			QCSkillsDir:         filepath.Join(execRoot, "skills", NodeQCRole),
			WorkToolsDir:        filepath.Join(execRoot, "tools", NodeWorkRole),
			QCToolsDir:          filepath.Join(execRoot, "tools", NodeQCRole),
			WorkSessionStoreDir: filepath.Join(execRoot, "work-session-store"),
			QCSessionStoreDir:   filepath.Join(execRoot, "qc-session-store"),
			WorkToolIPCDir:      filepath.Join(execRoot, "tool-ipc", NodeWorkRole),
			QCToolIPCDir:        filepath.Join(execRoot, "tool-ipc", NodeQCRole),
			QCReprosDir:         filepath.Join(execRoot, "qc-repros"),
		}
		mounts := BuildNodeContainerMounts(spec)
		// 2 harness + 1 skills + 1 tools + 2 session-store + 1 tool-ipc = 7 (down from 10)
		require.Len(t, mounts, 7)
		assert.Contains(t, mounts, BindMount{Source: filepath.Join(execRoot, "skills"), Target: ContainerSkillsDir, ReadOnly: true})
		assert.Contains(t, mounts, BindMount{Source: filepath.Join(execRoot, "tools"), Target: ContainerToolsDir, ReadOnly: true})
		assert.Contains(t, mounts, BindMount{Source: filepath.Join(execRoot, "tool-ipc"), Target: ContainerToolIPCDir, ReadOnly: false})
	})
}
