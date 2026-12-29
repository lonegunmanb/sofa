package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	issue167RuntimeDataRoot  = "/mnt/worker-storage/production/region-a/container-runtime/persistent/nerdctl"
	issue167RuntimeNamespace = "sofa-production-workers"
)

type issue167NerdctlMountPoint struct {
	Type        string `json:",omitempty"`
	Name        string `json:",omitempty"`
	Source      string
	Destination string
	Driver      string `json:",omitempty"`
	Mode        string
	RW          bool
	Propagation string
}

// TestIssue167_RenderedNestingMountLabelMatchesLauncherArgs renders the real primary-container
// run arguments with container nesting enabled and maps each -v argument through nerdctl's
// dockercompat.MountPoint encoding. It proves the descriptor encoder charges the same label bytes,
// including resolved named-volume backing paths and Driver="local".
func TestIssue167_RenderedNestingMountLabelMatchesLauncherArgs(t *testing.T) {
	addressPath := filepath.Join(t.TempDir(), "containerd.sock")
	require.NoError(t, os.WriteFile(addressPath, nil, 0o600))
	resolvedAddress, err := filepath.EvalSymlinks(addressPath)
	require.NoError(t, err)
	addressSum := sha256.Sum256([]byte(resolvedAddress))
	addressHash := hex.EncodeToString(addressSum[:])[:8]
	nerdctlTOML := filepath.Join(t.TempDir(), "nerdctl.toml")
	require.NoError(t, os.WriteFile(nerdctlTOML, []byte(fmt.Sprintf(
		"address = %q\ndata_root = %q\nnamespace = %q\n",
		addressPath,
		issue167RuntimeDataRoot,
		issue167RuntimeNamespace,
	)), 0o600))
	t.Setenv("NERDCTL_TOML", nerdctlTOML)
	t.Setenv("CONTAINERD_ADDRESS", "")
	t.Setenv("CONTAINERD_NAMESPACE", "")
	expectedVolumeSource := func(volumeName string) string {
		return filepath.Join(
			issue167RuntimeDataRoot,
			addressHash,
			"volumes",
			issue167RuntimeNamespace,
			volumeName,
			"_data",
		)
	}

	workspace := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "src"), 0o700))
	spec := ManagedContainerSpec{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: sandboxspec.NerdctlRuntime,
			Image:   "golang:1.27",
			Network: "bridge",
			ContainerNesting: &sandboxspec.ContainerNestingSpec{
				Runtime:        "docker",
				Image:          sandboxspec.DefaultNestedDockerImage,
				Privileged:     true,
				StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
			},
		},
		HostOS:           "linux",
		ContainerName:    "nib-managed-issue16701",
		HostWorkspaceDir: workspace,
		WritablePaths:    []string{"src/**"},
		PluginSocketDir:  t.TempDir(),
		SystemMounts:     []BindMount{{Source: t.TempDir(), Target: "/.sofa/bundle", ReadOnly: true}},
	}
	layout, err := ManagedContainerLayout(spec)
	require.NoError(t, err)
	args, err := buildRunArgsWithNesting(layout, nestingSidecarNameFor(layout.brandConfig(), layout.ContainerName), nil)
	require.NoError(t, err)

	points := make([]issue167NerdctlMountPoint, 0, len(args)/2)
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-v" && args[i] != "--volume" {
			continue
		}
		parts := strings.Split(args[i+1], ":")
		require.Len(t, parts, 3, "unexpected launcher volume flag %q", args[i+1])
		source, target, mode := parts[0], parts[1], parts[2]
		point := issue167NerdctlMountPoint{Destination: target, Mode: mode, RW: mode == "rw"}
		if strings.HasPrefix(source, "/") || strings.HasPrefix(source, ".") {
			point.Type = "bind"
			point.Source = source
		} else {
			point.Type = "volume"
			point.Name = source
			point.Source = expectedVolumeSource(source)
			point.Driver = "local"
		}
		points = append(points, point)
	}

	sockVol, tmpVol := nestingVolumeNamesFor(layout.brandConfig(), layout.ContainerName)
	byName := map[string]issue167NerdctlMountPoint{}
	for _, point := range points {
		if point.Type == "volume" {
			byName[point.Name] = point
		}
	}
	require.Contains(t, byName, sockVol)
	require.Contains(t, byName, tmpVol)
	for name, destination := range map[string]string{
		sockVol: ContainerNestingSocketDir,
		tmpVol:  "/tmp",
	} {
		point := byName[name]
		assert.Equal(t, expectedVolumeSource(name), point.Source)
		assert.Equal(t, "local", point.Driver)
		assert.Equal(t, destination, point.Destination)
		assert.Equal(t, "rw", point.Mode)
		assert.True(t, point.RW)
		assert.Empty(t, point.Propagation)
	}

	encoded, err := json.Marshal(points)
	require.NoError(t, err)
	launcherBytes := len(sandboxspec.ContainerdNerdctlMountsLabelKey) + len(encoded)

	descriptors, err := ManagedContainerMountDescriptors(spec, "")
	require.NoError(t, err)
	budget := sandboxspec.RenderedNerdctlMountBudgetForDriver(sandboxspec.NerdctlRuntime, "", descriptors)
	assert.Equal(t, len(points), budget.MountCount)
	assert.Equal(t, launcherBytes, budget.LabelBytes, "descriptor encoder must match rendered mount arguments and nerdctl's label mapping")
}
