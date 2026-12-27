package runtime_test

import (
	"path"
	"slices"
	"testing"

	"github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func linuxPodmanManagedSpec(t *testing.T, socketDir string) runtime.ManagedContainerSpec {
	t.Helper()
	return runtime.ManagedContainerSpec{
		Sandbox:           sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:3.20", Network: "bridge"},
		HostOS:            "linux",
		ContainerName:     "qc-managed-tcp",
		HostWorkspaceDir:  t.TempDir(),
		PublishPluginPort: true,
		PluginSocketDir:   socketDir,
		ExtraPluginPorts:  []int{19501},
	}
}

func TestManagedContainerExplicitTCPOnLinuxPublishesAllPortsAndOmitsUDS(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		socketDir string
	}{
		{name: "socket dir unset", socketDir: ""},
		{name: "socket dir set", socketDir: t.TempDir()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := linuxPodmanManagedSpec(t, tc.socketDir)
			layout, err := runtime.ManagedContainerLayout(spec)
			require.NoError(t, err)
			assert.True(t, layout.PublishPluginPort)
			assert.True(t, layout.ForAgentSession)
			assert.Empty(t, layout.PluginSocketDir)
			assert.Equal(t, []int{19501}, layout.ExtraPluginPorts)

			args, err := runtime.BuildRunArgs(layout)
			require.NoError(t, err)
			assert.True(t, slices.Contains(args, "127.0.0.1::19500"), "primary plugin port must be published")
			assert.True(t, slices.Contains(args, "127.0.0.1::19501"), "extra plugin port must be published")
			assert.False(t, slices.Contains(args, "127.0.0.1::19502"), "unrequested extra port must not be published")

			descriptors, err := runtime.ManagedContainerMountDescriptors(spec, "")
			require.NoError(t, err)
			pluginTarget := path.Join(runtime.DefaultContainerRoot, "plugin")
			for _, descriptor := range descriptors {
				assert.NotEqual(t, pluginTarget, descriptor.Target, "TCP mode must not mount the UDS socket dir")
				if tc.socketDir != "" {
					assert.NotEqual(t, tc.socketDir, descriptor.Source, "TCP mode must not mount the supplied UDS dir")
				}
			}
		})
	}
}

func TestManagedContainerLinuxUDSOnlyAndPluginlessModesRemainSupported(t *testing.T) {
	t.Parallel()
	t.Run("UDS-only", func(t *testing.T) {
		t.Parallel()
		socketDir := t.TempDir()
		spec := linuxPodmanManagedSpec(t, socketDir)
		spec.PublishPluginPort = false
		spec.ExtraPluginPorts = nil
		layout, err := runtime.ManagedContainerLayout(spec)
		require.NoError(t, err)
		assert.False(t, layout.PublishPluginPort)
		assert.False(t, layout.ForAgentSession)
		assert.Equal(t, socketDir, layout.PluginSocketDir)
		args, err := runtime.BuildRunArgs(layout)
		require.NoError(t, err)
		assert.NotContains(t, args, "127.0.0.1::19500")
		assert.Contains(t, args, socketDir+":/.nib/plugin:rw")
	})
	t.Run("pluginless", func(t *testing.T) {
		t.Parallel()
		spec := linuxPodmanManagedSpec(t, "")
		spec.PublishPluginPort = false
		spec.ExtraPluginPorts = nil
		layout, err := runtime.ManagedContainerLayout(spec)
		require.NoError(t, err)
		assert.False(t, layout.PublishPluginPort)
		assert.False(t, layout.ForAgentSession)
		assert.Empty(t, layout.PluginSocketDir)
		args, err := runtime.BuildRunArgs(layout)
		require.NoError(t, err)
		assert.NotContains(t, args, "127.0.0.1::19500")
		assert.NotContains(t, args, "/.nib/plugin")
	})
}

func TestManagedContainerTCPRequiredHostRejectsUDSOnlyRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		host string
		rt   string
	}{
		{name: "non-linux host", host: "darwin", rt: "docker"},
		{name: "isolated-kernel linux", host: "linux", rt: sandboxspec.KataRuntime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := runtime.ManagedContainerLayout(runtime.ManagedContainerSpec{
				Sandbox:          sandboxspec.SandboxConfig{Runtime: tc.rt, Image: "alpine:3.20", Network: "bridge"},
				HostOS:           tc.host,
				HostWorkspaceDir: t.TempDir(),
				PluginSocketDir:  t.TempDir(),
			})
			require.ErrorContains(t, err, "must publish the plugin port")
		})
	}
}

