package runtime

import (
	"path/filepath"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeContainerRootRejectsUnsafeRoots(t *testing.T) {
	t.Parallel()

	got, err := NormalizeContainerRoot("")
	require.NoError(t, err)
	assert.Equal(t, DefaultContainerRoot, got)

	got, err = NormalizeContainerRoot("/custom/root/")
	require.NoError(t, err)
	assert.Equal(t, "/custom/root", got)

	for _, raw := range []string{
		"/",
		"/workspace",
		"/workspace/",
		"/workspace/project",
		"/custom/../root",
		"relative/root",
		`/custom\root`,
		"/custom root",
		"/custom\nroot",
		"/custom\x00root",
	} {
		_, err := NormalizeContainerRoot(raw)
		assert.Error(t, err, "root %q must be rejected", raw)
	}
}

func TestContainerPluginDirForRootAndHomeDirValidation(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "/.nib/plugin", ContainerPluginDirForRoot(""))
	assert.Equal(t, "/.sofa/plugin", ContainerPluginDirForRoot("/.sofa"))
	assert.Equal(t, "/.nib/plugin", ContainerPluginDirForRoot("/workspace"))

	home, err := normalizeHomeDir("")
	require.NoError(t, err)
	assert.Equal(t, DefaultContainerHomeDir, home)

	home, err = normalizeHomeDir("/home/app")
	require.NoError(t, err)
	assert.Equal(t, "/home/app", home)

	for _, raw := range []string{"/", "relative", "/tmp/../home", `/tmp\home`, "/tmp//home", "/tmp/./home", "/tmp home", "/tmp\nhome"} {
		_, err := normalizeHomeDir(raw)
		assert.Error(t, err, "home %q must be rejected", raw)
	}
}

func TestBuildRunArgsAllowsNibSiblingMountsWithLLMProxy(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	layout := SessionMountLayout{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "docker",
			Image:   "alpine:3.20",
			Network: "bridge",
		},
		HostOS:               "linux",
		HostWorkspaceDir:     ws,
		LLMProxySocketPath:   filepath.Join(t.TempDir(), "llm-proxy.sock"),
		LLMProxyToken:        strings.Repeat("a", 32),
		LLMProxyUpstreamHost: "example.com",
		RoleMounts: []BindMount{{
			Source:   t.TempDir(),
			Target:   "/.nib/harness/work",
			ReadOnly: true,
		}},
		ExtraMounts: []BindMount{{
			Source:   t.TempDir(),
			Target:   "/.nib/bundle",
			ReadOnly: true,
		}},
	}

	args, err := BuildRunArgs(layout)
	require.NoError(t, err)
	assert.Contains(t, args, "SOFA_LLM_PROXY_SOCKET="+ContainerLLMProxySocketPath)
	mounts := collectVolumeFlagsForTest(args)
	assert.Contains(t, mounts, filepath.Clean(layout.LLMProxySocketPath)+":"+ContainerLLMProxySocketPath+":ro")
	assert.Contains(t, mounts, filepath.Clean(layout.RoleMounts[0].Source)+":/.nib/harness/work:ro")
	assert.Contains(t, mounts, filepath.Clean(layout.ExtraMounts[0].Source)+":/.nib/bundle:ro")
	for _, mount := range mounts {
		assert.False(t, strings.Contains(mount, ":"+ContainerLLMProxySocketDir+":ro"),
			"a sibling mount must not shadow the llm proxy directory: %s", mount)
	}
}

func TestBuildRunArgsRejectsReservedLLMProxyMounts(t *testing.T) {
	t.Parallel()

	base := SessionMountLayout{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "docker",
			Image:   "alpine:3.20",
			Network: "bridge",
		},
		HostOS:               "linux",
		HostWorkspaceDir:     t.TempDir(),
		LLMProxySocketPath:   filepath.Join(t.TempDir(), "llm-proxy.sock"),
		LLMProxyToken:        strings.Repeat("b", 32),
		LLMProxyUpstreamHost: "example.com",
	}

	cases := []struct {
		name   string
		mutate func(*SessionMountLayout)
	}{
		{"user mount under proxy dir", func(layout *SessionMountLayout) {
			layout.Sandbox.Mounts = []sandboxspec.MountSpec{{Source: t.TempDir(), Target: "/.nib/child"}}
		}},
		{"role exact proxy dir", func(layout *SessionMountLayout) {
			layout.RoleMounts = []BindMount{{Source: t.TempDir(), Target: ContainerLLMProxySocketDir}}
		}},
		{"extra exact proxy socket", func(layout *SessionMountLayout) {
			layout.ExtraMounts = []BindMount{{Source: t.TempDir(), Target: ContainerLLMProxySocketPath}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			layout := base
			tc.mutate(&layout)
			_, err := BuildRunArgs(layout)
			require.ErrorContains(t, err, "reserved for the llm proxy")
		})
	}
}

func TestBuildRunArgsUsesExplicitContainerRootAndHomeDir(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	bundleDir := t.TempDir()
	args, err := BuildRunArgs(SessionMountLayout{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "docker",
			Image:   "alpine:3.20",
			Network: "bridge",
		},
		HostOS:           "linux",
		HostWorkspaceDir: ws,
		ContainerRoot:    "/.sofa",
		HomeDir:          "/home/runner",
		BundleDir:        bundleDir,
	})
	require.NoError(t, err)
	assert.Contains(t, collectFlagValuesForTest(args, "-e"), "HOME=/home/runner")
	assert.Contains(t, collectVolumeFlagsForTest(args), filepath.Clean(bundleDir)+":/.sofa/bundle:ro")
}

func collectFlagValuesForTest(args []string, flag string) []string {
	var values []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			values = append(values, args[i+1])
		}
	}
	return values
}

func collectVolumeFlagsForTest(args []string) []string {
	return collectFlagValuesForTest(args, "-v")
}
