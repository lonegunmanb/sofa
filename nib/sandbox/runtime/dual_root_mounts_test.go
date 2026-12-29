package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testWorkRole    = "work"
	testQCRole      = "qc"
	testExpert1Role = "expert1"
	testExpert2Role = "expert2"
)

func dualRootTestSandbox(runtimeName string) sandboxspec.SandboxConfig {
	return sandboxspec.SandboxConfig{
		Runtime: runtimeName,
		Image:   "golang:1.27",
		Network: "bridge",
	}
}

func extractVolumeFlags(t *testing.T, args []string) []string {
	t.Helper()
	var mounts []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-v" || args[i] == "--volume" {
			mounts = append(mounts, args[i+1])
		}
	}
	return mounts
}

func descriptorLauncherFlag(descriptor sandboxspec.MountDescriptor) string {
	if descriptor.Volume {
		return descriptor.VolumeName + ":" + descriptor.Target + ":rw"
	}
	return BindMount{Source: descriptor.Source, Target: descriptor.Target, ReadOnly: descriptor.ReadOnly}.FlagValue()
}

func findFileUnder(t *testing.T, root, name string) string {
	t.Helper()
	var found string
	require.NoError(t, filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && entry.Name() == name {
			found = path
		}
		return nil
	}))
	require.NotEmpty(t, found, "%s not found under %s", name, root)
	return found
}

func TestDeduplicateHarnessMountsDeterministicSlots(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dirA := filepath.Join(base, "cache-a")
	dirB := filepath.Join(base, "cache-b")
	dirC := filepath.Join(base, "cache-c")
	dirD := filepath.Join(base, "cache-d")
	for _, dir := range []string{dirA, dirB, dirC, dirD} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}

	allRoles := func(a, b, c, d string) []RoleHarnessInput {
		return []RoleHarnessInput{
			{Role: testWorkRole, HostDir: a},
			{Role: testQCRole, HostDir: b},
			{Role: testExpert1Role, HostDir: c},
			{Role: testExpert2Role, HostDir: d},
		}
	}

	t.Run("K=1 collapses all roles onto h0", func(t *testing.T) {
		mounts, byRole, err := DeduplicateHarnessMounts(allRoles(dirA, dirA, dirA, dirA))
		require.NoError(t, err)
		require.Equal(t, []BindMount{{Source: dirA, Target: "/.sofa/harness/h0", ReadOnly: true}}, mounts)
		assert.Equal(t, map[string]string{
			testWorkRole:    "/.sofa/harness/h0",
			testQCRole:      "/.sofa/harness/h0",
			testExpert1Role: "/.sofa/harness/h0",
			testExpert2Role: "/.sofa/harness/h0",
		}, byRole)
	})

	t.Run("K=2 preserves first-appearance order", func(t *testing.T) {
		mounts, byRole, err := DeduplicateHarnessMounts(allRoles(dirA, dirB, dirA, dirB))
		require.NoError(t, err)
		require.Equal(t, []BindMount{
			{Source: dirA, Target: "/.sofa/harness/h0", ReadOnly: true},
			{Source: dirB, Target: "/.sofa/harness/h1", ReadOnly: true},
		}, mounts)
		assert.Equal(t, "/.sofa/harness/h0", byRole[testWorkRole])
		assert.Equal(t, "/.sofa/harness/h1", byRole[testQCRole])
		assert.Equal(t, "/.sofa/harness/h0", byRole[testExpert1Role])
		assert.Equal(t, "/.sofa/harness/h1", byRole[testExpert2Role])
	})

	t.Run("K=3 and K=4 assign distinct slots", func(t *testing.T) {
		mounts3, byRole3, err := DeduplicateHarnessMounts(allRoles(dirA, dirB, dirA, dirC))
		require.NoError(t, err)
		require.Len(t, mounts3, 3)
		assert.Equal(t, "/.sofa/harness/h2", byRole3[testExpert2Role])

		mounts4, byRole4, err := DeduplicateHarnessMounts(allRoles(dirA, dirB, dirC, dirD))
		require.NoError(t, err)
		require.Len(t, mounts4, 4)
		for index, want := range []string{dirA, dirB, dirC, dirD} {
			assert.Equal(t, want, mounts4[index].Source)
			assert.Equal(t, ContainerHarnessSlotDir(index), mounts4[index].Target)
			assert.True(t, mounts4[index].ReadOnly)
		}
		assert.Equal(t, "/.sofa/harness/h3", byRole4[testExpert2Role])
	})

	t.Run("normalizes paths and skips empty host dirs", func(t *testing.T) {
		weirdA := dirA + string(filepath.Separator) + "." + string(filepath.Separator)
		weirdB := filepath.Join(dirA, "nested", "..")
		mounts, byRole, err := DeduplicateHarnessMounts(allRoles(weirdA, weirdB, "", ""))
		require.NoError(t, err)
		require.Equal(t, []BindMount{{Source: dirA, Target: "/.sofa/harness/h0", ReadOnly: true}}, mounts)
		assert.Equal(t, "/.sofa/harness/h0", byRole[testWorkRole])
		assert.Equal(t, "/.sofa/harness/h0", byRole[testQCRole])
		assert.NotContains(t, byRole, testExpert1Role)
		assert.NotContains(t, byRole, testExpert2Role)
	})

	t.Run("rejects non-empty host dir without role", func(t *testing.T) {
		_, _, err := DeduplicateHarnessMounts([]RoleHarnessInput{{HostDir: dirA}})
		require.ErrorContains(t, err, "role")
	})

	t.Run("deterministic across repeated calls", func(t *testing.T) {
		first, firstMap, err := DeduplicateHarnessMounts(allRoles(dirA, dirB, dirC, dirA))
		require.NoError(t, err)
		second, secondMap, err := DeduplicateHarnessMounts(allRoles(dirA, dirB, dirC, dirA))
		require.NoError(t, err)
		assert.Equal(t, first, second)
		assert.Equal(t, firstMap, secondMap)
	})
}

