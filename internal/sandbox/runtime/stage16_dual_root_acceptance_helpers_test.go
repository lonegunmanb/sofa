package runtime_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/require"
)

const (
	dualRootITImage = "alpine:latest"
	dualRootITKata  = "io.containerd.kata.v2"

	dualRootITProbeScript = `set -eu
test "$(id -u)" = "65534"
cat /.sofa/ro/imports/hello.txt
printf 'rw-ok' > /.sofa/rw/qc-repros/written.txt
printf 'rw-control' > /.sofa/rw/control-imports/forbidden.txt
if { printf 'ro-bad' > /.sofa/ro/imports/forbidden.txt; } 2>/.sofa/rw/qc-repros/ro-err.txt; then
  echo UNEXPECTED_RO_WRITE
  exit 1
fi
grep -qi 'read-only file system' /.sofa/rw/qc-repros/ro-err.txt || { cat /.sofa/rw/qc-repros/ro-err.txt; exit 1; }
echo DUAL_ROOT_PROBE_OK
`
)

type dualRootITFixture struct {
	execRoot  string
	workspace string
	sofaRO    string
	sofaRW    string
	harness   string
}

func dualRootITPrepareFixture(t *testing.T) dualRootITFixture {
	t.Helper()
	execRoot, err := os.MkdirTemp("", "sofa-s16-it-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(execRoot) })
	fixture := dualRootITFixture{
		execRoot:  execRoot,
		workspace: filepath.Join(execRoot, "workspace"),
		sofaRO:    filepath.Join(execRoot, "sofa-ro"),
		sofaRW:    filepath.Join(execRoot, "sofa-rw"),
		harness:   filepath.Join(execRoot, "harness"),
	}
	for _, dir := range []string{
		filepath.Join(fixture.workspace, ".git"),
		filepath.Join(fixture.sofaRO, "bundle"),
		filepath.Join(fixture.sofaRO, "imports"),
		filepath.Join(fixture.sofaRO, "skills"),
		filepath.Join(fixture.sofaRO, "tools"),
		filepath.Join(fixture.sofaRO, "prev_epoch"),
		filepath.Join(fixture.sofaRW, "artifacts"),
		filepath.Join(fixture.sofaRW, "qc-repros"),
		filepath.Join(fixture.sofaRW, "session-store"),
		filepath.Join(fixture.sofaRW, "tool-ipc"),
		filepath.Join(fixture.sofaRW, "plugin"),
		filepath.Join(fixture.sofaRW, "control-imports"),
		fixture.harness,
	} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(fixture.sofaRO, "imports", "hello.txt"), []byte("hello-ro"), 0o644))
	require.NoError(t, os.Chmod(fixture.sofaRO, 0o755))
	require.NoError(t, os.Chmod(fixture.sofaRW, 0o755))
	require.NoError(t, os.Chmod(filepath.Join(fixture.sofaRW, "qc-repros"), 0o777))
	require.NoError(t, os.Chmod(filepath.Join(fixture.sofaRW, "artifacts"), 0o777))
	require.NoError(t, os.Chmod(filepath.Join(fixture.sofaRW, "control-imports"), 0o777))
	return fixture
}

func dualRootITSpec(fixture dualRootITFixture, runtimeName, containerName string) sandboxruntime.ManagedContainerSpec {
	network := "none"
	if sandboxspec.IsIsolatedKernelRuntime(runtimeName) {
		network = "bridge"
	}
	return sandboxruntime.ManagedContainerSpec{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: runtimeName, Image: dualRootITImage, Network: network},
		HostOS:           "linux",
		ContainerName:    containerName,
		HostWorkspaceDir: fixture.workspace,
		DualRootLayout:   true,
		SystemMounts: []sandboxruntime.BindMount{
			{Source: fixture.sofaRO, Target: sandboxruntime.ContainerSofaRORoot, ReadOnly: true},
			{Source: fixture.sofaRW, Target: sandboxruntime.ContainerSofaRWRoot, ReadOnly: false},
		},
		RoleMounts: []sandboxruntime.BindMount{
			{Source: fixture.harness, Target: sandboxruntime.ContainerHarnessSlotDir(0), ReadOnly: true},
		},
		PublishPluginPort: sandboxruntime.RequiresTCPPluginTransport("linux", runtimeName),
	}
}

