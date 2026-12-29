package runtime

import (
	"os"
	"path/filepath"
	"slices"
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
	require.NoError(t, err)
	_, tmpVol := nestingVolumeNamesFor(brand.DefaultNib(), spec.ContainerName)
	args, err := buildRunArgsWithNesting(layout, "", &isolatedNestingAttach{
		networkName: nestingNetworkNameFor(brand.DefaultNib(), spec.ContainerName), tmpVol: tmpVol,
		sidecarIP: "172.18.0.9", tlsClientInNibRO: true,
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
			requireGenericGeneratedName(t, "nib-", name)
		})
	}
}

func TestStage301cNestingResourceAndLogPrefixes(t *testing.T) {
	t.Parallel()
	const main = "nib-node-example"
	sock, tmp := nestingVolumeNamesFor(brand.DefaultNib(), main)
	for _, tc := range []struct{ label, value, suffix string }{
		{"sidecar", nestingSidecarNameFor(brand.DefaultNib(), main), "-sc-"},
		{"network", nestingNetworkNameFor(brand.DefaultNib(), main), "-net-"},
		{"socket volume", sock, "-sock-"},
		{"temp volume", tmp, "-tmp-"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			require.Contains(t, tc.value, tc.suffix)
			assert.True(t, strings.HasPrefix(tc.value, "nib"+tc.suffix), "resource name = %q", tc.value)
		})
	}
	t.Run("log prefix", func(t *testing.T) {
		script := buildIsolatedSidecarScriptFor(brand.DefaultNib(), true, false, 300)
		require.Contains(t, script, "timed out waiting for sidecar mTLS bundle")
		require.Contains(t, script, "warning: failed to loop-mount")
		assert.Contains(t, script, `echo "nib: timed out waiting`)
		assert.Contains(t, script, `echo "nib: warning: failed to loop-mount`)
	})
}

func TestStage301cBrandControlledNestingResourceLifecycle(t *testing.T) {
	t.Parallel()
	brandCases := []struct {
		name    string
		cfg     brand.Config
		appName string
	}{
		{"default nib", brand.Config{}, "nib"},
		{"explicit sofa", brand.DefaultSofa(), "sofa"},
		{"custom app name", brand.Config{AppName: "acme"}, "acme"},
	}
	for _, brandCase := range brandCases {
		for _, isolated := range []bool{false, true} {
			name := brandCase.name + "/shared-namespace"
			runtimeName := sandboxspec.PodmanRuntime
			if isolated {
				name = brandCase.name + "/isolated-kernel"
				runtimeName = sandboxspec.KataRuntime
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				stage301cCheckBrandResourceLifecycle(t, brandCase.cfg, brandCase.appName, runtimeName, isolated, "")
			})
		}
	}
	t.Run("explicit main name kept", func(t *testing.T) {
		t.Parallel()
		stage301cCheckBrandResourceLifecycle(t, brand.DefaultSofa(), "sofa", sandboxspec.PodmanRuntime, false, "explicit-node")
	})
}

