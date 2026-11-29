package cli

import (
	"context"
	"os"
	goruntime "runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
)

func normalizeArchForCLI(arch string) string {
	switch arch {
	case "amd64", "arm64", "386", "arm":
		return arch
	}
	return "amd64"
}

// devSandboxEngine must keep working when no container runtime is installed, because host-only
// workflows are the documented container-free development path.
func TestDevSandboxEngineRoutesHostGatekeepersWithoutPodman(t *testing.T) {
	ctx := context.Background()
	engine := devSandboxEngine(sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
		RuntimeBin: "podman-definitely-not-installed",
	}))

	workspaceDir := t.TempDir()
	require.NoError(t, os.WriteFile(workspaceDir+"/README.md", []byte("x"), 0o644))

	failure, err := engine.RunGatekeepers(ctx, sandboxruntime.GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.HostRuntime, Network: "host"},
		HostWorkspaceDir: workspaceDir,
		ImportsDir:       workspaceDir + "/.sofa/imports",
		ArtifactsDir:     workspaceDir + "/.sofa/artifacts",
		HostOS:           goruntime.GOOS,
	}, []workerspec.GatekeeperConfig{{Name: "host", Command: []string{"git", "--version"}, WorkingDir: ".", Timeout: "60s"}})
	require.NoError(t, err, "host gatekeepers must not require a container runtime")
	assert.Nil(t, failure)
}

func TestDetectTargetPlatformBestEffortFallsBackToRealHostPlatform(t *testing.T) {
	ctx := context.Background()
	engine := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
		RuntimeBin: "podman-definitely-not-installed",
	})

	platform := detectTargetPlatformBestEffort(ctx, engine)
	assert.Equal(t, goruntime.GOOS, platform.OS, "the fallback must be the real host OS, not a hard-coded linux")
	assert.Equal(t, normalizeArchForCLI(goruntime.GOARCH), platform.Arch)
	require.NoError(t, platform.Validate())
}

func TestDevSandboxEngineKeepsContainerGatekeepersOnPodman(t *testing.T) {
	ctx := context.Background()
	engine := devSandboxEngine(sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
		RuntimeBin: "podman-definitely-not-installed",
	}))

	_, err := engine.RunGatekeepers(ctx, sandboxruntime.GatekeeperRunSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest"},
		HostWorkspaceDir: t.TempDir(),
	}, []workerspec.GatekeeperConfig{{Name: "container", Command: []string{"true"}, WorkingDir: ".", Timeout: "60s"}})
	require.Error(t, err, "container gatekeepers must still go through podman")
}
