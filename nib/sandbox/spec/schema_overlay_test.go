package spec

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIssue206OverlayMountValidationRejectsColonPaths(t *testing.T) {
	podmanSandbox := func(mounts ...MountSpec) SandboxConfig {
		return SandboxConfig{
			Runtime: PodmanRuntime,
			Image:   "alpine:3.20",
			Network: "bridge",
			Mounts:  mounts,
		}
	}

	for _, tc := range []struct {
		name  string
		mount MountSpec
	}{
		{
			name:  "colon in source",
			mount: MountSpec{Source: "/tmp/cache:v2", Target: "/cache", Overlay: true},
		},
		{
			name:  "colon in target",
			mount: MountSpec{Source: "/tmp/cache", Target: "/opt/cache:v2", Overlay: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := podmanSandbox(tc.mount).Validate()
			require.Error(t, err)
			require.Contains(t, strings.ToLower(err.Error()), "overlay")
			require.Contains(t, err.Error(), ":")
		})
	}

	// Ordinary read-only mounts keep accepting colon-bearing POSIX paths.
	require.NoError(t, podmanSandbox(MountSpec{Source: "/tmp/cache:v2", Target: "/cache", ReadOnly: true}).Validate())
	require.NoError(t, podmanSandbox(MountSpec{Source: "/tmp/cache", Target: "/opt/cache:v2", ReadOnly: true}).Validate())

	// A colon-free overlay remains valid.
	require.NoError(t, podmanSandbox(MountSpec{Source: "/tmp/cache", Target: "/opt/cache", Overlay: true}).Validate())
}
