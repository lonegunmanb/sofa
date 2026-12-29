package runtime

import (
	"path/filepath"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/require"
)

func TestStage301aManagedLayoutPreservesSofaQCReprosMount(t *testing.T) {
	root := t.TempDir()
	spec := ManagedContainerSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3.20", Network: "bridge"},
		HostOS:           "linux",
		ContainerName:    "stage301a-qc",
		HostWorkspaceDir: filepath.Join(root, "workspace"),
		SystemMounts:     []BindMount{{Source: filepath.Join(root, "qc-repros"), Target: "/.sofa/qc-repros"}},
		RoleMounts: []BindMount{
			{Source: filepath.Join(root, "work"), Target: "/.sofa/harness/work", ReadOnly: true},
			{Source: filepath.Join(root, "qc"), Target: "/.sofa/harness/qc", ReadOnly: true},
		},
	}
	layout, err := ManagedContainerLayout(spec)
	require.NoError(t, err)
	require.Contains(t, layout.ExtraMounts, BindMount{Source: filepath.Join(root, "qc-repros"), Target: "/.sofa/qc-repros"})
	require.Contains(t, layout.RoleMounts, BindMount{Source: filepath.Join(root, "qc"), Target: "/.sofa/harness/qc", ReadOnly: true})
}

func TestStage301aExtraSymlinksReachDualRootLaunch(t *testing.T) {
	root := t.TempDir()
	spec := ManagedContainerSpec{
		Sandbox: sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3.20", Network: "bridge"},
		HostOS:  "linux", ContainerName: "stage301a-reports", HostWorkspaceDir: root,
		ContainerRoot: "/.sofa", DualRootLayout: true,
		SystemMounts: []BindMount{
			{Source: filepath.Join(root, "ro"), Target: "/.sofa/ro", ReadOnly: true},
			{Source: filepath.Join(root, "rw"), Target: "/.sofa/rw"},
		},
	}
	bare := stage301aStartupScript(t, spec)
	require.NotContains(t, bare, "reports", "omitting ExtraSymlinks must omit the custom alias")
	require.NotContains(t, bare, "qc-repros")
	spec.ExtraSymlinks = map[string]string{"reports": "rw/reports"}
	configured := stage301aStartupScript(t, spec)
	_, loop, ok := strings.Cut(configured, "for p in ")
	require.True(t, ok, "expected compatibility links in the startup loop")
	pairs, _, ok := strings.Cut(loop, "; do")
	require.True(t, ok)
	require.Contains(t, strings.Fields(pairs), "reports:rw/reports")
	require.Contains(t, configured, `dst="/.sofa/${p%%:*}"; src="${p#*:}"`)
	require.Contains(t, configured, `ln -sfn "$src" "$dst"`)
	require.NotContains(t, configured, "qc-repros")
}

func stage301aStartupScript(t *testing.T, spec ManagedContainerSpec) string {
	t.Helper()
	layout, err := ManagedContainerLayout(spec)
	require.NoError(t, err)
	require.Equal(t, spec.SystemMounts[0].Source, layout.SofaRORootDir)
	require.Equal(t, spec.SystemMounts[1].Source, layout.SofaRWRootDir)
	argv, err := BuildRunArgs(layout)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(argv), 3)
	require.Equal(t, []string{spec.Sandbox.Image, "-c"}, argv[len(argv)-3:len(argv)-1])
	return argv[len(argv)-1]
}
