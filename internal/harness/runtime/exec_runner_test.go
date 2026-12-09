package runtime_test

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExecRunnerContainerPluginPort pins the per-role container listener of a shared node container:
// the exec launcher must hand the plugin its own PLUGIN_MIN_PORT/PLUGIN_MAX_PORT pair and translate
// that container port to the host port published for it, so expert1 (19501) and expert2 (19502) can
// run concurrently with work/qc (19500) without an EADDRINUSE collision.
func TestExecRunnerContainerPluginPort(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		containerPort int
		wantPort      int
	}{
		{name: "zero value falls back to the shared plugin port", containerPort: 0, wantPort: sandboxruntime.ContainerPluginPort},
		{name: "work and qc keep port 19500", containerPort: sandboxruntime.ContainerPluginPort, wantPort: 19500},
		{name: "expert1 uses port 19501", containerPort: sandboxruntime.ContainerExpert1PluginPort, wantPort: 19501},
		{name: "expert2 uses port 19502", containerPort: sandboxruntime.ContainerExpert2PluginPort, wantPort: 19502},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			spec := runtime.ExecRunnerSpec{
				RuntimeBin:          "podman",
				HostOS:              "darwin",
				ContainerName:       "sofa-node-1-abc",
				Entrypoint:          "/.sofa/harness/expert1/sofa-harness-copilot",
				WorkingDir:          "/workspace",
				HostPluginPort:      49161,
				ContainerPluginPort: tc.containerPort,
			}
			cfg := runtime.ExecClientConfig(spec, runtime.OpenerOptions{})
			cmd := exec.Command("ignored")
			cmd.Env = []string{
				"SOFA_HARNESS_PLUGIN=sofa-harness-v1",
				"PLUGIN_UNIX_SOCKET_DIR=/host/socket",
				"PLUGIN_MIN_PORT=10000",
				"PLUGIN_MAX_PORT=10010",
				"PLUGIN_PROTOCOL_VERSIONS=1",
			}
			r, err := cfg.RunnerFunc(nil, cmd, "")
			require.NoError(t, err)
			execRunner, ok := r.(*runtime.ExecContainerRunner)
			require.True(t, ok)

			joined := strings.Join(execRunner.Args(), "\x00")
			assert.Contains(t, joined, "-e\x00PLUGIN_MIN_PORT="+strconv.Itoa(tc.wantPort))
			assert.Contains(t, joined, "-e\x00PLUGIN_MAX_PORT="+strconv.Itoa(tc.wantPort))
			assert.NotContains(t, joined, "PLUGIN_MIN_PORT=10000")
			assert.NotContains(t, joined, "PLUGIN_UNIX_SOCKET_DIR")

			translator, ok := r.(interface {
				PluginToHost(string, string) (string, string, error)
				HostToPlugin(string, string) (string, string, error)
			})
			require.True(t, ok)
			netType, hostAddr, err := translator.PluginToHost("tcp", "0.0.0.0:"+strconv.Itoa(tc.wantPort))
			require.NoError(t, err)
			assert.Equal(t, "tcp", netType)
			assert.Equal(t, "127.0.0.1:49161", hostAddr)

			netType, pluginAddr, err := translator.HostToPlugin("tcp", "127.0.0.1:49161")
			require.NoError(t, err)
			assert.Equal(t, "tcp", netType)
			assert.Equal(t, "127.0.0.1:"+strconv.Itoa(tc.wantPort), pluginAddr)

			// A listener on another role's port is never rewritten: it can only be a wrong role.
			netType, untouched, err := translator.PluginToHost("tcp", "0.0.0.0:19500")
			require.NoError(t, err)
			if tc.wantPort == 19500 {
				assert.Equal(t, "127.0.0.1:49161", untouched)
			} else {
				assert.Equal(t, "tcp", netType)
				assert.Equal(t, "0.0.0.0:19500", untouched)
			}
		})
	}
}

// TestExecRunnerSpecRejectsInvalidContainerPluginPort pins the guard rails of the new field.
func TestExecRunnerSpecRejectsInvalidContainerPluginPort(t *testing.T) {
	t.Parallel()

	for _, port := range []int{-1, 70000} {
		spec := runtime.ExecRunnerSpec{
			RuntimeBin:          "podman",
			HostOS:              "darwin",
			ContainerName:       "sofa-node-1-abc",
			Entrypoint:          "/.sofa/harness/work/sofa-harness-copilot",
			HostPluginPort:      49152,
			ContainerPluginPort: port,
		}
		cfg := runtime.ExecClientConfig(spec, runtime.OpenerOptions{})
		_, err := cfg.RunnerFunc(nil, exec.Command("ignored"), "")
		require.Error(t, err, "container plugin port %d must be rejected", port)
		assert.Contains(t, err.Error(), "plugin port")
	}
}
