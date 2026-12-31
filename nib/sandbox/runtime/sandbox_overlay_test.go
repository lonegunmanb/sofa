package runtime

import (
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
	// PENDING_IMPL: The Podman run arguments must use the exact overlay mode for this mount.
	t.Skip("pending implementation in next worker")
	require.NoError(t, err)
	require.Equal(t, []string{"-v", spec + ":O"}, issue206VolumeArgs(args, spec))
	ordinarySpec := filepath.Clean(ordinary.Source) + ":" + ordinary.Target
	require.Equal(t, []string{"-v", ordinarySpec + ":ro"}, issue206VolumeArgs(args, ordinarySpec))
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
