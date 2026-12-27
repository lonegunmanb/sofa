package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeLegacyContainerSystemPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"legacy bundle root", "/.sofa/bundle", "/.sofa/ro/bundle"},
		{"legacy bundle child", "/.sofa/bundle/check.sh", "/.sofa/ro/bundle/check.sh"},
		{"legacy imports root", "/.sofa/imports", "/.sofa/ro/imports"},
		{"legacy imports child", "/.sofa/imports/shared/review", "/.sofa/ro/imports/shared/review"},
		{"legacy artifacts root", "/.sofa/artifacts", "/.sofa/rw/artifacts"},
		{"legacy artifacts child", "/.sofa/artifacts/report.md", "/.sofa/rw/artifacts/report.md"},
		{"canonical bundle unchanged", "/.sofa/ro/bundle/check.sh", "/.sofa/ro/bundle/check.sh"},
		{"canonical artifacts unchanged", "/.sofa/rw/artifacts/report.md", "/.sofa/rw/artifacts/report.md"},
		{"lookalike bundle prefix unchanged", "/.sofa/bundle-evil/check.sh", "/.sofa/bundle-evil/check.sh"},
		{"lookalike imports prefix unchanged", "/.sofa/imports-evil/x", "/.sofa/imports-evil/x"},
		{"traversal unchanged", "/.sofa/bundle/../imports/x", "/.sofa/bundle/../imports/x"},
		{"relative unchanged", "config/check.sh", "config/check.sh"},
		{"backslash unchanged", `/.sofa\bundle\check.sh`, `/.sofa\bundle\check.sh`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, NormalizeLegacyContainerSystemPath(tc.in))
		})
	}
}

func TestRelocateContainerCommandArgsWithFlatBundleTargetNormalizesLegacySystemPaths(t *testing.T) {
	t.Parallel()
	bundle := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "check.sh"), []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(bundle, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "config", "tool.sh"), []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "config", "settings.txt"), []byte("settings\n"), 0o600))
	ws := t.TempDir()

	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"legacy bundle argv", []string{"sh", "/.sofa/bundle/check.sh"}, []string{"sh", "/.sofa/bundle/check.sh"}},
		{"legacy bundle missing child unchanged", []string{"grep", "-Fx", "/.sofa/bundle/missing.sh", "doc.txt"}, []string{"grep", "-Fx", "/.sofa/bundle/missing.sh", "doc.txt"}},
		{"legacy unbacked imports unchanged", []string{"sh", "/.sofa/imports/in/run.sh"}, []string{"sh", "/.sofa/imports/in/run.sh"}},
		{"legacy unbacked artifacts unchanged", []string{"cat", "/.sofa/artifacts/report.md"}, []string{"cat", "/.sofa/artifacts/report.md"}},
		{"legacy copy contents suffix preserved", []string{"cp", "-R", "/.sofa/bundle/config/.", "generated"}, []string{"cp", "-R", "/.sofa/bundle/config/.", "generated"}},
		{"lookalike prefix unchanged", []string{"sh", "/.sofa/bundle-evil/check.sh"}, []string{"sh", "/.sofa/bundle-evil/check.sh"}},
		{"relative bundle arg relocated", []string{"sh", "config/tool.sh"}, []string{"sh", "/.sofa/bundle/config/tool.sh"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, RelocateContainerCommandArgsWithTargets(
				tc.in,
				ContainerCommandDirs{BundleDir: bundle},
				ContainerCommandTargets{BundleRoot: "/.sofa/bundle"},
				ws,
			))
		})
	}
}