func TestDualRootHalfConfigurationFailsClosed(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	roRoot := t.TempDir()
	rwRoot := t.TempDir()
	cases := []struct {
		name string
		ro   string
		rw   string
	}{
		{name: "only read-only root", ro: roRoot},
		{name: "only writable root", rw: rwRoot},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			systemMounts := []BindMount{{Source: roRoot, Target: ContainerSofaRORoot, ReadOnly: true}}
			if tc.ro == "" {
				systemMounts = []BindMount{{Source: rwRoot, Target: ContainerSofaRWRoot, ReadOnly: false}}
			}
			spec := ManagedContainerSpec{
				Sandbox:          dualRootTestSandbox("docker"),
				HostOS:           "linux",
				ContainerName:    "nib-node-half-" + strings.ReplaceAll(tc.name, " ", "-"),
				HostWorkspaceDir: workspace,
				PluginSocketDir:  t.TempDir(),
				SystemMounts:     systemMounts,
				DualRootLayout:   true,
			}
			_, err := ManagedContainerLayout(spec)
			require.ErrorContains(t, err, "dual-root")

			_, err = ManagedContainerMountDescriptors(spec, "")
			require.ErrorContains(t, err, "dual-root")

			layout := SessionMountLayout{
				Sandbox:          dualRootTestSandbox("docker"),
				HostOS:           "linux",
				HostWorkspaceDir: workspace,
				SofaRORootDir:    tc.ro,
				SofaRWRootDir:    tc.rw,
			}
			_, err = BuildRunArgs(layout)
			require.ErrorContains(t, err, "dual-root")

			_, err = appendSystemMountArgs(nil, layout, layout.ContainerRoot)
			require.ErrorContains(t, err, "dual-root")

			_, err = appendSandboxAndSystemMountDescriptors(nil, layout)
			require.ErrorContains(t, err, "dual-root")
		})
	}
}

