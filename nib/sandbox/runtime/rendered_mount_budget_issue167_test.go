package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	t.Parallel()
	workspace := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "src"), 0o700))
	spec := NodeContainerSpec{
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
		ContainerName:    "sofa-node-issue16701",
		HostWorkspaceDir: workspace,
		WritablePaths:    []string{"src/**"},
		BundleDir:        t.TempDir(),
		PluginSocketDir:  t.TempDir(),
	}
	layout, err := NodeContainerLayout(spec)
	require.NoError(t, err)
	args, err := buildRunArgsWithNesting(layout, nestingSidecarName(layout.ContainerName), nil)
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
			point.Source = sandboxspec.NerdctlNamedVolumeMountPath(source)
			point.Driver = "local"
		}
		points = append(points, point)
	}

	sockVol, tmpVol := nestingVolumeNames(layout.ContainerName)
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
		assert.Equal(t, sandboxspec.NerdctlNamedVolumeMountPath(name), point.Source)
		assert.Equal(t, "local", point.Driver)
		assert.Equal(t, destination, point.Destination)
		assert.Equal(t, "rw", point.Mode)
		assert.True(t, point.RW)
		assert.Empty(t, point.Propagation)
	}

	encoded, err := json.Marshal(points)
	require.NoError(t, err)
	launcherBytes := len(sandboxspec.ContainerdNerdctlMountsLabelKey) + len(encoded)

	descriptors, err := NodeContainerMountDescriptors(spec, "")
	require.NoError(t, err)
	budget := sandboxspec.RenderedNerdctlMountBudgetForDriver(sandboxspec.NerdctlRuntime, "", descriptors)
	assert.Equal(t, len(points), budget.MountCount)
	assert.Equal(t, launcherBytes, budget.LabelBytes, "descriptor encoder must match rendered mount arguments and nerdctl's label mapping")
}
