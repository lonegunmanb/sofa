//go:build integration

package runtime_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dualRootITCLI(ctx context.Context, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func dualRootITRequireCLI(t *testing.T, bin string) {
	t.Helper()
	if _, err := exec.LookPath(bin); err != nil {
		t.Skipf("%s is not installed: %v", bin, err)
	}
}

func dualRootITRequireImage(t *testing.T, ctx context.Context, bin, image string) {
	t.Helper()
	if out, err := dualRootITCLI(ctx, bin, "image", "inspect", image); err != nil {
		t.Skipf("image %q is unavailable for %s: %s", image, bin, strings.TrimSpace(out))
	}
}

func dualRootITRequireRuntime(t *testing.T, ctx context.Context, runtimeName string) {
	t.Helper()
	if !sandboxspec.IsIsolatedKernelRuntime(runtimeName) {
		return
	}
	out, err := dualRootITCLI(ctx, "nerdctl", "info")
	if err != nil {
		t.Skipf("nerdctl info unavailable: %v (%s)", err, strings.TrimSpace(out))
	}
	if !strings.Contains(out, dualRootITKata) {
		t.Skipf("containerd runtime %q is not configured: %s", dualRootITKata, strings.TrimSpace(out))
	}
}

func dualRootITInsertFlag(args []string, flag ...string) []string {
	if len(args) == 0 {
		return args
	}
	out := make([]string, 0, len(args)+len(flag))
	out = append(out, args[0])
	out = append(out, flag...)
	out = append(out, args[1:]...)
	return out
}

func dualRootITHasFlag(args []string, flag string) bool {
	for _, arg := range args {
		if arg == flag {
			return true
		}
	}
	return false
}

func dualRootITRunProbe(t *testing.T, ctx context.Context, bin, runtimeName string, extraFlags ...string) dualRootITFixture {
	t.Helper()
	fixture := dualRootITPrepareFixture(t)
	containerName := fmt.Sprintf("sofa-s16-probe-%d", time.Now().UnixNano())
	spec := dualRootITSpec(fixture, runtimeName, containerName)
	layout, err := dualRootITProbeLayout(spec)
	require.NoError(t, err)
	args, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	args = dualRootITInsertFlag(args, "--user", "65534:65534")
	if !dualRootITHasFlag(args, "--rm") {
		args = dualRootITInsertFlag(args, "--rm")
	}
	if len(extraFlags) > 0 {
		args = dualRootITInsertFlag(args, extraFlags...)
	}
	out, runErr := dualRootITCLI(ctx, bin, args...)
	require.NoError(t, runErr, "container probe failed: %s", out)
	assert.Contains(t, out, "DUAL_ROOT_PROBE_OK")

	written, err := os.ReadFile(filepath.Join(fixture.sofaRW, "qc-repros", "written.txt"))
	require.NoError(t, err)
	assert.Equal(t, "rw-ok", string(written))
	control, err := os.ReadFile(filepath.Join(fixture.sofaRW, "control-imports", "forbidden.txt"))
	require.NoError(t, err, "UID 65534 must be able to write the same target in a read-write control mount")
	assert.Equal(t, "rw-control", string(control))
	hello, err := os.ReadFile(filepath.Join(fixture.sofaRO, "imports", "hello.txt"))
	require.NoError(t, err)
	assert.Equal(t, "hello-ro", string(hello), "read-only fixture content must remain unchanged")
	_, statErr := os.Lstat(filepath.Join(fixture.sofaRO, "imports", "forbidden.txt"))
	assert.True(t, os.IsNotExist(statErr), "read-only /.sofa/ro must reject container writes")
	return fixture
}

func dualRootITRunLabelCheck(t *testing.T, ctx context.Context, runtimeName string, extraFlags ...string) {
	t.Helper()
	fixture := dualRootITPrepareFixture(t)
	containerName := fmt.Sprintf("sofa-s16-label-%d", time.Now().UnixNano())
	spec := dualRootITSpec(fixture, runtimeName, containerName)
	outcome, err := dualRootITExecuteLabelCheck(ctx, runtimeName, spec, dualRootITCLI, func(cleanup func()) {
		t.Cleanup(cleanup)
	})
	require.NoError(t, err)
	assert.Greater(t, outcome.ActualBytes, 0, "nerdctl/mounts label must be present and non-empty")
	assert.LessOrEqual(t, outcome.ActualBytes, sandboxspec.ContainerdMountLabelByteLimit,
		"actual nerdctl/mounts label is %d bytes", outcome.ActualBytes)
	assert.LessOrEqual(t, outcome.Budget.LabelBytes, sandboxspec.ContainerdMountLabelByteLimit)
	t.Logf("%s actual nerdctl/mounts label bytes=%d rendered budget=%d",
		runtimeName, outcome.ActualBytes, outcome.Budget.LabelBytes)
}

func TestStage16DualRootIntegrationPodman(t *testing.T) {
	dualRootITRequireCLI(t, "podman")
	ctx := t.Context()
	dualRootITRequireImage(t, ctx, "podman", dualRootITImage)
	dualRootITRunProbe(t, ctx, "podman", sandboxspec.DockerRuntime)
}

func TestStage16DualRootIntegrationNerdctl(t *testing.T) {
	dualRootITRequireCLI(t, "nerdctl")
	ctx := t.Context()
	dualRootITRequireImage(t, ctx, "nerdctl", dualRootITImage)
	dualRootITRunProbe(t, ctx, "nerdctl", sandboxspec.NerdctlRuntime)
	dualRootITRunLabelCheck(t, ctx, sandboxspec.NerdctlRuntime)
}

func TestStage16DualRootIntegrationKatacontainer(t *testing.T) {
	dualRootITRequireCLI(t, "nerdctl")
	ctx := t.Context()
	dualRootITRequireImage(t, ctx, "nerdctl", dualRootITImage)
	dualRootITRequireRuntime(t, ctx, sandboxspec.KataRuntime)
	dualRootITRunProbe(t, ctx, "nerdctl", sandboxspec.KataRuntime, "--runtime", dualRootITKata)
	dualRootITRunLabelCheck(t, ctx, sandboxspec.KataRuntime, "--runtime", dualRootITKata)
}