func TestManagedContainerGenericSystemMountsKeepOrderAndKeeperScript(t *testing.T) {
	t.Parallel()
	ro := runtime.BindMount{Source: t.TempDir(), Target: "/.sofa/ro", ReadOnly: true}
	rw := runtime.BindMount{Source: t.TempDir(), Target: "/.sofa/rw"}
	cfg := runtime.BindMount{Source: t.TempDir(), Target: "/opt/app/config", ReadOnly: true}
	cases := []struct {
		name   string
		mounts []runtime.BindMount
	}{
		{name: "lone read-only sofa path", mounts: []runtime.BindMount{ro}},
		{name: "rw config ro in order", mounts: []runtime.BindMount{rw, cfg, ro}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := runtime.ManagedContainerSpec{
				Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:3.20", Network: "none"},
				HostOS:           "linux",
				HostWorkspaceDir: t.TempDir(),
				ContainerRoot:    "/opt/nib",
				SystemMounts:     tc.mounts,
			}
			layout, err := runtime.ManagedContainerLayout(spec)
			require.NoError(t, err)
			assert.Equal(t, tc.mounts, layout.ExtraMounts)
			assert.Empty(t, layout.SofaRORootDir)
			assert.Empty(t, layout.SofaRWRootDir)
			assert.Equal(t, []string{"-c", runtime.NodeContainerBlockingScript}, layout.Args)

			args, err := runtime.BuildRunArgs(layout)
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(args), 2)
			assert.Equal(t, []string{"-c", runtime.NodeContainerBlockingScript}, args[len(args)-2:])
			volumes := managedContainerFlagValues(args, "-v")
			for index, mount := range tc.mounts {
				assert.Equal(t, mount.FlagValue(), volumes[index], "mount %d must keep input order", index)
			}

			descriptors, err := runtime.ManagedContainerMountDescriptors(spec, "")
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(descriptors), len(tc.mounts))
			for index, mount := range tc.mounts {
				assert.Equal(t, mount.Target, descriptors[index].Target)
				assert.Equal(t, mount.ReadOnly, descriptors[index].ReadOnly)
			}
		})
	}
}

func TestManagedContainerRoleMountDescriptorParity(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	spec := runtime.ManagedContainerSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "nerdctl", Image: "alpine:3.20", Network: "bridge"},
		HostOS:           "linux",
		ContainerName:    "qc-role-parity",
		HostWorkspaceDir: t.TempDir(),
		RoleMounts:       []runtime.BindMount{{Source: source, Target: " /opt/app/profile/ ", ReadOnly: true}},
	}
	layout, err := runtime.ManagedContainerLayout(spec)
	require.NoError(t, err)
	want := runtime.BindMount{Source: source, Target: "/opt/app/profile", ReadOnly: true}
	assert.Equal(t, []runtime.BindMount{want}, layout.RoleMounts)

	args, err := runtime.BuildRunArgs(layout)
	require.NoError(t, err)
	assert.Contains(t, managedContainerFlagValues(args, "-v"), want.FlagValue())

	descriptors, err := runtime.ManagedContainerMountDescriptors(spec, "")
	require.NoError(t, err)
	require.NotEmpty(t, descriptors)
	assert.Equal(t, want.Target, descriptors[0].Target)
	assert.Equal(t, want.Source, descriptors[0].Source)
	assert.Equal(t, want.ReadOnly, descriptors[0].ReadOnly)

	relative := spec
	relative.RoleMounts = []runtime.BindMount{{Source: source, Target: "opt/app/profile", ReadOnly: true}}
	_, err = runtime.ManagedContainerMountDescriptors(relative, "")
	require.ErrorContains(t, err, "absolute POSIX path")

	relativeLayout := layout
	relativeLayout.RoleMounts = relative.RoleMounts
	_, err = runtime.BuildRunArgs(relativeLayout)
	require.ErrorContains(t, err, "absolute POSIX path")
}
