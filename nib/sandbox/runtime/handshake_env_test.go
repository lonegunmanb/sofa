package runtime_test

import (
	"slices"
	"testing"

	sdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	"github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBuildRunArgsAcceptsV1AndV2HarnessHandshakeCookies verifies the sandbox handshake allowlist
// accepts both harness protocol cookies while still rejecting arbitrary host environment entries.
func TestBuildRunArgsAcceptsV1AndV2HarnessHandshakeCookies(t *testing.T) {
	t.Parallel()

	v1Cookie := "NIB_HARNESS_PLUGIN=sofa-harness-v1"
	v2Cookie := sdk.Handshake.MagicCookieKey + "=" + sdk.Handshake.MagicCookieValue
	for _, cookie := range []string{v1Cookie, v2Cookie} {
		layout := runtime.SessionMountLayout{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
			HostOS:           "linux",
			Entrypoint:       "/.sofa/harness/nib-harness-demo",
			HostWorkspaceDir: t.TempDir(),
			HarnessDir:       t.TempDir(),
			PluginSocketDir:  t.TempDir(),
			ForAgentSession:  true,
			HandshakeEnv:     []string{cookie, "PLUGIN_PROTOCOL_VERSIONS=2"},
		}
		args, err := runtime.BuildRunArgs(layout)
		require.NoError(t, err, "cookie %q must be accepted", cookie)
		assert.True(t, slices.Contains(args, cookie), "rendered args must carry %q", cookie)
	}

	layout := runtime.SessionMountLayout{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "bridge"},
		HostOS:           "linux",
		HostWorkspaceDir: t.TempDir(),
		ForAgentSession:  true,
		HandshakeEnv:     []string{"HOST_SECRET=drop"},
	}
	_, err := runtime.BuildRunArgs(layout)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forbidden")
}