func TestRelocateContainerCommandArgsUsesRuntimeBacking(t *testing.T) {
	t.Parallel()
	bundle := t.TempDir()
	imports := t.TempDir()
	artifacts := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "check.sh"), []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(imports, "in"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(imports, "in", "run.sh"), []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(artifacts, "report.md"), []byte("report\n"), 0o600))
	ws := t.TempDir()
	dirs := ContainerCommandDirs{BundleDir: bundle, ImportsDir: imports, ArtifactsDir: artifacts}

	got := RelocateContainerCommandArgs([]string{
		"sh", "/.sofa/bundle/check.sh",
		"/.sofa/imports/in/run.sh",
		"/.sofa/imports/in/.",
		"/.sofa/artifacts/report.md",
		"/.sofa/imports/in/missing.sh",
		"/.sofa/bundle-evil/x",
	}, dirs, ws)
	assert.Equal(t, []string{
		"sh", "/.sofa/ro/bundle/check.sh",
		"/.sofa/ro/imports/in/run.sh",
		"/.sofa/ro/imports/in/.",
		"/.sofa/rw/artifacts/report.md",
		"/.sofa/imports/in/missing.sh",
		"/.sofa/bundle-evil/x",
	}, got)

	unchanged := RelocateContainerCommandArgs(
		[]string{"sh", "/.sofa/bundle/check.sh", "/.sofa/imports/in/run.sh"},
		ContainerCommandDirs{},
		ws,
	)
	assert.Equal(t, []string{"sh", "/.sofa/bundle/check.sh", "/.sofa/imports/in/run.sh"}, unchanged)
}

func TestRelocateBundleCommandArgsCompatibilityEntryPoints(t *testing.T) {
	t.Parallel()
	bundle, ws := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "check.sh"), []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(bundle, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "config", "tool.sh"), []byte("#!/bin/sh\n"), 0o755))
	args := []string{
		"sh", "/.sofa/bundle/check.sh", "/.sofa/ro/bundle/config/tool.sh",
		"config/tool.sh", "/.sofa/bundle/missing.sh",
	}

	assert.Equal(t, []string{
		"sh", "/.sofa/bundle/check.sh", "/.sofa/bundle/config/tool.sh",
		"/.sofa/bundle/config/tool.sh", "/.sofa/bundle/missing.sh",
	}, RelocateBundleCommandArgs(args, bundle, ws))
	assert.Equal(t, []string{
		"sh", "/.nib/bundle/check.sh", "/.nib/bundle/config/tool.sh",
		"/.nib/bundle/config/tool.sh", "/.sofa/bundle/missing.sh",
	}, RelocateBundleCommandArgsWithRoot(args, bundle, ws, ""))
	assert.Equal(t, []string{
		"sh", "/opt/team:v2/bundle/check.sh", "/opt/team:v2/bundle/config/tool.sh",
		"/opt/team:v2/bundle/config/tool.sh", "/.sofa/bundle/missing.sh",
	}, RelocateBundleCommandArgsWithRoot(args, bundle, ws, "/opt/team:v2/bundle"))

	require.NoError(t, os.MkdirAll(filepath.Join(ws, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "config", "tool.sh"), []byte("workspace\n"), 0o644))
	assert.Equal(t, []string{"sh", "config/tool.sh"}, RelocateBundleCommandArgs([]string{"sh", "config/tool.sh"}, bundle, ws))
}

func TestRelocateContainerCommandArgsForHostNormalizesLegacyBundlePath(t *testing.T) {
	t.Parallel()
	bundle := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(bundle, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "config", "tool.sh"), []byte("#!/bin/sh\n"), 0o755))
	ws := t.TempDir()
	got := RelocateContainerCommandArgsForHost([]string{"sh", "/.sofa/bundle/config/tool.sh"}, ContainerCommandDirs{BundleDir: bundle}, ws)
	assert.Equal(t, []string{"sh", filepath.Join(bundle, "config", "tool.sh")}, got)

	missing := RelocateContainerCommandArgsForHost([]string{"grep", "-Fx", "/.sofa/bundle/missing.sh", "doc.txt"}, ContainerCommandDirs{BundleDir: bundle}, ws)
	assert.Equal(t, []string{"grep", "-Fx", "/.sofa/bundle/missing.sh", "doc.txt"}, missing)

	copyContents := RelocateContainerCommandArgsForHost([]string{"cp", "-R", "/.sofa/bundle/config/.", "generated"}, ContainerCommandDirs{BundleDir: bundle}, ws)
	assert.Equal(t, []string{"cp", "-R", filepath.Clean(bundle) + filepath.FromSlash("/config/."), "generated"}, copyContents)

	canonical := RelocateContainerCommandArgsForHost([]string{"sh", "/.sofa/ro/bundle/config/tool.sh"}, ContainerCommandDirs{BundleDir: bundle}, ws)
	assert.Equal(t, []string{"sh", filepath.Join(bundle, "config", "tool.sh")}, canonical)
}