func dualRootITProbeLayout(spec sandboxruntime.ManagedContainerSpec) (sandboxruntime.SessionMountLayout, error) {
	layout, err := sandboxruntime.ManagedContainerLayout(spec)
	if err != nil {
		return layout, err
	}
	layout.Detached = false
	layout.Entrypoint = "/bin/sh"
	layout.Args = []string{"-c", dualRootITProbeScript}
	return layout, nil
}

func dualRootITLabelCheckLayout(spec sandboxruntime.ManagedContainerSpec) (sandboxruntime.SessionMountLayout, error) {
	return sandboxruntime.ManagedContainerLayout(spec)
}

type dualRootITCLIFunc func(ctx context.Context, bin string, args ...string) (string, error)

type dualRootITLabelOutcome struct {
	ActualBytes int
	Budget      sandboxspec.MountBudget
}

func dualRootITExecuteLabelCheck(
	ctx context.Context,
	runtimeName string,
	spec sandboxruntime.ManagedContainerSpec,
	runCLI dualRootITCLIFunc,
	registerCleanup func(func()),
) (dualRootITLabelOutcome, error) {
	layout, err := dualRootITLabelCheckLayout(spec)
	if err != nil {
		return dualRootITLabelOutcome{}, err
	}
	args, err := sandboxruntime.BuildRunArgs(layout)
	if err != nil {
		return dualRootITLabelOutcome{}, err
	}
	containerName := spec.ContainerName
	if registerCleanup != nil {
		registerCleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, _ = runCLI(cleanupCtx, "nerdctl", "rm", "-f", containerName)
		})
	}
	out, runErr := runCLI(ctx, "nerdctl", args...)
	if runErr != nil {
		return dualRootITLabelOutcome{}, fmt.Errorf(
			"nerdctl %s container launch failed: %w (%s)", runtimeName, runErr, strings.TrimSpace(out))
	}
	inspectOut, inspectErr := runCLI(ctx, "nerdctl", "inspect", containerName)
	if inspectErr != nil {
		return dualRootITLabelOutcome{}, fmt.Errorf(
			"nerdctl inspect failed: %w (%s)", inspectErr, strings.TrimSpace(inspectOut))
	}
	actualBytes, err := dualRootITLabelBytes(inspectOut)
	if err != nil {
		return dualRootITLabelOutcome{}, err
	}
	if actualBytes <= 0 {
		return dualRootITLabelOutcome{}, fmt.Errorf("nerdctl/mounts label must be present and non-empty")
	}
	if actualBytes > sandboxspec.ContainerdMountLabelByteLimit {
		return dualRootITLabelOutcome{}, fmt.Errorf(
			"actual nerdctl/mounts label is %d bytes, exceeds %d",
			actualBytes, sandboxspec.ContainerdMountLabelByteLimit)
	}
	descriptors, err := sandboxruntime.ManagedContainerMountDescriptors(spec, "")
	if err != nil {
		return dualRootITLabelOutcome{}, err
	}
	budget := sandboxspec.RenderedNerdctlMountBudgetForDriver(runtimeName, spec.Sandbox.Driver, descriptors)
	if budget.LabelBytes > sandboxspec.ContainerdMountLabelByteLimit {
		return dualRootITLabelOutcome{}, fmt.Errorf(
			"rendered nerdctl/mounts budget is %d bytes, exceeds %d",
			budget.LabelBytes, sandboxspec.ContainerdMountLabelByteLimit)
	}
	return dualRootITLabelOutcome{ActualBytes: actualBytes, Budget: budget}, nil
}

func dualRootITLabelBytes(inspectJSON string) (int, error) {
	type inspectEntry struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	var entries []inspectEntry
	if err := json.Unmarshal([]byte(inspectJSON), &entries); err != nil {
		return 0, fmt.Errorf("decode nerdctl inspect output: %w", err)
	}
	for _, entry := range entries {
		if value, ok := entry.Config.Labels[sandboxspec.ContainerdNerdctlMountsLabelKey]; ok {
			if strings.TrimSpace(value) == "" {
				return 0, fmt.Errorf("%q label value is empty", sandboxspec.ContainerdNerdctlMountsLabelKey)
			}
			return len(sandboxspec.ContainerdNerdctlMountsLabelKey) + len(value), nil
		}
	}
	return 0, fmt.Errorf("inspect output did not contain the %q label", sandboxspec.ContainerdNerdctlMountsLabelKey)
}
