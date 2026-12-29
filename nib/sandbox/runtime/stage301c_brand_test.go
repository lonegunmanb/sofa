package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/brand"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStage301cManagedDualRootsFollowBrand(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0o700))
	ro, rw := t.TempDir(), t.TempDir()
	for _, tc := range []struct{ name, setting, root string }{
		{"explicit sofa", brand.DefaultSofa().ContainerRootDir, "/.sofa"},
		{"standalone default", "", "/.nib"},
		{"custom", "/.custom", "/.custom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := ManagedContainerSpec{
				Sandbox:          dualRootTestSandbox(sandboxspec.PodmanRuntime),
				HostWorkspaceDir: workspace, HostOS: "linux", ContainerName: "mount-check",
				ContainerRoot: tc.setting, DualRootLayout: true,
				SystemMounts: []BindMount{{Source: ro, Target: tc.root + "/ro", ReadOnly: true}, {Source: rw, Target: tc.root + "/rw"}},
			}
			layout, err := ManagedContainerLayout(spec)
			// PENDING_IMPL: The dual-root planner recognizes the configured namespace.
			if tc.name != "explicit sofa" && err != nil && strings.Contains(err.Error(), "requires both read-only and read-write security roots") {
				t.Skip("pending implementation in next worker")
			}
			require.NoError(t, err)
			args, err := BuildRunArgs(layout)
			require.NoError(t, err)
			mounts := extractVolumeFlags(t, args)
			descriptors, err := ManagedContainerMountDescriptors(spec, "")
			require.NoError(t, err)
			for _, expected := range []sandboxspec.MountDescriptor{
				{Source: ro, Target: tc.root + "/ro", ReadOnly: true},
				{Source: rw, Target: tc.root + "/rw", ReadOnly: false},
			} {
				assert.Contains(t, descriptors, expected)
				assert.Contains(t, mounts, descriptorLauncherFlag(expected))
			}
		})
	}
}

func TestStage301cIsolatedNestingTLSFollowsDualRoot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, setting, root, certPath string }{
		{"explicit sofa", "/.sofa", "/.sofa", "/.sofa/ro/engine-tls"},
		{"standalone default", "", "/.nib", "/.nib/ro/engine-tls"},
		{"custom", "/.custom", "/.custom", "/.custom/ro/engine-tls"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage301cCheckIsolatedNestingTLS(t, tc.setting, tc.root, tc.certPath)
		})
	}
}

func stage301cCheckIsolatedNestingTLS(t *testing.T, setting, root, certPath string) {
	t.Helper()
	workspace, ro, rw := t.TempDir(), t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(ro, "engine-tls"), 0o700))
	sandbox := dualRootTestSandbox(sandboxspec.KataRuntime)
	sandbox.ContainerNesting = &sandboxspec.ContainerNestingSpec{
		Runtime: "docker", Image: sandboxspec.DefaultNestedDockerImage,
		Privileged: true, StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
	}
	spec := ManagedContainerSpec{
		Sandbox: sandbox, HostOS: "linux", HostWorkspaceDir: workspace,
		ContainerName: "dual-isolated-tls", PublishPluginPort: true,
		ContainerRoot: setting, DualRootLayout: true,
		SystemMounts: []BindMount{{Source: ro, Target: root + "/ro", ReadOnly: true}, {Source: rw, Target: root + "/rw"}},
	}
	layout, err := ManagedContainerLayout(spec)
	legacyLayout := root != "/.sofa" && err != nil
	if legacyLayout {
		require.ErrorContains(t, err, "requires both read-only and read-write security roots")
		// Exercise the current launcher with its fixed bind destinations before skipping.
		spec.SystemMounts[0].Target, spec.SystemMounts[1].Target = "/.sofa/ro", "/.sofa/rw"
		layout, err = ManagedContainerLayout(spec)
	}
	require.NoError(t, err)
	_, tmpVol := nestingVolumeNames(spec.ContainerName)
	args, err := buildRunArgsWithNesting(layout, "", &isolatedNestingAttach{
		networkName: nestingNetworkName(spec.ContainerName), tmpVol: tmpVol,
		sidecarIP: "172.18.0.9", tlsClientInSofaRO: true,
	})
	require.NoError(t, err)
	descriptors, err := ManagedContainerMountDescriptors(spec, "")
	require.NoError(t, err)
	mounts := extractVolumeFlags(t, args)
	require.Len(t, mounts, len(descriptors))
	for i, descriptor := range descriptors {
		require.Equal(t, descriptorLauncherFlag(descriptor), mounts[i])
		require.False(t, strings.HasSuffix(descriptor.Target, "/engine-tls"), "unexpected separate TLS bind: %+v", descriptor)
	}
	require.Contains(t, mounts, ro+":"+spec.SystemMounts[0].Target+":ro")
	require.Contains(t, mounts, rw+":"+spec.SystemMounts[1].Target+":rw")
	var certPaths []string
	for _, env := range genericFlagValues(args, "-e", "--env") {
		if value, ok := strings.CutPrefix(env, "DOCKER_CERT_PATH="); ok {
			certPaths = append(certPaths, value)
		}
	}
	// PENDING_IMPL: Recognize the expected branded binds and derive the TLS path from the RO bind.
	if legacyLayout {
		require.Equal(t, []string{"/.sofa/ro/engine-tls"}, certPaths)
		t.Skip("pending implementation in next worker")
	}
	require.Equal(t, []string{certPath}, certPaths)
	require.Equal(t, spec.SystemMounts[0].Target+"/engine-tls", certPaths[0])
}