func TestDualRootBuildRunArgsMatchesMountDescriptors(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "src"), 0o700))
	roRoot := filepath.Join(root, "sofa-ro")
	rwRoot := filepath.Join(root, "sofa-rw")
	harnessA := filepath.Join(root, "plugins", "harness-a")
	harnessB := filepath.Join(root, "plugins", "harness-b")
	sandboxMountDir := filepath.Join(root, "sandbox-extra")
	for _, dir := range []string{roRoot, rwRoot, harnessA, harnessB, sandboxMountDir} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}

	harnessMounts, _, err := DeduplicateHarnessMounts([]RoleHarnessInput{
		{Role: testWorkRole, HostDir: harnessA},
		{Role: testQCRole, HostDir: harnessA},
		{Role: testExpert1Role, HostDir: harnessB},
		{Role: testExpert2Role, HostDir: harnessA},
	})
	require.NoError(t, err)
	spec := ManagedContainerSpec{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "docker",
			Image:   "golang:1.27",
			Network: "bridge",
			Mounts:  []sandboxspec.MountSpec{{Source: sandboxMountDir, Target: "/opt/sofa-extra", ReadOnly: true}},
		},
		HostOS:           "linux",
		ContainerName:    "nib-node-dual-consistency",
		HostWorkspaceDir: workspace,
		ContainerRoot:    "/.sofa",
		WritablePaths:    []string{"src/**"},
		PluginSocketDir:  filepath.Join(rwRoot, "plugin"),
		DualRootLayout:   true,
		SystemMounts: []BindMount{
			{Source: roRoot, Target: ContainerSofaRORoot, ReadOnly: true},
			{Source: rwRoot, Target: ContainerSofaRWRoot, ReadOnly: false},
		},
		RoleMounts: harnessMounts,
	}
	layout, err := ManagedContainerLayout(spec)
	require.NoError(t, err)

	assert.Equal(t, []string{"-c", NodeContainerDualRootBlockingScript}, layout.Args)
	assert.Contains(t, NodeContainerDualRootBlockingScript, "trap 'exit 0' TERM INT;")
	rendered := renderNodeContainerDualRootBlockingScript(layout.ContainerRoot, map[string]string{"reports": "rw/reports"})
	assert.Contains(t, rendered, "ln -sfn")
	assert.Contains(t, rendered, layout.ContainerRoot+"/${p%%:*}")
	assert.Empty(t, layout.BundleDir)
	assert.Empty(t, layout.ImportsDir)
	assert.Empty(t, layout.ArtifactsDir)
	assert.Empty(t, layout.ExtraMounts)
	assert.Empty(t, layout.PreviousEpochDir)
	assert.Empty(t, layout.PluginSocketDir)
	assert.Empty(t, layout.HarnessDir)
	assert.Empty(t, layout.SkillsDir)
	assert.Empty(t, layout.ToolsDir)
	assert.Empty(t, layout.SessionStoreDir)
	assert.Empty(t, layout.ToolIPCDir)
	assert.True(t, layout.isDualRoot())

	args, err := BuildRunArgs(layout)
	require.NoError(t, err)
	argMounts := extractVolumeFlags(t, args)

	descriptors, err := ManagedContainerMountDescriptors(spec, "")
	require.NoError(t, err)
	require.Len(t, argMounts, len(descriptors))
	for index, descriptor := range descriptors {
		assert.Equal(t, descriptorLauncherFlag(descriptor), argMounts[index], "mount %d mismatch", index)
	}

	require.NotEmpty(t, argMounts)
	assert.True(t, strings.HasSuffix(argMounts[len(argMounts)-1], ":/workspace/.git:ro"),
		"read-only .git guard must remain the last mount: %v", argMounts)
	assert.Contains(t, argMounts, filepath.Clean(roRoot)+":"+ContainerSofaRORoot+":ro")
	assert.Contains(t, argMounts, filepath.Clean(rwRoot)+":"+ContainerSofaRWRoot+":rw")
	assert.Contains(t, argMounts, filepath.Clean(harnessA)+":"+ContainerHarnessSlotDir(0)+":ro")
	assert.Contains(t, argMounts, filepath.Clean(harnessB)+":"+ContainerHarnessSlotDir(1)+":ro")
	for _, legacy := range []string{
		"/.sofa/bundle", "/.sofa/imports", "/.sofa/artifacts", "/.sofa/skills",
		"/.sofa/tools", "/.sofa/session-store", "/.sofa/plugin", "/.sofa/qc-repros",
		"/.sofa/prev_epoch", "/.sofa/harness/work", "/.sofa/harness/qc",
	} {
		for _, mount := range argMounts {
			assert.NotContains(t, mount, ":"+legacy+":", "legacy mount %s must not appear in dual-root mode", legacy)
		}
	}
}