func TestPreparePodmanGatekeeperLegacyBundleArgv(t *testing.T) {
	t.Parallel()
	bundle := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "check.sh"), []byte("exit 0\n"), 0o600))
	engine := &PodmanEngine{}
	_, _, cmd, _, _, layout, err := engine.preparePodmanGatekeeper(GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		HostOS:           "linux",
		HostWorkspaceDir: t.TempDir(),
		BundleDir:        bundle,
	}, corespec.GatekeeperConfig{Name: "smoke", Timeout: "10s", Command: []string{"sh", "/.sofa/bundle/check.sh"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"sh", "/.sofa/bundle/check.sh"}, cmd)

	args, err := BuildRunArgs(layout)
	require.NoError(t, err)
	mounts := extractVolumeFlags(t, args)
	assert.Contains(t, mounts, bundle+":/.sofa/bundle:ro")
	assert.False(t, slices.ContainsFunc(mounts, func(m string) bool {
		return strings.Contains(m, "sofa-rw") || strings.Contains(m, "/.sofa/rw:")
	}), "one-shot gatekeeper must not mount the whole sofa-rw root: %v", mounts)
}

func TestGatekeeperRelocationKeepsUnbackedLegacyLiteral(t *testing.T) {
	t.Parallel()
	grepPath, err := exec.LookPath("grep")
	if err != nil {
		t.Skip("grep is required for this regression test")
	}
	bundle, ws := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, "documented-paths.txt"), []byte("/.sofa/bundle/check.sh\n"), 0o600))
	engine := &PodmanEngine{}
	original := []string{"grep", "-Fx", "/.sofa/bundle/check.sh", "documented-paths.txt"}
	_, _, argv, _, _, _, err := engine.preparePodmanGatekeeper(GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		HostOS:           "linux",
		HostWorkspaceDir: ws,
		BundleDir:        bundle,
	}, corespec.GatekeeperConfig{Name: "check-legacy-documentation", Timeout: "10s", Command: original})
	require.NoError(t, err)
	assert.Equal(t, original, argv)

	cmd := exec.Command(grepPath, argv[1:]...)
	cmd.Dir = ws
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "prepared argv %q changed the literal search pattern: %s", argv, out)

	bundleWithScript := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bundleWithScript, "check.sh"), []byte("exit 0\n"), 0o755))
	_, _, mapped, _, _, _, err := engine.preparePodmanGatekeeper(GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		HostOS:           "linux",
		HostWorkspaceDir: ws,
		BundleDir:        bundleWithScript,
	}, corespec.GatekeeperConfig{Name: "mounted-script", Timeout: "10s", Command: []string{"sh", "/.sofa/bundle/check.sh"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"sh", "/.sofa/bundle/check.sh"}, mapped)
}

func TestGatekeeperRelocationPreservesBundleCopyContentsSuffix(t *testing.T) {
	t.Parallel()
	cpPath, err := exec.LookPath("cp")
	if err != nil {
		t.Skip("cp is required for this regression test")
	}
	bundle, ws := t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(bundle, "config"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "config", "settings.txt"), []byte("settings\n"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(ws, "generated"), 0o700))
	engine := &PodmanEngine{}
	_, _, argv, _, _, _, err := engine.preparePodmanGatekeeper(GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
		HostOS:           "linux",
		HostWorkspaceDir: ws,
		BundleDir:        bundle,
	}, corespec.GatekeeperConfig{Name: "stage-config-fixtures", Timeout: "10s", Command: []string{"cp", "-R", "/.sofa/bundle/config/.", "generated"}})
	require.NoError(t, err)
	require.Len(t, argv, 4)
	assert.True(t, strings.HasSuffix(argv[2], "/config/."), "prepared argv must preserve cp directory-contents suffix: %q", argv[2])

	source := argv[2]
	for _, root := range []string{ContainerROBundleDir, "/.sofa/bundle"} {
		if strings.HasPrefix(source, root+"/") {
			source = bundle + string(filepath.Separator) + filepath.FromSlash(strings.TrimPrefix(source, root+"/"))
			break
		}
	}
	cmd := exec.Command(cpPath, argv[1], source, argv[3])
	cmd.Dir = ws
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "cp failed: %s", out)
	_, err = os.Stat(filepath.Join(ws, "generated", "settings.txt"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(ws, "generated", "config", "settings.txt"))
	assert.True(t, os.IsNotExist(err), "cp must not nest config/ inside generated/: %v", err)
}
