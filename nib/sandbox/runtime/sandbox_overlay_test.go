package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/require"
)

func TestIssue206PodmanSandboxMountOverlayArgs(t *testing.T) {
	source := t.TempDir()
	const target = "/go/pkg/mod"
	mount := sandboxspec.MountSpec{Source: source, Target: target, ReadOnly: true}
	layout := SessionMountLayout{
		HostOS: "linux", HostWorkspaceDir: t.TempDir(),
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: sandboxspec.PodmanRuntime, Image: "alpine:3.20", Network: "bridge",
			Mounts: []sandboxspec.MountSpec{mount},
		},
	}
	spec := filepath.Clean(source) + ":" + target
	args, err := BuildRunArgs(layout)
	require.NoError(t, err)
	require.Equal(t, []string{"-v", spec + ":ro"}, issue206VolumeArgs(args, spec))

	// Keep an ordinary read-only sibling mount to detect global mode changes.
	ordinary := sandboxspec.MountSpec{Source: t.TempDir(), Target: "/opt/toolchain", ReadOnly: true}
	layout.Sandbox.Mounts = []sandboxspec.MountSpec{
		{Source: source, Target: target, Overlay: true}, ordinary,
	}
	args, err = BuildRunArgs(layout)
	t.Logf("overlay mount argv: %v; build error: %v", issue206VolumeArgs(args, spec), err)
	require.NoError(t, err)
	require.Equal(t, []string{"-v", spec + ":O"}, issue206VolumeArgs(args, spec))
	ordinarySpec := filepath.Clean(ordinary.Source) + ":" + ordinary.Target
	require.Equal(t, []string{"-v", ordinarySpec + ":ro"}, issue206VolumeArgs(args, ordinarySpec))
}

func TestIssue206PodmanOverlayColonPathsFailExplicitly(t *testing.T) {
	workspace := t.TempDir()
	colonSource := filepath.Join(t.TempDir(), "cache:v2")
	require.NoError(t, os.MkdirAll(colonSource, 0o755))
	plainSource := t.TempDir()

	podmanLayout := func(mount sandboxspec.MountSpec) SessionMountLayout {
		return SessionMountLayout{
			HostOS: "linux", HostWorkspaceDir: workspace,
			Sandbox: sandboxspec.SandboxConfig{
				Runtime: sandboxspec.PodmanRuntime, Image: "alpine:3.20", Network: "bridge",
				Mounts: []sandboxspec.MountSpec{mount},
			},
		}
	}

	for _, tc := range []struct {
		name  string
		mount sandboxspec.MountSpec
	}{
		{
			name:  "colon in overlay source",
			mount: sandboxspec.MountSpec{Source: colonSource, Target: "/cache", Overlay: true},
		},
		{
			name:  "colon in overlay target",
			mount: sandboxspec.MountSpec{Source: plainSource, Target: "/opt/cache:v2", Overlay: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := BuildRunArgs(podmanLayout(tc.mount))
			require.Error(t, err)
			require.Contains(t, strings.ToLower(err.Error()), "overlay")
			require.Contains(t, err.Error(), ":")
			require.Nil(t, args)
		})
	}

	// Ordinary structured bind flags remain intact for colon-bearing paths.
	for _, tc := range []struct {
		name  string
		mount sandboxspec.MountSpec
	}{
		{
			name:  "ordinary read-only colon source",
			mount: sandboxspec.MountSpec{Source: colonSource, Target: "/cache", ReadOnly: true},
		},
		{
			name:  "ordinary read-only colon target",
			mount: sandboxspec.MountSpec{Source: plainSource, Target: "/opt/cache:v2", ReadOnly: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := BuildRunArgs(podmanLayout(tc.mount))
			require.NoError(t, err)
			require.NotEmpty(t, issue206StructuredBindArgs(args, filepath.Clean(tc.mount.Source), tc.mount.Target))
		})
	}

	// A colon-free overlay still renders exactly -v src:dst:O.
	overlaySource := t.TempDir()
	args, err := BuildRunArgs(podmanLayout(sandboxspec.MountSpec{
		Source: overlaySource, Target: "/opt/toolchain", Overlay: true,
	}))
	require.NoError(t, err)
	spec := filepath.Clean(overlaySource) + ":/opt/toolchain"
	require.Equal(t, []string{"-v", spec + ":O"}, issue206VolumeArgs(args, spec))
}

func issue206StructuredBindArgs(args []string, source, target string) []string {
	want := "type=bind,source=" + source + ",target=" + target + ",readonly"
	var matches []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--mount" && args[i+1] == want {
			matches = append(matches, args[i], args[i+1])
		}
	}
	return matches
}

func issue206VolumeArgs(args []string, sourceTarget string) []string {
	var matches []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-v" || args[i] == "--volume" {
			value := args[i+1]
			if value == sourceTarget || strings.HasPrefix(value, sourceTarget+":") {
				matches = append(matches, args[i], value)
			}
		}
	}
	return matches
}