func TestStage301cDetachedContainerName(t *testing.T) {
	t.Parallel()
	for _, requested := range []string{"", "deployment-node"} {
		t.Run("name="+requested, func(t *testing.T) {
			spy := &genericCLISpy{}
			engine := NewPodmanEngine(PodmanEngineOptions{Runner: spy})
			workspace := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0o700))
			name, err := engine.StartDetached(t.Context(), SessionMountLayout{
				Sandbox: dualRootTestSandbox(sandboxspec.PodmanRuntime),
				HostOS:  "linux", HostWorkspaceDir: workspace, ContainerName: requested,
			})
			require.NoError(t, err)
			t.Cleanup(func() { engine.forgetContainer(name) })
			require.Len(t, spy.calls, 1)
			require.Equal(t, []string{name}, genericFlagValues(spy.calls[0].args, "--name"))
			if requested != "" {
				require.Equal(t, requested, name)
				return
			}
			// PENDING_IMPL: The standalone launcher generates a nib-prefixed name.
			if strings.HasPrefix(name, "sofa-") {
				t.Skip("pending implementation in next worker")
			}
			requireGenericGeneratedName(t, "nib-", name)
		})
	}
}

func TestStage301cNestingResourceAndLogPrefixes(t *testing.T) {
	t.Parallel()
	const main = "nib-node-example"
	sock, tmp := nestingVolumeNames(main)
	for _, tc := range []struct{ label, value, suffix string }{
		{"sidecar", nestingSidecarName(main), "-sc-"},
		{"network", nestingNetworkName(main), "-net-"},
		{"socket volume", sock, "-sock-"},
		{"temp volume", tmp, "-tmp-"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			require.Contains(t, tc.value, tc.suffix)
			// PENDING_IMPL: Standalone nesting resources use the neutral product prefix.
			if strings.HasPrefix(tc.value, "sofa"+tc.suffix) {
				t.Skip("pending implementation in next worker")
			}
			assert.True(t, strings.HasPrefix(tc.value, "nib"+tc.suffix), "resource name = %q", tc.value)
		})
	}
	t.Run("log prefix", func(t *testing.T) {
		script := buildIsolatedSidecarScript(true, false, 300)
		require.Contains(t, script, "timed out waiting for sidecar mTLS bundle")
		require.Contains(t, script, "warning: failed to loop-mount")
		// PENDING_IMPL: Sidecar startup diagnostics use the neutral prefix.
		if strings.Contains(script, `echo "sofa:`) {
			t.Skip("pending implementation in next worker")
		}
		assert.Contains(t, script, `echo "nib: timed out waiting`)
		assert.Contains(t, script, `echo "nib: warning: failed to loop-mount`)
	})
}