func TestStageClientCertsPermissionsAndNoPrivateKeyLeakage(t *testing.T) {
	bundle, err := PrepareSidecarTLSBundle(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(bundle.OuterHostDir) })

	dest := filepath.Join(t.TempDir(), "sofa-ro", "engine-tls")
	require.NoError(t, bundle.StageClientCerts(dest))

	dirInfo, err := os.Stat(dest)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o711), dirInfo.Mode().Perm())

	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	assert.ElementsMatch(t, []string{sidecarTLSCAFile, sidecarTLSClientCert, sidecarTLSClientKey}, names)

	for _, name := range []string{sidecarTLSCAFile, sidecarTLSClientCert, sidecarTLSClientKey} {
		info, statErr := os.Stat(filepath.Join(dest, name))
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
		staged, readErr := os.ReadFile(filepath.Join(dest, name))
		require.NoError(t, readErr)
		source, srcErr := os.ReadFile(filepath.Join(bundle.ClientHostDir, name))
		require.NoError(t, srcErr)
		assert.Equal(t, source, staged)
	}

	serverKeyPath := findFileUnder(t, bundle.OuterHostDir, sidecarTLSServerKey)
	serverKey, err := os.ReadFile(serverKeyPath)
	require.NoError(t, err)
	require.NotEmpty(t, serverKey)
	probeKeyPath := findFileUnder(t, bundle.OuterHostDir, sidecarTLSProbeKey)
	probeKey, err := os.ReadFile(probeKeyPath)
	require.NoError(t, err)
	require.NotEmpty(t, probeKey)
	for _, name := range names {
		staged, readErr := os.ReadFile(filepath.Join(dest, name))
		require.NoError(t, readErr)
		assert.NotEqual(t, serverKey, staged, "server private key leaked into %s", name)
		assert.NotEqual(t, probeKey, staged, "probe private key leaked into %s", name)
	}
	for _, forbidden := range []string{sidecarTLSServerKey, sidecarTLSProbeKey, sidecarTLSServerCert, sidecarTLSProbeCert} {
		_, statErr := os.Stat(filepath.Join(dest, forbidden))
		assert.True(t, os.IsNotExist(statErr), "%s must not be staged", forbidden)
	}

	t.Run("nil bundle", func(t *testing.T) {
		var missing *SidecarTLSBundle
		require.ErrorContains(t, missing.StageClientCerts(dest), "not prepared")
	})
	t.Run("empty destination", func(t *testing.T) {
		require.ErrorContains(t, bundle.StageClientCerts("  "), "destination")
	})
	t.Run("empty client directory", func(t *testing.T) {
		require.ErrorContains(t, (&SidecarTLSBundle{}).StageClientCerts(dest), "client directory")
	})
	t.Run("rejects symlink escaping the client root", func(t *testing.T) {
		clientDir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "secret.pem")
		require.NoError(t, os.WriteFile(outside, []byte("secret"), 0o600))
		for _, name := range []string{sidecarTLSCAFile, sidecarTLSClientCert, sidecarTLSClientKey} {
			if linkErr := os.Symlink(outside, filepath.Join(clientDir, name)); linkErr != nil {
				t.Skipf("symlink creation unavailable: %v", linkErr)
			}
		}
		escape := &SidecarTLSBundle{ClientHostDir: clientDir}
		require.Error(t, escape.StageClientCerts(filepath.Join(t.TempDir(), "engine-tls")))
	})
}

