package runtime_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
)

const testLLMProxyVirtualToken = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789_-AbCd"

func llmProxyTestLayout(t *testing.T) runtime.SessionMountLayout {
	t.Helper()
	return runtime.SessionMountLayout{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   "alpine:latest",
			Network: "none",
		},
		HostOS:               "linux",
		HostWorkspaceDir:     t.TempDir(),
		LLMProxySocketPath:   filepath.Join(t.TempDir(), "p.sock"),
		LLMProxyToken:        testLLMProxyVirtualToken,
		LLMProxyUpstreamHost: "api.openai.com",
	}
}

func TestBuildRunArgsMountsLLMProxySocketAndInjectsVirtualToken(t *testing.T) {
	layout := llmProxyTestLayout(t)
	args, err := runtime.BuildRunArgs(layout)
	require.NoError(t, err)

	assert.Contains(t, args, "--network")
	index := indexOf(args, "--network")
	require.GreaterOrEqual(t, index, 0)
	assert.Equal(t, "none", args[index+1])

	socketPathAbs, err := filepath.Abs(layout.LLMProxySocketPath)
	require.NoError(t, err)
	assert.Contains(t, args, socketPathAbs+":"+runtime.ContainerLLMProxySocketPath+":ro")
	assert.Contains(t, args, runtime.EnvLLMProxySocket+"="+runtime.ContainerLLMProxySocketPath)
	assert.Contains(t, args, runtime.EnvLLMProxyToken+"="+testLLMProxyVirtualToken)
	assert.Contains(t, args, runtime.EnvLLMProxyUpstream+"=api.openai.com")
}

func TestBuildRunArgsWithoutLLMProxyConfigIsUnchanged(t *testing.T) {
	layout := llmProxyTestLayout(t)
	layout.LLMProxySocketPath = ""
	layout.LLMProxyToken = ""
	layout.LLMProxyUpstreamHost = ""
	args, err := runtime.BuildRunArgs(layout)
	require.NoError(t, err)
	joined := strings.Join(args, "\n")
	assert.NotContains(t, joined, "/.nib")
	assert.NotContains(t, joined, "SOFA_LLM_PROXY_")
}

func TestBuildRunArgsRejectsMalformedLLMProxyConfig(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*runtime.SessionMountLayout)
		wantErr string
	}{
		{
			name: "token without socket",
			mutate: func(layout *runtime.SessionMountLayout) {
				layout.LLMProxySocketPath = ""
			},
			wantErr: "llm proxy",
		},
		{
			name: "socket without token",
			mutate: func(layout *runtime.SessionMountLayout) {
				layout.LLMProxyToken = ""
			},
			wantErr: "llm proxy",
		},
		{
			name: "relative socket path",
			mutate: func(layout *runtime.SessionMountLayout) {
				layout.LLMProxySocketPath = "relative/llm-proxy.sock"
			},
			wantErr: "absolute",
		},
		{
			name: "malformed token",
			mutate: func(layout *runtime.SessionMountLayout) {
				layout.LLMProxyToken = "short token with spaces"
			},
			wantErr: "token",
		},
		{
			name: "malformed upstream host",
			mutate: func(layout *runtime.SessionMountLayout) {
				layout.LLMProxyUpstreamHost = "api.openai.com\n-e EVIL=1"
			},
			wantErr: "upstream",
		},
		{
			name: "sandbox mount shadows proxy mount",
			mutate: func(layout *runtime.SessionMountLayout) {
				layout.Sandbox.Mounts = []sandboxspec.MountSpec{{Source: layout.HostWorkspaceDir, Target: "/.nib/llm-proxy.sock", ReadOnly: true}}
			},
			wantErr: "reserved",
		},
		{
			name: "explicit env overrides reserved proxy env",
			mutate: func(layout *runtime.SessionMountLayout) {
				layout.Env = []string{"SOFA_LLM_PROXY_TOKEN=real-key-must-not-pass"}
			},
			wantErr: "reserved",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			layout := llmProxyTestLayout(t)
			tc.mutate(&layout)
			_, err := runtime.BuildRunArgs(layout)
			require.Error(t, err)
			assert.Contains(t, strings.ToLower(err.Error()), strings.ToLower(tc.wantErr))
		})
	}
}

func TestManagedContainerLayoutPropagatesLLMProxyConfig(t *testing.T) {
	ws := t.TempDir()
	sockDir := t.TempDir()
	spec := runtime.ManagedContainerSpec{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   "alpine:latest",
			Network: "none",
		},
		HostOS:               "linux",
		ContainerName:        "nib-node-llm-proxy",
		HostWorkspaceDir:     ws,
		PluginSocketDir:      t.TempDir(),
		LLMProxySocketPath:   filepath.Join(sockDir, "p.sock"),
		LLMProxyToken:        testLLMProxyVirtualToken,
		LLMProxyUpstreamHost: "api.openai.com",
	}
	layout, err := runtime.ManagedContainerLayout(spec)
	require.NoError(t, err)
	assert.Equal(t, spec.LLMProxySocketPath, layout.LLMProxySocketPath)
	assert.Equal(t, spec.LLMProxyToken, layout.LLMProxyToken)
	assert.Equal(t, spec.LLMProxyUpstreamHost, layout.LLMProxyUpstreamHost)

	args, err := runtime.BuildRunArgs(layout)
	require.NoError(t, err)
	assert.Contains(t, args, runtime.EnvLLMProxyToken+"="+testLLMProxyVirtualToken)
}

func indexOf(values []string, want string) int {
	for index, value := range values {
		if value == want {
			return index
		}
	}
	return -1
}
