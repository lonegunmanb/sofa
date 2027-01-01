package runtime_test

import (
	"os/exec"
	"testing"

	sdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestContainerLaunchersPropagateHarnessHandshakeCookie pins the v1/v2 handshake cookie through
// both production container launcher constructors on Unix-socket (linux) and TCP (non-linux)
// transports while keeping unrelated host environment variables filtered.
func TestContainerLaunchersPropagateHarnessHandshakeCookie(t *testing.T) {
	t.Parallel()

	v1Cookie := "NIB_HARNESS_PLUGIN=legacy-cookie"
	v2Cookie := sdk.Handshake.MagicCookieKey + "=" + sdk.Handshake.MagicCookieValue

	for _, cookie := range []struct {
		name  string
		value string
	}{
		{name: "v1", value: v1Cookie},
		{name: "v2", value: v2Cookie},
	} {
		cookie := cookie
		for _, hostOS := range []string{"linux", "darwin"} {
			hostOS := hostOS
			t.Run(cookie.name+"/"+hostOS+"/exec", func(t *testing.T) {
				t.Parallel()
				cmd := exec.Command("ignored")
				cmd.Env = []string{
					cookie.value,
					"PLUGIN_PROTOCOL_VERSIONS=2",
					"PLUGIN_CLIENT_CERT=cert",
					"HOST_SECRET=drop",
				}
				spec := runtime.ExecRunnerSpec{
					RuntimeBin:      "podman",
					HostOS:          hostOS,
					ContainerName:   "sofa-node-current",
					Entrypoint:      "/.sofa/harness/work/nib-harness-demo",
					PluginSocketDir: t.TempDir(),
					HostPluginPort:  49161,
				}
				runner, err := runtime.NewExecContainerRunnerFunc(spec)(nil, cmd, "")
				require.NoError(t, err)
				args := runner.(*runtime.ExecContainerRunner).Args()
				assert.Contains(t, args, cookie.value)
				assert.NotContains(t, args, "HOST_SECRET=drop")
			})
			t.Run(cookie.name+"/"+hostOS+"/container", func(t *testing.T) {
				t.Parallel()
				cmd := exec.Command("ignored")
				cmd.Env = []string{
					cookie.value,
					"PLUGIN_PROTOCOL_VERSIONS=2",
					"PLUGIN_CLIENT_CERT=cert",
					"HOST_SECRET=drop",
				}
				layout := sandboxruntime.SessionMountLayout{
					Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
					HostOS:           hostOS,
					Entrypoint:       "/.sofa/harness/nib-harness-demo",
					HostWorkspaceDir: t.TempDir(),
					HarnessDir:       t.TempDir(),
					PluginSocketDir:  t.TempDir(),
					ForAgentSession:  true,
				}
				runner, err := runtime.NewContainerRunnerFunc(layout, "podman")(nil, cmd, t.TempDir())
				require.NoError(t, err)
				args := runner.(*runtime.ContainerRunner).Args()
				assert.Contains(t, args, cookie.value)
				assert.NotContains(t, args, "HOST_SECRET=drop")
			})
		}
	}
}
