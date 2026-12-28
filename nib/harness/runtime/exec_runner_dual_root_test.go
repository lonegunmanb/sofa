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
	const overrideDir = "/.sofa/custom-plugin"
	spec := runtime.ExecRunnerSpec{
		RuntimeBin:         "podman",
		HostOS:             "linux",
		ContainerName:      "sofa-node-dual-root",
		Entrypoint:         "/.sofa/harness/h0/sofa-harness-copilot",
		PluginSocketDir:    hostSocketDir,
		ContainerPluginDir: "  " + overrideDir + "/  ",
	}
	cfg := runtime.ExecClientConfig(spec, runtime.OpenerOptions{})
	cmd := exec.Command("ignored")
	cmd.Env = []string{ //nolint:tmgocheck // stubbed command inspects scrubbed child env without launching an OS process
		"SOFA_HARNESS_PLUGIN=sofa-harness-v1",
		"PLUGIN_UNIX_SOCKET_DIR=/host/plugin-dir",
		"PLUGIN_PROTOCOL_VERSIONS=1",
	}
	r, err := cfg.RunnerFunc(nil, cmd, "")
	require.NoError(t, err)
	execRunner, ok := r.(*runtime.ExecContainerRunner)
	require.True(t, ok)

	joined := strings.Join(execRunner.Args(), "\x00")
	assert.Contains(t, joined, "-e\x00PLUGIN_UNIX_SOCKET_DIR="+overrideDir)
	assert.NotContains(t, joined, "PLUGIN_UNIX_SOCKET_DIR="+sandboxruntime.ContainerPluginDir)
	assert.NotContains(t, joined, "PLUGIN_UNIX_SOCKET_DIR=/.sofa/plugin")

	translator, ok := r.(interface {
		PluginToHost(string, string) (string, string, error)
		HostToPlugin(string, string) (string, string, error)
	})
	require.True(t, ok)

	netType, hostAddr, err := translator.PluginToHost("unix", overrideDir+"/plugin123")
	require.NoError(t, err)
	assert.Equal(t, "unix", netType)
	assert.Equal(t, filepath.Join(hostSocketDir, "plugin123"), hostAddr)

	revNet, revAddr, err := translator.HostToPlugin("unix", filepath.Join(hostSocketDir, "plugin123"))
	require.NoError(t, err)
	assert.Equal(t, "unix", revNet)
	assert.Equal(t, overrideDir+"/plugin123", revAddr)

	netType, untouched, err := translator.PluginToHost("unix", "/.sofa/plugin/plugin123")
	require.NoError(t, err)
	assert.Equal(t, "unix", netType)
	assert.Equal(t, "/.sofa/plugin/plugin123", untouched,
		"the legacy plugin directory must not be rewritten when ContainerPluginDir is overridden")
}

// TestExecRunnerContainerPluginDirDefaultsToCanonical verifies that an unset ContainerPluginDir
// defaults to the canonical /.sofa/rw/plugin directory.
func TestExecRunnerContainerPluginDirDefaultsToCanonical(t *testing.T) {
	t.Parallel()

	hostSocketDir := t.TempDir()
	spec := runtime.ExecRunnerSpec{
		RuntimeBin:      "podman",
		HostOS:          "linux",
		ContainerName:   "sofa-node-canonical",
		Entrypoint:      "/.sofa/harness/work/sofa-harness-copilot",
		PluginSocketDir: hostSocketDir,
	}
	cfg := runtime.ExecClientConfig(spec, runtime.OpenerOptions{})
	cmd := exec.Command("ignored")
	cmd.Env = []string{ //nolint:tmgocheck // stubbed command inspects scrubbed child env without launching an OS process
		"SOFA_HARNESS_PLUGIN=sofa-harness-v1",
		"PLUGIN_PROTOCOL_VERSIONS=1",
	}
	r, err := cfg.RunnerFunc(nil, cmd, "")
	require.NoError(t, err)
	execRunner, ok := r.(*runtime.ExecContainerRunner)
	require.True(t, ok)

	joined := strings.Join(execRunner.Args(), "\x00")
	assert.Contains(t, joined, "-e\x00PLUGIN_UNIX_SOCKET_DIR=/.sofa/rw/plugin")

	translator, ok := r.(interface {
		PluginToHost(string, string) (string, string, error)
		HostToPlugin(string, string) (string, string, error)
	})
	require.True(t, ok)
	netType, hostAddr, err := translator.PluginToHost("unix", "/.sofa/rw/plugin/plugin123")
	require.NoError(t, err)
	assert.Equal(t, "unix", netType)
	assert.Equal(t, filepath.Join(hostSocketDir, "plugin123"), hostAddr)
	revNet, revAddr, err := translator.HostToPlugin("unix", filepath.Join(hostSocketDir, "plugin123"))
	require.NoError(t, err)
	assert.Equal(t, "unix", revNet)
	assert.Equal(t, "/.sofa/rw/plugin/plugin123", revAddr)
}
