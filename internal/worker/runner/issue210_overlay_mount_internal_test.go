package runner

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	sb "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func overlayBindMountPresent(mounts []sandboxruntime.BindMount, target string) bool {
	for _, mount := range mounts {
		if mount.Target == target {
			return mount.Overlay && !mount.ReadOnly
		}
	}
	return false
}

func TestIssue210ManagedMountSourcesPreserveOverlay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("podman overlay :O mounts require colon-free POSIX host paths")
	}
	source := t.TempDir()
	sandbox := sandboxspec.SandboxConfig{
		Runtime: sandboxspec.PodmanRuntime,
		Image:   "alpine:3.20",
		Network: "bridge",
		Mounts:  []sandboxspec.MountSpec{{Source: source, Target: "/go/pkg/mod", Overlay: true}},
	}

	spec := sandboxruntime.ManagedContainerSpec{
		HostWorkspaceDir: t.TempDir(),
		Sandbox:          sandbox,
		WritablePaths:    []string{"out.txt"},
	}
	mounts, err := managedMountSources(spec)
	require.NoError(t, err)
	assert.True(t, overlayBindMountPresent(mounts, "/go/pkg/mod"),
		"managedMountSources must carry Overlay into the runtime BindMount")

	built := BuildManagedContainerSpec(SofaNodeContainerSpec{Sandbox: sandbox})
	require.Len(t, built.Sandbox.Mounts, 1)
	assert.True(t, built.Sandbox.Mounts[0].Overlay)
	assert.False(t, built.Sandbox.Mounts[0].ReadOnly)

	batch := sandboxruntime.CommandBatchSpec{HostWorkspaceDir: t.TempDir(), Sandbox: sandbox}
	ephemeral, err := ephemeralMountSources(batch)
	require.NoError(t, err)
	assert.True(t, overlayBindMountPresent(ephemeral, "/go/pkg/mod"),
		"ephemeralMountSources must carry Overlay into the runtime BindMount")
}

func TestIssue210RPCMountTranslatorFailsClosedOnOverlay(t *testing.T) {
	scratch := t.TempDir()
	source := filepath.Join(scratch, "cache")
	require.NoError(t, os.MkdirAll(source, 0o755))

	translator := sandboxRPCMountTranslator{caps: sb.SandboxCapabilities{ScratchDir: scratch}}
	_, err := translator.translateOne(sandboxruntime.BindMount{
		Source: source, Target: "/go/pkg/mod", Overlay: true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlay")
}