func stage301cCheckBrandResourceLifecycle(t *testing.T, cfg brand.Config, appName, runtimeName string, isolated bool, requestedName string) {
	t.Helper()
	workspace := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0o700))
	spy := &genericCLISpy{reply: func(call genericCLICall) (string, error) {
		if len(call.args) > 0 && call.args[0] == "inspect" {
			return "172.18.0.9\n", nil
		}
		return "", nil
	}}
	engine := NewPodmanEngine(PodmanEngineOptions{Runner: spy, Brand: cfg, TLSTempRoot: t.TempDir()})
	sandbox := dualRootTestSandbox(runtimeName)
	sandbox.ContainerNesting = &sandboxspec.ContainerNestingSpec{
		Runtime: "docker", Image: sandboxspec.DefaultNestedDockerImage,
		Privileged: true, StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
	}
	layout := SessionMountLayout{
		Sandbox: sandbox, HostOS: "linux", HostWorkspaceDir: workspace,
		ContainerName: requestedName,
	}
	if isolated {
		layout.NestingStorageVolume = "shared-images"
	}
	mainName, err := engine.StartDetached(t.Context(), layout)
	require.NoError(t, err)
	if requestedName != "" {
		require.Equal(t, requestedName, mainName)
	} else {
		require.True(t, strings.HasPrefix(mainName, appName+"-"), "main name %q must use brand prefix %q", mainName, appName)
	}
	suffix := nestingSuffix(mainName)
	sidecarName := appName + "-sc-" + suffix
	tmpVol := appName + "-tmp-" + suffix
	sockVol := appName + "-sock-" + suffix
	networkName := appName + "-net-" + suffix

	var sawSockCreate, sawTmpCreate, sawNetworkCreate, sawSidecarRun, sawMainRun, sawSidecarScript, sawMainNetwork bool
	for _, call := range spy.calls {
		if len(call.args) == 0 {
			continue
		}
		switch call.args[0] {
		case "volume":
			if len(call.args) >= 3 && call.args[1] == "create" {
				sawSockCreate = sawSockCreate || call.args[2] == sockVol
				sawTmpCreate = sawTmpCreate || call.args[2] == tmpVol
			}
		case "network":
			if len(call.args) >= 3 && call.args[1] == "create" && call.args[2] == networkName {
				sawNetworkCreate = true
			}
		case "run":
			names := genericFlagValues(call.args, "--name")
			if len(names) != 1 {
				continue
			}
			switch names[0] {
			case sidecarName:
				sawSidecarRun = true
				if isolated {
					joined := strings.Join(call.args, " ")
					sawSidecarScript = strings.Contains(joined, appName+": timed out waiting for sidecar mTLS bundle") &&
						strings.Contains(joined, appName+": warning: failed to loop-mount")
				}
			case mainName:
				sawMainRun = true
				if isolated {
					sawMainNetwork = slices.Contains(call.args, "--network") && slices.Contains(call.args, networkName)
				} else {
					sawMainNetwork = slices.Contains(call.args, "--network=container:"+sidecarName)
				}
			}
		}
	}
	require.True(t, sawSidecarRun, "sidecar run missing for %q", sidecarName)
	require.True(t, sawMainRun, "main run missing for %q", mainName)
	require.True(t, sawTmpCreate, "tmp volume %q was not created", tmpVol)
	if isolated {
		require.True(t, sawNetworkCreate, "network %q was not created", networkName)
		require.True(t, sawSidecarScript, "isolated sidecar diagnostics must use %q prefix", appName)
		require.False(t, sawSockCreate)
	} else {
		require.True(t, sawSockCreate, "socket volume %q was not created", sockVol)
	}
	require.True(t, sawMainNetwork, "main container network binding mismatch")

	spy.calls = nil
	require.NoError(t, engine.RemoveContainer(t.Context(), mainName))
	var removedMain, removedSidecar, removedTmpVol, removedSockVol, removedNetwork, removedSharedImages bool
	for _, call := range spy.calls {
		if len(call.args) == 0 {
			continue
		}
		switch call.args[0] {
		case "rm":
			removedMain = removedMain || slices.Contains(call.args, mainName)
			removedSidecar = removedSidecar || slices.Contains(call.args, sidecarName)
		case "volume":
			if len(call.args) >= 3 && call.args[1] == "rm" {
				removedTmpVol = removedTmpVol || slices.Contains(call.args, tmpVol)
				removedSockVol = removedSockVol || slices.Contains(call.args, sockVol)
				removedSharedImages = removedSharedImages || slices.Contains(call.args, "shared-images")
			}
		case "network":
			if len(call.args) >= 3 && call.args[1] == "rm" && slices.Contains(call.args, networkName) {
				removedNetwork = true
			}
		}
	}
	require.True(t, removedMain, "teardown must remove main container %q", mainName)
	require.True(t, removedSidecar, "teardown must remove sidecar container %q", sidecarName)
	require.True(t, removedTmpVol, "teardown must remove tmp volume %q", tmpVol)
	if isolated {
		require.True(t, removedNetwork, "teardown must remove network %q", networkName)
		require.False(t, removedSharedImages, "teardown must not remove external image-store volume")
	} else {
		require.True(t, removedSockVol, "teardown must remove socket volume %q", sockVol)
	}
}
