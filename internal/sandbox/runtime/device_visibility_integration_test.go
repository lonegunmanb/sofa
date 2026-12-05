//go:build integration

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

	"github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cdiFixtureDevice is one device entry of the deterministic CDI spec written by these tests. The
// container edge binds a file the test owns to a fixed path inside the container, so visibility is
// asserted without depending on the host GPU inventory.
type cdiFixtureDevice struct {
	Name           string           `json:"name"`
	ContainerEdges []cdiFixtureEdge `json:"containerEdges"`
}

type cdiFixtureEdge struct {
	HostPath      string `json:"hostPath"`
	ContainerPath string `json:"containerPath"`
}

type cdiFixtureSpec struct {
	CDIVersion string             `json:"cdiVersion"`
	Kind       string             `json:"kind"`
	Devices    []cdiFixtureDevice `json:"devices"`
}

const (
	cdiFixtureKind         = "nvidia.com/gpu"
	cdiFixtureLeasedPath   = "/dev/sofa-cdi-leased"
	cdiFixtureUnleasedPath = "/dev/sofa-cdi-unleased"
)

// writeCDIFixture writes a CDI spec directory holding two GPU devices: `0` (the one the tests
// lease) and `1` (a device the runtime knows about but nothing leased). Each device binds its own
// marker file to a fixed container path, so a container can report exactly which device it saw.
func writeCDIFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	specDir := filepath.Join(dir, "cdi")
	require.NoError(t, os.MkdirAll(specDir, 0o755))

	spec := cdiFixtureSpec{CDIVersion: "0.5.0", Kind: cdiFixtureKind}
	for i, name := range []string{"0", "1"} {
		marker := filepath.Join(dir, "gpu-"+name+".marker")
		require.NoError(t, os.WriteFile(marker, []byte(name), 0o644))
		containerPath := cdiFixtureLeasedPath
		if i == 1 {
			containerPath = cdiFixtureUnleasedPath
		}
		spec.Devices = append(spec.Devices, cdiFixtureDevice{
			Name:           name,
			ContainerEdges: []cdiFixtureEdge{{HostPath: marker, ContainerPath: containerPath}},
		})
	}
	payload, err := json.Marshal(spec)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(specDir, "sofa-fixture.json"), payload, 0o644))
	return specDir
}

// requireCDISpecDirSupport skips when the local podman cannot load extra CDI spec directories,
// which is what makes the fixture deterministic instead of dependent on /etc/cdi.
func requireCDISpecDirSupport(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := runPodmanCLI(ctx, "run", "--help")
	if err != nil {
		t.Skipf("podman run --help failed, skipping CDI integration test: %v", err)
	}
	if !strings.Contains(out, "--cdi-spec-dir") {
		t.Skip("podman lacks --cdi-spec-dir, skipping CDI nested visibility test")
	}
}

// withCDISpecDir inserts the fixture directory into an argv the production builder produced, so the
// device selectors under test are exactly the production ones.
func withCDISpecDir(args []string, specDir string) []string {
	out := make([]string, 0, len(args)+2)
	for i, arg := range args {
		out = append(out, arg)
		if i == 0 && arg == "run" {
			out = append(out, "--cdi-spec-dir", specDir)
		}
	}
	return out
}

// asForegroundProbe turns the sidecar argv into a foreground visibility probe: the detached flag is
// dropped so the probe's stdout reaches the test, and the sidecar's fixed entrypoint script is
// replaced. Sandbox, mounts, security options and device selectors stay exactly as produced.
func asForegroundProbe(args []string, probe string) []string {
	out := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == "-d" {
			continue
		}
		out = append(out, arg)
	}
	for i := 0; i+1 < len(out); i++ {
		if out[i] == "-euc" {
			out[i+1] = probe
			// `sh -euc <probe> sh <payload>` must not keep the payload: the probe reads nothing.
			return out[:i+3]
		}
	}
	return out
}

// TestPodmanIntegrationNestedSidecarSeesOnlyLeasedDevice is the Tier 2 proof for slice 065's
// unprivileged nesting mode: with a deterministic CDI fixture, the sidecar that hosts the nested
// engine sees the leased device and never the unleased one, and an unleased sidecar sees neither.
// The negative assertion run against the same fixture is what rules out the device namespace
// leaking the whole allowlist.
func TestPodmanIntegrationNestedSidecarSeesOnlyLeasedDevice(t *testing.T) {
	requirePodmanIntegration(t)
	requireIntegrationImage(t, integrationAlpineImage)
	requireCDISpecDirSupport(t)

	specDir := writeCDIFixture(t)
	ws := initIntegrationGitRepo(t)

	probe := fmt.Sprintf("printf 'leased=%%s unleased=%%s' \"$(test -e %s && echo yes || echo no)\" \"$(test -e %s && echo yes || echo no)\"",
		cdiFixtureLeasedPath, cdiFixtureUnleasedPath)

	for _, tc := range []struct {
		name    string
		sidecar string
		devices []sandboxspec.AllocatedDevice
		want    string
	}{
		{
			name:    "leased device is visible and the unleased one is not",
			sidecar: "sofa-sc-cdi-leased",
			devices: []sandboxspec.AllocatedDevice{{Vendor: "nvidia", Type: "gpu", ID: "0"}},
			want:    "leased=yes unleased=no",
		},
		{name: "no allocation leaves both devices hidden", sidecar: "sofa-sc-cdi-none", want: "leased=no unleased=no"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := nestingSandboxConfig("podman", "podman")
			cfg.ContainerNesting.Privileged = false
			layout := nestingLayout(cfg, ws, "sofa-worker-cdi")
			layout.AllocatedDevices = tc.devices

			sidecar := tc.sidecar
			args, err := runtime.BuildSidecarRunArgs(layout, sidecar, "sofa-sock-cdi", "sofa-tmp-cdi")
			require.NoError(t, err)

			leasedFlags := countCDIFlags(args, "nvidia.com/gpu=0")
			unleasedFlags := countCDIFlags(args, "nvidia.com/gpu=1")
			require.Equal(t, 1, leasedFlags, "the leased device must produce exactly one --device selector")
			require.Equal(t, 0, unleasedFlags, "an unleased device must never produce a --device selector")

			runArgs := asForegroundProbe(withCDISpecDir(args, specDir), probe)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			out, runErr := runPodmanCLI(ctx, runArgs...)
			require.NoError(t, runErr, "sidecar launch failed: %s", strings.TrimSpace(out))
			assert.Contains(t, out, tc.want, "device visibility through the sidecar is wrong: %s", strings.TrimSpace(out))

			_, rmErr := runPodmanCLI(ctx, "rm", "-f", sidecar)
			assert.NoError(t, rmErr)
		})
	}
}

// countCDIFlags counts how many times a CDI selector is passed to the runtime as --device.
func countCDIFlags(args []string, selector string) int {
	count := 0
	for i, arg := range args {
		if arg == "--device" && i+1 < len(args) && args[i+1] == selector {
			count++
		}
	}
	return count
}
