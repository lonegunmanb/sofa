package runtime_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExecRunnerContainerPluginDirDualRoot verifies that the dual-root node container can point
// the Linux UDS plugin channel at /.sofa/rw/plugin without relying on an in-container symlink.
func TestExecRunnerContainerPluginDirDualRoot(t *testing.T) {
	t.Parallel()

	hostSocketDir := t.TempDir()
	spec := runtime.ExecRunnerSpec{
		RuntimeBin:         "podman",
		HostOS:             "linux",
		ContainerName:      "sofa-node-dual-root",
		Entrypoint:         "/.sofa/harness/h0/sofa-harness-copilot",
		PluginSocketDir:    hostSocketDir,
		ContainerPluginDir: "  " + sandboxruntime.ContainerRWPluginDir + "/  ",
	}
	cfg := runtime.ExecClientConfig(spec, runtime.OpenerOptions{})
	cmd := exec.Command("ignored")
	cmd.Env = []string{
		"SOFA_HARNESS_PLUGIN=sofa-harness-v1",
		"PLUGIN_UNIX_SOCKET_DIR=/host/plugin-dir",
		"PLUGIN_PROTOCOL_VERSIONS=1",
	}
	r, err := cfg.RunnerFunc(nil, cmd, "")
	require.NoError(t, err)
	execRunner, ok := r.(*runtime.ExecContainerRunner)
	require.True(t, ok)

	joined := strings.Join(execRunner.Args(), "\x00")
	assert.Contains(t, joined, "-e\x00PLUGIN_UNIX_SOCKET_DIR="+sandboxruntime.ContainerRWPluginDir)
	assert.NotContains(t, joined, "PLUGIN_UNIX_SOCKET_DIR="+sandboxruntime.ContainerPluginDir)

	translator, ok := r.(interface {
		PluginToHost(string, string) (string, string, error)
		HostToPlugin(string, string) (string, string, error)
	})
	require.True(t, ok)

	netType, hostAddr, err := translator.PluginToHost("unix", sandboxruntime.ContainerRWPluginDir+"/plugin123")
	require.NoError(t, err)
	assert.Equal(t, "unix", netType)
	assert.Equal(t, filepath.Join(hostSocketDir, "plugin123"), hostAddr)

	revNet, revAddr, err := translator.HostToPlugin("unix", filepath.Join(hostSocketDir, "plugin123"))
	require.NoError(t, err)
	assert.Equal(t, "unix", revNet)
	assert.Equal(t, sandboxruntime.ContainerRWPluginDir+"/plugin123", revAddr)

	netType, untouched, err := translator.PluginToHost("unix", sandboxruntime.ContainerPluginDir+"/plugin123")
	require.NoError(t, err)
	assert.Equal(t, "unix", netType)
	assert.Equal(t, sandboxruntime.ContainerPluginDir+"/plugin123", untouched,
		"the legacy plugin directory must not be rewritten when ContainerPluginDir is overridden")
}

// TestExecRunnerContainerPluginDirDefaultsToLegacy verifies that an unset ContainerPluginDir
// preserves the pre-dual-root /.sofa/plugin behavior.
func TestExecRunnerContainerPluginDirDefaultsToLegacy(t *testing.T) {
	t.Parallel()

	hostSocketDir := t.TempDir()
	spec := runtime.ExecRunnerSpec{
		RuntimeBin:      "podman",
		HostOS:          "linux",
		ContainerName:   "sofa-node-legacy",
		Entrypoint:      "/.sofa/harness/work/sofa-harness-copilot",
		PluginSocketDir: hostSocketDir,
	}
	cfg := runtime.ExecClientConfig(spec, runtime.OpenerOptions{})
	cmd := exec.Command("ignored")
	cmd.Env = []string{
		"SOFA_HARNESS_PLUGIN=sofa-harness-v1",
		"PLUGIN_PROTOCOL_VERSIONS=1",
	}
	r, err := cfg.RunnerFunc(nil, cmd, "")
	require.NoError(t, err)
	execRunner, ok := r.(*runtime.ExecContainerRunner)
	require.True(t, ok)

	joined := strings.Join(execRunner.Args(), "\x00")
	assert.Contains(t, joined, "-e\x00PLUGIN_UNIX_SOCKET_DIR="+sandboxruntime.ContainerPluginDir)

	translator, ok := r.(interface {
		PluginToHost(string, string) (string, string, error)
		HostToPlugin(string, string) (string, string, error)
	})
	require.True(t, ok)
	netType, hostAddr, err := translator.PluginToHost("unix", sandboxruntime.ContainerPluginDir+"/plugin123")
	require.NoError(t, err)
	assert.Equal(t, "unix", netType)
	assert.Equal(t, filepath.Join(hostSocketDir, "plugin123"), hostAddr)
}
