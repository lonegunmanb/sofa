package runtime_test

import (
	"context"
	"io"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/stretchr/testify/require"
)

// volumeRecorder records `volume create` and `volume rm` invocations so a test can prove which
// sub-engine handled them.
type volumeRecorder struct {
	mu       sync.Mutex
	commands [][]string
}

func (r *volumeRecorder) Run(_ context.Context, _ string, args []string, _ io.Reader) (string, string, int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commands = append(r.commands, append([]string(nil), args...))
	return "", "", 0, nil
}

func (r *volumeRecorder) volumeCommands() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, 0, len(r.commands))
	for _, args := range r.commands {
		if len(args) >= 2 && args[0] == "volume" {
			out = append(out, args)
		}
	}
	return out
}

// TestDispatchEngineImplementsVolumeManager pins the production CLI wiring: the engine injected by
// internal/cli/worker_cmd.go and internal/cli/server_cmd.go is a *DispatchEngine, so it must satisfy
// VolumeManager for container_nesting Work nodes to start at all.
func TestDispatchEngineImplementsVolumeManager(t *testing.T) {
	var engine runtime.Engine = runtime.NewDispatchEngine(runtime.DispatchEngineOptions{})
	mgr, ok := engine.(runtime.VolumeManager)
	require.True(t, ok, "*DispatchEngine must implement sandboxruntime.VolumeManager")
	require.NotNil(t, mgr)
}

// TestDispatchEngineRoutesVolumeLifecycleToContainerEngine proves the volume calls reach the
// container sub-engine (which owns the runtime CLI) and never the host sub-engine.
func TestDispatchEngineRoutesVolumeLifecycleToContainerEngine(t *testing.T) {
	ctx := context.Background()
	recorder := &volumeRecorder{}
	container := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{RuntimeBin: "podman", Runner: recorder})
	dispatch := runtime.NewDispatchEngine(runtime.DispatchEngineOptions{Container: container})

	var mgr runtime.VolumeManager = dispatch
	sandbox := sandboxspec.SandboxConfig{Runtime: "podman"}

	require.NoError(t, mgr.CreateVolume(ctx, sandbox, "sofa-work-store-abc123"))
	require.NoError(t, mgr.RemoveVolume(ctx, sandbox, "sofa-work-store-abc123"))

	got := recorder.volumeCommands()
	require.Len(t, got, 2)
	require.Equal(t, []string{"volume", "create", "sofa-work-store-abc123"}, got[0])
	require.Equal(t, []string{"volume", "rm", "-f", "sofa-work-store-abc123"}, got[1])
}

// TestDispatchEngineCreateVolumeRejectsInvalidName proves the container engine's name validation
// is still applied through the dispatch wrapper.
func TestDispatchEngineCreateVolumeRejectsInvalidName(t *testing.T) {
	recorder := &volumeRecorder{}
	container := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: recorder})
	dispatch := runtime.NewDispatchEngine(runtime.DispatchEngineOptions{Container: container})

	var mgr runtime.VolumeManager = dispatch
	err := mgr.CreateVolume(context.Background(), sandboxspec.SandboxConfig{}, "../escape")
	require.Error(t, err)
	require.Empty(t, recorder.volumeCommands(), "an invalid name must be rejected before any CLI call")
}