func TestDualRootIsolatedNestingUsesROEngineTLSAndOmitsTLSMount(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	roRoot := filepath.Join(root, "sofa-ro")
	rwRoot := filepath.Join(root, "sofa-rw")
	harnessDir := filepath.Join(root, "harness")
	for _, dir := range []string{roRoot, rwRoot, harnessDir} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}

	harnessMounts, _, err := DeduplicateHarnessMounts([]RoleHarnessInput{
		{Role: testWorkRole, HostDir: harnessDir},
		{Role: testQCRole, HostDir: harnessDir},
	})
	require.NoError(t, err)
	spec := ManagedContainerSpec{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: sandboxspec.KataRuntime,
			Image:   "golang:1.27",
			Network: "bridge",
			ContainerNesting: &sandboxspec.ContainerNestingSpec{
				Runtime:        "docker",
				Image:          sandboxspec.DefaultNestedDockerImage,
				Privileged:     true,
				StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
			},
		},
		HostOS:            "linux",
		ContainerName:     "nib-node-dual-isolated",
		HostWorkspaceDir:  workspace,
		ContainerRoot:     "/.sofa",
		PublishPluginPort: true,
		DualRootLayout:    true,
		SystemMounts: []BindMount{
			{Source: roRoot, Target: ContainerSofaRORoot, ReadOnly: true},
			{Source: rwRoot, Target: ContainerSofaRWRoot, ReadOnly: false},
		},
		RoleMounts: harnessMounts,
	}
	layout, err := ManagedContainerLayout(spec)
	require.NoError(t, err)

	_, tmpVol := nestingVolumeNamesFor(spec.Brand.WithDefaults(), spec.ContainerName)
	iso := &isolatedNestingAttach{
		networkName:      nestingNetworkNameFor(spec.Brand.WithDefaults(), spec.ContainerName),
		tmpVol:           tmpVol,
		sidecarIP:        "172.18.0.9",
		tlsClientInNibRO: true,
	}
	args, err := buildRunArgsWithNesting(layout, "", iso)
	require.NoError(t, err)
	assert.Contains(t, args, "DOCKER_CERT_PATH="+ContainerROEngineTLSDir)
	legacyTLSClientDir := NestingTLSClientDir(layout.ContainerRoot)
	for _, arg := range args {
		assert.NotContains(t, arg, legacyTLSClientDir,
			"dual-root isolated attach must not mount the legacy TLS directory")
	}

	// Legacy isolated attach still fails closed when the client host directory is missing.
	_, err = buildRunArgsWithNesting(layout, "", &isolatedNestingAttach{
		networkName: nestingNetworkNameFor(spec.Brand.WithDefaults(), spec.ContainerName),
		tmpVol:      tmpVol,
		sidecarIP:   "172.18.0.9",
	})
	require.ErrorContains(t, err, "sidecar TLS client directory")

	descriptors, err := ManagedContainerMountDescriptors(spec, "")
	require.NoError(t, err)
	for _, descriptor := range descriptors {
		assert.NotEqual(t, legacyTLSClientDir, descriptor.Target,
			"dual-root isolated descriptors must omit the legacy TLS mount")
	}
	var tmpVolumeFound bool
	for _, descriptor := range descriptors {
		if descriptor.Target == "/tmp" && descriptor.Volume {
			tmpVolumeFound = true
			assert.Equal(t, tmpVol, descriptor.VolumeName)
		}
	}
	assert.True(t, tmpVolumeFound, "expected the shared /tmp named volume descriptor")

	argMounts := extractVolumeFlags(t, args)
	require.Len(t, argMounts, len(descriptors))
	for index, descriptor := range descriptors {
		assert.Equal(t, descriptorLauncherFlag(descriptor), argMounts[index], "mount %d mismatch", index)
	}
}
