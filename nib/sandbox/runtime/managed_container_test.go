package runtime_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newManagedContainerWorkspace(t *testing.T) string {
	t.Helper()
	workspace := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	return workspace
}

func TestManagedContainerLayoutMapsCustomMountsAndSortedEnv(t *testing.T) {
	t.Parallel()
	systemDir := t.TempDir()
	roleDir := t.TempDir()
	spec := runtime.ManagedContainerSpec{
		Sandbox: sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:3.20", Network: "none"},
		SystemMounts: []runtime.BindMount{
			{Source: systemDir, Target: "/opt/nib/system", ReadOnly: true},
		},
		RoleMounts: []runtime.BindMount{
			{Source: roleDir, Target: "/opt/nib/role", ReadOnly: false},
		},
		Env: map[string]string{"ZETA": "last", "ALPHA": "first", "MIDDLE": "middle"},
	}
	layout, err := runtime.ManagedContainerLayout(spec)
	require.NoError(t, err)
	assert.True(t, layout.Detached)
	assert.True(t, layout.SharedNodeContainer)
	assert.Equal(t, "/bin/sh", layout.Entrypoint)
	assert.Equal(t, []string{"-c", runtime.NodeContainerBlockingScript}, layout.Args)
	assert.Equal(t, runtime.DefaultContainerRoot, layout.ContainerRoot)
	assert.Equal(t, runtime.DefaultContainerHomeDir, layout.HomeDir)
	assert.Equal(t, []string{"ALPHA=first", "MIDDLE=middle", "ZETA=last"}, layout.Env)
	assert.Equal(t, []runtime.BindMount{{Source: systemDir, Target: "/opt/nib/system", ReadOnly: true}}, layout.ExtraMounts)
	assert.Equal(t, []runtime.BindMount{{Source: roleDir, Target: "/opt/nib/role"}}, layout.RoleMounts)

	spec.RoleMounts[0].Target = "/mutated"
	assert.Equal(t, "/opt/nib/role", layout.RoleMounts[0].Target, "layout must own a copy of RoleMounts")
}

