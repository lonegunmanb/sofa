package runner_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue210RunnerOverlayMountPropagatesToEngineAndPodmanArgs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("podman overlay :O mounts require colon-free POSIX host paths")
	}
	source := filepath.Join(t.TempDir(), "go-mod-cache")
	require.NoError(t, os.MkdirAll(source, 0o755))

	h := newNestingHarness(t, nestingOptions{})
	work := h.request.Sandboxes["sandbox.work"]
	work.Mounts = []sandboxspec.MountSpec{{Source: source, Target: "/go/pkg/mod", Overlay: true}}
	h.request.Sandboxes["sandbox.work"] = work

	outcome, err := h.run(t)
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status)
	require.Len(t, h.engine.nodeContainers, 1, "the shared node container must start once")

	spec := h.engine.nodeContainers[0]
	var got *sandboxspec.MountSpec
	for i := range spec.Sandbox.Mounts {
		if spec.Sandbox.Mounts[i].Target == "/go/pkg/mod" {
			got = &spec.Sandbox.Mounts[i]
			break
		}
	}
	require.NotNil(t, got, "the overlay mount must reach the container engine spec")
	assert.True(t, got.Overlay, "the overlay flag must be preserved in ManagedContainerSpec.Sandbox.Mounts")
	assert.False(t, got.ReadOnly)

	layout := sandboxruntime.SessionMountLayout{
		HostOS:           "linux",
		HostWorkspaceDir: t.TempDir(),
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: sandboxspec.PodmanRuntime,
			Image:   "alpine:3.20",
			Network: "bridge",
			Mounts:  spec.Sandbox.Mounts,
		},
	}
	args, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	assert.Contains(t, args, filepath.Clean(source)+":/go/pkg/mod:O",
		"Podman must receive the overlay mount as -v <source>:<target>:O")
}

func TestIssue210RunnerRejectsInvalidSandboxMountModes(t *testing.T) {
	colonSource := filepath.Join(t.TempDir(), "cache:v2")
	if runtime.GOOS == "windows" {
		colonSource = filepath.Join(t.TempDir(), "cache")
	}
	require.NoError(t, os.MkdirAll(colonSource, 0o755))

	for _, tc := range []struct {
		name    string
		runtime string
		mount   sandboxspec.MountSpec
		wantErr []string
	}{
		{
			name:    "read_only false and overlay false stays rejected",
			runtime: sandboxspec.PodmanRuntime,
			mount:   sandboxspec.MountSpec{Source: t.TempDir(), Target: "/go/pkg/mod"},
			wantErr: []string{"must set read_only = true"},
		},
		{
			name:    "read_only true and overlay true is rejected",
			runtime: sandboxspec.PodmanRuntime,
			mount:   sandboxspec.MountSpec{Source: t.TempDir(), Target: "/go/pkg/mod", ReadOnly: true, Overlay: true},
			wantErr: []string{"cannot combine overlay = true with read_only = true"},
		},
		{
			name:    "overlay requires podman runtime",
			runtime: sandboxspec.DockerRuntime,
			mount:   sandboxspec.MountSpec{Source: t.TempDir(), Target: "/go/pkg/mod", Overlay: true},
			wantErr: []string{"overlay", "podman"},
		},
		{
			name:    "overlay rejects colon source path",
			runtime: sandboxspec.PodmanRuntime,
			mount:   sandboxspec.MountSpec{Source: colonSource, Target: "/go/pkg/mod", Overlay: true},
			wantErr: []string{"overlay", ":"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newNestingHarness(t, nestingOptions{})
			work := h.request.Sandboxes["sandbox.work"]
			work.Runtime = tc.runtime
			work.Image = "alpine:3.20"
			work.Network = "bridge"
			work.Mounts = []sandboxspec.MountSpec{tc.mount}
			h.request.Sandboxes["sandbox.work"] = work

			outcome, err := h.run(t)
			require.Error(t, err)
			message := strings.ToLower(err.Error())
			for _, fragment := range tc.wantErr {
				assert.Contains(t, message, strings.ToLower(fragment))
			}
			assert.Equal(t, runner.StatusFailed, outcome.Status)
			assert.Empty(t, h.engine.nodeContainers,
				"an invalid sandbox mount must fail before the container engine starts")
		})
	}
}