func TestManagedContainerLayoutRejectsUnsafeEnvKeys(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{name: "empty", env: map[string]string{"": "value"}, wantErr: "empty"},
		{name: "equals", env: map[string]string{"A=B": "value"}, wantErr: "must not contain"},
		{name: "nul", env: map[string]string{"A\x00B": "value"}, wantErr: "must not contain"},
		{name: "control", env: map[string]string{"A\nB": "value"}, wantErr: "must not contain"},
		{name: "reserved llm proxy", env: map[string]string{"SOFA_LLM_PROXY_TOKEN": "value"}, wantErr: "reserved"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := runtime.ManagedContainerLayout(runtime.ManagedContainerSpec{
				Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:3.20", Network: "none"},
				HostWorkspaceDir: t.TempDir(),
				ContainerRoot:    "/.nib",
				Env:              tc.env,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

type managedContainerTestRunner struct {
	runs [][]string
}

func (r *managedContainerTestRunner) Run(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
	r.runs = append(r.runs, append([]string(nil), args...))
	return "managed-container-id\n", "", 0, nil
}

func TestStartManagedContainerPluginlessGenericContainer(t *testing.T) {
	t.Parallel()
	workspace := newManagedContainerWorkspace(t)
	spec := runtime.ManagedContainerSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:3.20", Network: "none"},
		HostOS:           "linux",
		ContainerName:    "nib-generic-container",
		HostWorkspaceDir: workspace,
		Env:              map[string]string{"B": "2", "A": "1"},
	}
	layout, err := runtime.ManagedContainerLayout(spec)
	require.NoError(t, err)
	assert.False(t, layout.ForAgentSession)
	assert.False(t, layout.PublishPluginPort)
	assert.Empty(t, layout.PluginSocketDir)

	runner := &managedContainerTestRunner{}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: runner})
	handle, err := engine.StartManagedContainer(context.Background(), spec)
	require.NoError(t, err)
	assert.Equal(t, spec.ContainerName, handle.ContainerName)
	assert.Zero(t, handle.HostPluginPort)
	require.Len(t, runner.runs, 1)
	args := runner.runs[0]
	assert.Equal(t, "run", args[0])
	assert.NotContains(t, args, "-p")
	assert.NotContains(t, strings.Join(args, "\n"), "/.nib/plugin")
	volumes := managedContainerFlagValues(args, "-v")
	require.NotEmpty(t, volumes)
	assert.Equal(t, filepath.Join(workspace, ".git")+":/workspace/.git:ro", volumes[len(volumes)-1])
}

func TestManagedContainerLLMProxyTripleAndGitGuardOrder(t *testing.T) {
	t.Parallel()
	workspace := newManagedContainerWorkspace(t)
	systemDir := t.TempDir()
	roleDir := t.TempDir()
	socketPath := filepath.Join(t.TempDir(), "llm-proxy.sock")
	spec := runtime.ManagedContainerSpec{
		Sandbox:              sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:3.20", Network: "none"},
		HostOS:               "linux",
		ContainerName:        "nib-generic-llm-proxy",
		HostWorkspaceDir:     workspace,
		SystemMounts:         []runtime.BindMount{{Source: systemDir, Target: "/opt/nib/system", ReadOnly: true}},
		RoleMounts:           []runtime.BindMount{{Source: roleDir, Target: "/opt/nib/role", ReadOnly: false}},
		LLMProxySocketPath:   socketPath,
		LLMProxyToken:        testLLMProxyVirtualToken,
		LLMProxyUpstreamHost: "api.example.com",
	}
	layout, err := runtime.ManagedContainerLayout(spec)
	require.NoError(t, err)
	assert.Equal(t, spec.LLMProxySocketPath, layout.LLMProxySocketPath)
	assert.Equal(t, spec.LLMProxyToken, layout.LLMProxyToken)
	assert.Equal(t, spec.LLMProxyUpstreamHost, layout.LLMProxyUpstreamHost)

	args, err := runtime.BuildRunArgs(layout)
	require.NoError(t, err)
	assert.Contains(t, args, runtime.EnvLLMProxySocket+"="+runtime.ContainerLLMProxySocketPath)
	assert.Contains(t, args, runtime.EnvLLMProxyToken+"="+testLLMProxyVirtualToken)
	assert.Contains(t, args, runtime.EnvLLMProxyUpstream+"=api.example.com")
	mounts := managedContainerFlagValues(args, "-v")
	require.NotEmpty(t, mounts)
	assert.Equal(t, filepath.Join(workspace, ".git")+":/workspace/.git:ro", mounts[len(mounts)-1])

	descriptors, err := runtime.ManagedContainerMountDescriptors(spec, "")
	require.NoError(t, err)
	indexes := map[string]int{}
	for i, descriptor := range descriptors {
		indexes[descriptor.Target] = i
	}
	require.Contains(t, indexes, "/opt/nib/system")
	require.Contains(t, indexes, runtime.ContainerLLMProxySocketPath)
	require.Contains(t, indexes, "/opt/nib/role")
	require.Contains(t, indexes, "/workspace/.git")
	assert.Less(t, indexes["/opt/nib/system"], indexes[runtime.ContainerLLMProxySocketPath])
	assert.Less(t, indexes[runtime.ContainerLLMProxySocketPath], indexes["/opt/nib/role"])
	assert.Less(t, indexes["/opt/nib/role"], indexes["/workspace/.git"])
	last := descriptors[len(descriptors)-1]
	assert.Equal(t, "/workspace/.git", last.Target)
	assert.True(t, last.ReadOnly)
}

func managedContainerFlagValues(args []string, flag string) []string {
	var values []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			values = append(values, args[i+1])
		}
	}
	return values
}
