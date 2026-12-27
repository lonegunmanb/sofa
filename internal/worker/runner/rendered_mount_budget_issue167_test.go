package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIssue167_ResumedGrantExpansionExactRenderedMountBudget reproduces the QC-001 boundary: a
// representative Linux nerdctl node layout fits containerd's 4096-byte nerdctl/mounts label before
// the operator approves one more generated output directory, and overflows after the grant. The
// executor must reject the resumed expansion before the container engine starts while the fitting
// control still starts.
func TestIssue167_ResumedGrantExpansionExactRenderedMountBudget(t *testing.T) {
	base := issue167ShortTempBase(t, "i167-")
	var err error

	execRoot := issue167ExactLengthDir(t, filepath.Join(base, "e"), 173)
	workspace := filepath.Join(execRoot, "workspace")
	require.Len(t, workspace, 183)
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "src"), 0o700))
	bundleDir := issue167ExactLengthDir(t, filepath.Join(base, "b"), 45)
	workHarnessDir := issue167ExactLengthDir(t, filepath.Join(base, "wh"), 100)
	qcHarnessDir := issue167ExactLengthDir(t, filepath.Join(base, "qh"), 100)

	prepareNodeHarnessDirOriginal := prepareNodeHarnessDir
	t.Cleanup(func() { prepareNodeHarnessDir = prepareNodeHarnessDirOriginal })
	prepareNodeHarnessDir = func(_ context.Context, cfg harnessspec.HarnessConfig, _ harnessinstaller.Platform, _ harnessinstaller.ResolveOptions) (string, error) {
		if cfg.Name == "qc" {
			return qcHarnessDir, nil
		}
		return workHarnessDir, nil
	}

	startNodeContainerFnOriginal := startNodeContainerFn
	t.Cleanup(func() { startNodeContainerFn = startNodeContainerFnOriginal })
	starts := 0
	startNodeContainerFn = func(_ context.Context, _ sandboxruntime.Engine, _ sandboxruntime.NodeContainerSpec) (sandboxruntime.NodeContainerHandle, error) {
		starts++
		return sandboxruntime.NodeContainerHandle{ContainerName: "issue167-node"}, nil
	}

	params := nodeContainerStartParams{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.NerdctlRuntime, Image: "golang:1.27", Network: "bridge"},
		Platform:         harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
		HostOS:           "linux",
		HostWorkspaceDir: workspace,
		WritablePaths:    []string{"src/**"},
		BundleDir:        bundleDir,
		ImportsDir:       filepath.Join(execRoot, "imports"),
		ArtifactsDir:     filepath.Join(execRoot, "artifacts"),
		SkillsRootDir:    filepath.Join(execRoot, "skills"),
		WorkToolsDir:     filepath.Join(execRoot, "tools", "work"),
		QCToolsDir:       filepath.Join(execRoot, "tools", "qc"),
		WorkStoreDir:     filepath.Join(execRoot, "work-session-store"),
		QCStoreDir:       filepath.Join(execRoot, "qc-session-store"),
		WorkToolIPCDir:   filepath.Join(execRoot, "tool-ipc", "work"),
		QCToolIPCDir:     filepath.Join(execRoot, "tool-ipc", "qc"),
		QCReprosDir:      filepath.Join(execRoot, "qc-repros"),
		PluginSocketDir:  filepath.Join(execRoot, "plugin-sock"),
		WorkHarness:      harnessspec.HarnessConfig{Name: "work"},
		QCHarness:        &harnessspec.HarnessConfig{Name: "qc"},
	}

	require.Equal(t, 3991, issue167RenderedMountBytes(t, params, workHarnessDir, qcHarnessDir))

	expanded := params
	expanded.WritablePaths = []string{"src/**", "generated/report.txt"}
	require.Equal(t, 4288, issue167RenderedMountBytes(t, expanded, workHarnessDir, qcHarnessDir))

	_, err = (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), expanded)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writable_paths")
	assert.Contains(t, err.Error(), "mount budget")
	assert.Contains(t, err.Error(), sandboxspec.ContainerdNerdctlMountsLabelKey)
	assert.Contains(t, err.Error(), "4096")
	assert.Zero(t, starts, "the rejected grant expansion must never reach the container engine")

	// Ordered grants can create a pending directory in the launcher: with generated absent,
	// ["src/**", "generated/report.txt", "generated"] mounts src and generated, not the full
	// workspace. Preflight must model that pending mkdir and reject the 4228-byte rendered layout.
	generatedDir := filepath.Join(workspace, "generated")
	require.NoDirExists(t, generatedDir)
	ordered := params
	ordered.WritablePaths = []string{"src/**", "generated/report.txt", "generated"}
	orderedBytes := issue167RenderedMountBytes(t, ordered, workHarnessDir, qcHarnessDir)
	require.Equal(t, 4288, orderedBytes)
	require.NoDirExists(t, generatedDir, "preflight must not mutate the workspace")
	_, err = (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), ordered)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writable_paths")
	assert.Contains(t, err.Error(), "mount budget")
	assert.Zero(t, starts, "the ordered pending-mkdir expansion must never reach the container engine")

	orderedSpec := newNodeContainerSpec(ordered, workHarnessDir, qcHarnessDir, ordered.PluginSocketDir, false, "", "")
	launcherOrderedBytes := issue167LauncherMountLabelBytes(t, orderedSpec)
	require.Equal(t, launcherOrderedBytes, orderedBytes, "preflight must match the launcher's rendered mount label")
	require.Greater(t, launcherOrderedBytes, sandboxspec.ContainerdMountLabelByteLimit)

	target, err := (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), params)
	require.NoError(t, err)
	require.NotNil(t, target)
	assert.Equal(t, 1, starts, "the fitting control layout must still start")
}

// TestIssue167_RenderedMountBudgetCountsNerdctlNestingVolumes reproduces the QC-001 nesting
// boundary: with nerdctl nesting enabled, nerdctl serializes each named volume's resolved backing
// path and Driver="local" into the mounts label. The control fits; approving one more writable root
// overflows and must be rejected before the container engine starts.
func TestIssue167_RenderedMountBudgetCountsNerdctlNestingVolumes(t *testing.T) {
	base := issue167ShortTempBase(t, "i167nest-")
	var err error

	defaultNerdctlTOML := filepath.Join(base, "default-nerdctl.toml")
	require.NoError(t, os.WriteFile(defaultNerdctlTOML, []byte(
		"data_root = \"/var/lib/nerdctl\"\nnamespace = \"default\"\n",
	), 0o600))
	t.Setenv("NERDCTL_TOML", defaultNerdctlTOML)
	t.Setenv("CONTAINERD_ADDRESS", "")
	t.Setenv("CONTAINERD_NAMESPACE", "")

	execRoot := issue167ExactLengthDir(t, filepath.Join(base, "e"), 138)
	workspace := filepath.Join(execRoot, "workspace")
	require.Len(t, workspace, 148)
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "src"), 0o700))
	bundleDir := issue167ExactLengthDir(t, filepath.Join(base, "b"), 45)
	workHarnessDir := issue167ExactLengthDir(t, filepath.Join(base, "wh"), 100)
	qcHarnessDir := issue167ExactLengthDir(t, filepath.Join(base, "qh"), 100)

	prepareNodeHarnessDirOriginal := prepareNodeHarnessDir
	t.Cleanup(func() { prepareNodeHarnessDir = prepareNodeHarnessDirOriginal })
	prepareNodeHarnessDir = func(_ context.Context, cfg harnessspec.HarnessConfig, _ harnessinstaller.Platform, _ harnessinstaller.ResolveOptions) (string, error) {
		if cfg.Name == "qc" {
			return qcHarnessDir, nil
		}
		return workHarnessDir, nil
	}

	startNodeContainerFnOriginal := startNodeContainerFn
	t.Cleanup(func() { startNodeContainerFn = startNodeContainerFnOriginal })
	starts := 0
	startNodeContainerFn = func(_ context.Context, _ sandboxruntime.Engine, _ sandboxruntime.NodeContainerSpec) (sandboxruntime.NodeContainerHandle, error) {
		starts++
		return sandboxruntime.NodeContainerHandle{ContainerName: "issue167-nest-node"}, nil
	}

	params := nodeContainerStartParams{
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
		Platform:         harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
		HostOS:           "linux",
		HostWorkspaceDir: workspace,
		WritablePaths:    []string{"src/**"},
		BundleDir:        bundleDir,
		ImportsDir:       filepath.Join(execRoot, "imports"),
		ArtifactsDir:     filepath.Join(execRoot, "artifacts"),
		SkillsRootDir:    filepath.Join(execRoot, "skills"),
		WorkToolsDir:     filepath.Join(execRoot, "tools", "work"),
		QCToolsDir:       filepath.Join(execRoot, "tools", "qc"),
		WorkStoreDir:     filepath.Join(execRoot, "work-session-store"),
		QCStoreDir:       filepath.Join(execRoot, "qc-session-store"),
		WorkToolIPCDir:   filepath.Join(execRoot, "tool-ipc", "work"),
		QCToolIPCDir:     filepath.Join(execRoot, "tool-ipc", "qc"),
		QCReprosDir:      filepath.Join(execRoot, "qc-repros"),
		PluginSocketDir:  filepath.Join(execRoot, "plugin-sock"),
		WorkHarness:      harnessspec.HarnessConfig{Name: "work"},
		QCHarness:        &harnessspec.HarnessConfig{Name: "qc"},
	}

	// Default rootful store: src/** control fits at 3981 and the approved extra mount overflows.
	defaultControlBytes := issue167RenderedMountBytes(t, params, workHarnessDir, qcHarnessDir)
	require.Equal(t, 3996, defaultControlBytes, "default rootful named-volume backing paths and Driver=local must be charged")
	defaultExpanded := params
	defaultExpanded.WritablePaths = []string{"src/**", "generated/report.txt"}
	require.Equal(t, 4258, issue167RenderedMountBytes(t, defaultExpanded, workHarnessDir, qcHarnessDir))

	// Configured nerdctl volume store: the two nesting backing paths add 152 bytes. An explicit
	// empty static scope still fits at 3630, but approving src/** moves the rendered label to 4133.
	nerdctlTOML := filepath.Join(base, "nerdctl.toml")
	require.NoError(t, os.WriteFile(nerdctlTOML, []byte(fmt.Sprintf(
		"data_root = %q\nnamespace = %q\n",
		issue167ConfiguredDataRoot,
		issue167ConfiguredNamespace,
	)), 0o600))
	t.Setenv("NERDCTL_TOML", nerdctlTOML)

	control := params
	control.WritablePaths = []string{}
	controlBytes := issue167RenderedMountBytes(t, control, workHarnessDir, qcHarnessDir)
	require.Equal(t, 3645, controlBytes, "configured data_root and namespace must widen both named-volume backing paths")

	expanded := params
	expanded.WritablePaths = []string{"src/**"}
	expandedBytes := issue167RenderedMountBytes(t, expanded, workHarnessDir, qcHarnessDir)
	require.Equal(t, 4148, expandedBytes)
	require.Greater(t, expandedBytes, sandboxspec.ContainerdMountLabelByteLimit)

	_, err = (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), expanded)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writable_paths")
	assert.Contains(t, err.Error(), "mount budget")
	assert.Contains(t, err.Error(), "4096")
	assert.Zero(t, starts, "the configured-store nesting expansion must never reach the container engine")

	target, err := (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), control)
	require.NoError(t, err)
	require.NotNil(t, target)
	assert.Equal(t, 1, starts, "the fitting empty-scope nesting control layout must still start")

	// Equivalent valid TOML with quoted keys must decode identically to nerdctl v2.1.6: an ignored
	// quoted key would fall back to the default rootful store and wrongly permit the overflow.
	quotedNerdctlTOML := filepath.Join(base, "nerdctl-quoted.toml")
	require.NoError(t, os.WriteFile(quotedNerdctlTOML, []byte(fmt.Sprintf(
		"\"data_root\" = %q\n\"namespace\" = %q\n",
		issue167ConfiguredDataRoot,
		issue167ConfiguredNamespace,
	)), 0o600))
	t.Setenv("NERDCTL_TOML", quotedNerdctlTOML)

	quotedControlBytes := issue167RenderedMountBytes(t, control, workHarnessDir, qcHarnessDir)
	require.Equal(t, 3645, quotedControlBytes, "quoted-key configured data_root and namespace must widen both named-volume backing paths")
	quotedExpandedBytes := issue167RenderedMountBytes(t, expanded, workHarnessDir, qcHarnessDir)
	require.Equal(t, 4148, quotedExpandedBytes)
	require.Greater(t, quotedExpandedBytes, sandboxspec.ContainerdMountLabelByteLimit)

	_, err = (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), expanded)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writable_paths")
	assert.Contains(t, err.Error(), "mount budget")
	assert.Contains(t, err.Error(), "4096")
	assert.Equal(t, 1, starts, "the quoted-key configured-store nesting expansion must never reach the container engine")

	target, err = (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), control)
	require.NoError(t, err)
	require.NotNil(t, target)
	assert.Equal(t, 2, starts, "the fitting quoted-key empty-scope nesting control layout must still start")
}

// issue167ShortTempBase picks the shortest writable standard temp root so fixture path lengths do
// not depend on a long host TMPDIR (for example macOS /var/folders or a CI scratch directory).
func issue167ShortTempBase(t *testing.T, pattern string) string {
	t.Helper()
	var best string
	for _, root := range []string{"/tmp", "/var/tmp", ""} {
		if root != "" {
			info, err := os.Stat(root)
			if err != nil || !info.IsDir() {
				continue
			}
		}
		dir, err := os.MkdirTemp(root, pattern)
		if err != nil {
			continue
		}
		if best == "" || len(dir) < len(best) {
			if best != "" {
				_ = os.RemoveAll(best)
			}
			best = dir
			continue
		}
		_ = os.RemoveAll(dir)
	}
	require.NotEmpty(t, best, "no writable temporary root available")
	t.Cleanup(func() { _ = os.RemoveAll(best) })
	return best
}

func issue167ExactLengthDir(t *testing.T, prefix string, length int) string {
	t.Helper()
	require.Less(t, len(prefix), length, "prefix %q must be shorter than %d", prefix, length)
	full := prefix + strings.Repeat("x", length-len(prefix))
	require.NoError(t, os.MkdirAll(full, 0o700))
	return full
}

func issue167RenderedMountBytes(t *testing.T, params nodeContainerStartParams, workHarnessDir, qcHarnessDir string) int {
	t.Helper()
	spec := newNodeContainerSpec(params, workHarnessDir, qcHarnessDir, params.PluginSocketDir, false, "", "")
	descriptors, err := sandboxruntime.NodeContainerMountDescriptors(spec, "")
	require.NoError(t, err)
	budget := sandboxspec.RenderedNerdctlMountBudgetForDriver(params.Sandbox.Runtime, params.Sandbox.Driver, descriptors)
	return budget.LabelBytes
}

// issue167LauncherMountLabelBytes renders the real launcher run arguments and maps them through
// nerdctl's dockercompat.MountPoint encoding, independent of the descriptor encoder under test.
func issue167LauncherMountLabelBytes(t *testing.T, spec sandboxruntime.NodeContainerSpec) int {
	t.Helper()
	layout, err := sandboxruntime.NodeContainerLayout(spec)
	require.NoError(t, err)
	args, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	type nerdctlMountPoint struct {
		Type        string `json:",omitempty"`
		Name        string `json:",omitempty"`
		Source      string
		Destination string
		Driver      string `json:",omitempty"`
		Mode        string
		RW          bool
		Propagation string
	}
	points := make([]nerdctlMountPoint, 0, len(args)/2)
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-v" && args[i] != "--volume" {
			continue
		}
		parts := strings.Split(args[i+1], ":")
		require.Len(t, parts, 3, "unexpected launcher volume flag %q", args[i+1])
		source, target, mode := parts[0], parts[1], parts[2]
		point := nerdctlMountPoint{Destination: target, Mode: mode, RW: mode == "rw"}
		if strings.Contains(source, "/") || source == "." || strings.HasPrefix(source, "~") {
			point.Type = "bind"
			point.Source = source
		} else {
			point.Type = "volume"
			point.Name = source
			point.Source = issue167ConfiguredVolumeBackingPath(source)
			point.Driver = "local"
		}
		points = append(points, point)
	}
	encoded, err := json.Marshal(points)
	require.NoError(t, err)
	return len(sandboxspec.ContainerdNerdctlMountsLabelKey) + len(encoded)
}

const (
	issue167ConfiguredDataRoot  = "/mnt/worker-storage/production/region-a/container-runtime/persistent/nerdctl"
	issue167ConfiguredNamespace = "sofa-production-workers"
	issue167DefaultAddressHash  = "1935db59"
	issue167VolumeDataDirName   = "_data"
	issue167NerdctlVolumesDir   = "volumes"
)

// issue167ConfiguredVolumeBackingPath is an independent expected nerdctl backing path for the
// configured store, deliberately not calling the production path helper under test.
func issue167ConfiguredVolumeBackingPath(volumeName string) string {
	return filepath.Join(
		issue167ConfiguredDataRoot,
		issue167DefaultAddressHash,
		issue167NerdctlVolumesDir,
		issue167ConfiguredNamespace,
		volumeName,
		issue167VolumeDataDirName,
	)
}

// TestIssue167_RenderedMountBudgetIncludesOptionalRoleAndPreviousEpochMounts pins QC-001's
// optional-mount gap: the exact rendered budget must charge conditional previous-epoch data and
// duo_review expert role mounts, not just the fixed work/qc system list. A resumed grant expansion
// that pushes such a layout past containerd's 4096-byte label is rejected before the container
// engine starts while the fitting control still starts.
func TestIssue167_RenderedMountBudgetIncludesOptionalRoleAndPreviousEpochMounts(t *testing.T) {
	base := issue167ShortTempBase(t, "i167opt-")
	var err error

	execRoot := issue167ExactLengthDir(t, filepath.Join(base, "e"), 30)
	workspace := filepath.Join(execRoot, "workspace")
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "src"), 0o700))
	bundleDir := issue167ExactLengthDir(t, filepath.Join(base, "b"), 30)
	previousEpochDir := issue167ExactLengthDir(t, filepath.Join(base, "p"), 36)
	workHarnessDir := issue167ExactLengthDir(t, filepath.Join(base, "wh"), 36)
	qcHarnessDir := issue167ExactLengthDir(t, filepath.Join(base, "qh"), 36)
	expert1HarnessDir := issue167ExactLengthDir(t, filepath.Join(base, "x1"), 36)
	expert2HarnessDir := issue167ExactLengthDir(t, filepath.Join(base, "x2"), 36)

	prepareNodeHarnessDirOriginal := prepareNodeHarnessDir
	t.Cleanup(func() { prepareNodeHarnessDir = prepareNodeHarnessDirOriginal })
	prepareNodeHarnessDir = func(_ context.Context, cfg harnessspec.HarnessConfig, _ harnessinstaller.Platform, _ harnessinstaller.ResolveOptions) (string, error) {
		switch cfg.Name {
		case "qc":
			return qcHarnessDir, nil
		case "expert1":
			return expert1HarnessDir, nil
		case "expert2":
			return expert2HarnessDir, nil
		default:
			return workHarnessDir, nil
		}
	}

	startNodeContainerFnOriginal := startNodeContainerFn
	t.Cleanup(func() { startNodeContainerFn = startNodeContainerFnOriginal })
	starts := 0
	startNodeContainerFn = func(_ context.Context, _ sandboxruntime.Engine, _ sandboxruntime.NodeContainerSpec) (sandboxruntime.NodeContainerHandle, error) {
		starts++
		return sandboxruntime.NodeContainerHandle{ContainerName: "issue167-opt-node"}, nil
	}

	expert1 := harnessspec.HarnessConfig{Name: "expert1"}
	expert2 := harnessspec.HarnessConfig{Name: "expert2"}
	params := nodeContainerStartParams{
		Sandbox:           sandboxspec.SandboxConfig{Runtime: sandboxspec.NerdctlRuntime, Image: "golang:1.27", Network: "bridge"},
		Platform:          harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
		HostOS:            "linux",
		HostWorkspaceDir:  workspace,
		WritablePaths:     []string{"src/**"},
		BundleDir:         bundleDir,
		ImportsDir:        filepath.Join(execRoot, "imports"),
		ArtifactsDir:      filepath.Join(execRoot, "artifacts"),
		SkillsRootDir:     filepath.Join(execRoot, "skills"),
		WorkToolsDir:      filepath.Join(execRoot, "tools", "work"),
		QCToolsDir:        filepath.Join(execRoot, "tools", "qc"),
		WorkStoreDir:      filepath.Join(execRoot, "work-session-store"),
		QCStoreDir:        filepath.Join(execRoot, "qc-session-store"),
		WorkToolIPCDir:    filepath.Join(execRoot, "tool-ipc", "work"),
		QCToolIPCDir:      filepath.Join(execRoot, "tool-ipc", "qc"),
		PluginSocketDir:   filepath.Join(execRoot, "plugin-sock"),
		PreviousEpochDir:  previousEpochDir,
		WorkHarness:       harnessspec.HarnessConfig{Name: "work"},
		QCHarness:         &harnessspec.HarnessConfig{Name: "qc"},
		Expert1Harness:    &expert1,
		Expert1SkillsDir:  issue167ExactLengthDir(t, filepath.Join(base, "e1s"), 36),
		Expert1ToolsDir:   issue167ExactLengthDir(t, filepath.Join(base, "e1t"), 36),
		Expert1StoreDir:   issue167ExactLengthDir(t, filepath.Join(base, "e1st"), 36),
		Expert1ToolIPCDir: filepath.Join(execRoot, "tool-ipc", "expert1"),
		Expert2Harness:    &expert2,
		Expert2SkillsDir:  issue167ExactLengthDir(t, filepath.Join(base, "e2s"), 36),
		Expert2ToolsDir:   issue167ExactLengthDir(t, filepath.Join(base, "e2t"), 36),
		Expert2StoreDir:   issue167ExactLengthDir(t, filepath.Join(base, "e2st"), 36),
		Expert2ToolIPCDir: filepath.Join(execRoot, "tool-ipc", "expert2"),
	}

	baseBytes := issue167RenderedMountBytesWithExperts(t, params, workHarnessDir, qcHarnessDir, expert1HarnessDir, expert2HarnessDir)
	require.LessOrEqual(t, baseBytes, sandboxspec.ContainerdMountLabelByteLimit, "optional-mount control layout must fit the label")

	fitting := []string{"src/**"}
	overflow := []string(nil)
	for i := 0; i < 32; i++ {
		candidate := append(append([]string{}, fitting...), fmt.Sprintf("g%02d/file.txt", i))
		probe := params
		probe.WritablePaths = candidate
		if issue167RenderedMountBytesWithExperts(t, probe, workHarnessDir, qcHarnessDir, expert1HarnessDir, expert2HarnessDir) > sandboxspec.ContainerdMountLabelByteLimit {
			overflow = candidate
			break
		}
		fitting = candidate
	}
	require.NotEmpty(t, overflow, "an approved additional mount must be able to cross the label limit")
	require.Greater(t, len(overflow), len(fitting), "the overflowing expansion must add an approved writable root")

	control := params
	control.WritablePaths = fitting
	target, err := (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), control)
	require.NoError(t, err)
	require.NotNil(t, target)
	require.Equal(t, 1, starts, "the fitting expanded control must start")

	expanded := params
	expanded.WritablePaths = overflow
	_, err = (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), expanded)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writable_paths")
	assert.Contains(t, err.Error(), "mount budget")
	assert.Contains(t, err.Error(), sandboxspec.ContainerdNerdctlMountsLabelKey)
	assert.Contains(t, err.Error(), "4096")
	assert.Equal(t, 1, starts, "the rejected optional-mount expansion must never reach the container engine")
}

func issue167RenderedMountBytesWithExperts(t *testing.T, params nodeContainerStartParams, workHarnessDir, qcHarnessDir, expert1HarnessDir, expert2HarnessDir string) int {
	t.Helper()
	publishPluginPort := sandboxruntime.RequiresTCPPluginTransport(params.HostOS, params.Sandbox.Runtime)
	spec := newNodeContainerSpec(params, workHarnessDir, qcHarnessDir, params.PluginSocketDir, publishPluginPort, expert1HarnessDir, expert2HarnessDir)
	descriptors, err := sandboxruntime.NodeContainerMountDescriptors(spec, "")
	require.NoError(t, err)
	budget := sandboxspec.RenderedNerdctlMountBudgetForDriver(params.Sandbox.Runtime, params.Sandbox.Driver, descriptors)
	return budget.LabelBytes
}

// TestIssue167_DualRootKataDuoPrevEpochNestingBudget verifies the Hybrid 2+K dual-root layout
// keeps the worst-case katacontainer + duo_review + prev_epoch + container_nesting base layout
// well below containerd's 4096-byte label limit and still accepts 8 writable_paths roots.
func TestIssue167_DualRootKataDuoPrevEpochNestingBudget(t *testing.T) {
	base := issue167ShortTempBase(t, "i167dr-")
	execRoot := issue167ExactLengthDir(t, filepath.Join(base, "e"), 30)
	workspace := filepath.Join(execRoot, "workspace")
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "src"), 0o700))
	sofaRO := filepath.Join(execRoot, "sofa-ro")
	sofaRW := filepath.Join(execRoot, "sofa-rw")
	for _, dir := range []string{
		sofaRO,
		sofaRW,
		filepath.Join(sofaRO, "prev_epoch"),
		filepath.Join(sofaRW, "plugin"),
		filepath.Join(sofaRO, "skills", sandboxruntime.NodeExpert1Role),
		filepath.Join(sofaRO, "tools", sandboxruntime.NodeExpert1Role),
		filepath.Join(sofaRW, "session-store", sandboxruntime.NodeExpert1Role),
		filepath.Join(sofaRW, "tool-ipc", sandboxruntime.NodeExpert1Role),
		filepath.Join(sofaRO, "skills", sandboxruntime.NodeExpert2Role),
		filepath.Join(sofaRO, "tools", sandboxruntime.NodeExpert2Role),
		filepath.Join(sofaRW, "session-store", sandboxruntime.NodeExpert2Role),
		filepath.Join(sofaRW, "tool-ipc", sandboxruntime.NodeExpert2Role),
	} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}

	workHarnessDir := issue167ExactLengthDir(t, filepath.Join(base, "wh"), 36)
	expert1HarnessDir := issue167ExactLengthDir(t, filepath.Join(base, "x1"), 36)
	expert2HarnessDir := issue167ExactLengthDir(t, filepath.Join(base, "x2"), 36)

	prepareNodeHarnessDirOriginal := prepareNodeHarnessDir
	t.Cleanup(func() { prepareNodeHarnessDir = prepareNodeHarnessDirOriginal })
	prepareNodeHarnessDir = func(_ context.Context, cfg harnessspec.HarnessConfig, _ harnessinstaller.Platform, _ harnessinstaller.ResolveOptions) (string, error) {
		switch cfg.Name {
		case sandboxruntime.NodeExpert1Role:
			return expert1HarnessDir, nil
		case sandboxruntime.NodeExpert2Role:
			return expert2HarnessDir, nil
		default:
			// work and qc share one harness plugin, giving the typical duo_review K=3 layout.
			return workHarnessDir, nil
		}
	}

	startNodeContainerFnOriginal := startNodeContainerFn
	t.Cleanup(func() { startNodeContainerFn = startNodeContainerFnOriginal })
	starts := 0
	startNodeContainerFn = func(_ context.Context, _ sandboxruntime.Engine, _ sandboxruntime.NodeContainerSpec) (sandboxruntime.NodeContainerHandle, error) {
		starts++
		return sandboxruntime.NodeContainerHandle{ContainerName: "issue167-dual-root-node"}, nil
	}

	expert1 := harnessspec.HarnessConfig{Name: sandboxruntime.NodeExpert1Role}
	expert2 := harnessspec.HarnessConfig{Name: sandboxruntime.NodeExpert2Role}
	params := nodeContainerStartParams{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime:          "katacontainer",
			Image:            "ghcr.io/example/base:1",
			Network:          "bridge",
			ContainerNesting: &sandboxspec.ContainerNestingSpec{},
		},
		Platform:          harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
		HostOS:            "linux",
		HostWorkspaceDir:  workspace,
		BundleDir:         filepath.Join(sofaRO, "bundle"),
		ImportsDir:        filepath.Join(sofaRO, "imports"),
		ArtifactsDir:      filepath.Join(sofaRW, "artifacts"),
		SkillsRootDir:     filepath.Join(sofaRO, "skills"),
		WorkToolsDir:      filepath.Join(sofaRO, "tools", sandboxruntime.NodeWorkRole),
		QCToolsDir:        filepath.Join(sofaRO, "tools", sandboxruntime.NodeQCRole),
		WorkStoreDir:      filepath.Join(sofaRW, "session-store", sandboxruntime.NodeWorkRole),
		QCStoreDir:        filepath.Join(sofaRW, "session-store", sandboxruntime.NodeQCRole),
		WorkToolIPCDir:    filepath.Join(sofaRW, "tool-ipc", sandboxruntime.NodeWorkRole),
		QCToolIPCDir:      filepath.Join(sofaRW, "tool-ipc", sandboxruntime.NodeQCRole),
		QCReprosDir:       filepath.Join(sofaRW, "qc-repros"),
		PluginSocketDir:   filepath.Join(sofaRW, "plugin"),
		PreviousEpochDir:  filepath.Join(sofaRO, "prev_epoch"),
		WorkHarness:       harnessspec.HarnessConfig{Name: "work"},
		QCHarness:         &harnessspec.HarnessConfig{Name: "qc"},
		Expert1Harness:    &expert1,
		Expert1SkillsDir:  filepath.Join(sofaRO, "skills", sandboxruntime.NodeExpert1Role),
		Expert1ToolsDir:   filepath.Join(sofaRO, "tools", sandboxruntime.NodeExpert1Role),
		Expert1StoreDir:   filepath.Join(sofaRW, "session-store", sandboxruntime.NodeExpert1Role),
		Expert1ToolIPCDir: filepath.Join(sofaRW, "tool-ipc", sandboxruntime.NodeExpert1Role),
		Expert2Harness:    &expert2,
		Expert2SkillsDir:  filepath.Join(sofaRO, "skills", sandboxruntime.NodeExpert2Role),
		Expert2ToolsDir:   filepath.Join(sofaRO, "tools", sandboxruntime.NodeExpert2Role),
		Expert2StoreDir:   filepath.Join(sofaRW, "session-store", sandboxruntime.NodeExpert2Role),
		Expert2ToolIPCDir: filepath.Join(sofaRW, "tool-ipc", sandboxruntime.NodeExpert2Role),
		SofaRORootDir:     sofaRO,
		SofaRWRootDir:     sofaRW,
	}

	baseBytes := issue167RenderedMountBytesWithExperts(t, params, workHarnessDir, workHarnessDir, expert1HarnessDir, expert2HarnessDir)
	require.LessOrEqual(t, baseBytes, 2100, "dual-root K=3 Kata+nesting base layout must stay far below 4096 bytes")

	writable := make([]string, 0, 8)
	for index := 0; index < 8; index++ {
		dirName := fmt.Sprintf("generated-dir-%02d", index)
		require.NoError(t, os.MkdirAll(filepath.Join(workspace, dirName), 0o700))
		writable = append(writable, dirName+"/**")
	}
	params.WritablePaths = writable
	eightBytes := issue167RenderedMountBytesWithExperts(t, params, workHarnessDir, workHarnessDir, expert1HarnessDir, expert2HarnessDir)
	require.LessOrEqual(t, eightBytes, sandboxspec.ContainerdMountLabelByteLimit,
		"dual-root K=3 Kata+nesting layout must support at least 8 writable_paths roots: %d bytes", eightBytes)

	target, err := (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), params)
	require.NoError(t, err)
	require.NotNil(t, target)
	require.Equal(t, 1, starts)
	require.Equal(t, sandboxruntime.ContainerRWPluginDir, target.ContainerPluginDir)
	assert.Equal(t, "/.sofa/harness/h0", target.HarnessDirForRole(sandboxruntime.NodeWorkRole))
	assert.Equal(t, "/.sofa/harness/h0", target.HarnessDirForRole(sandboxruntime.NodeQCRole))
	assert.Equal(t, "/.sofa/harness/h1", target.HarnessDirForRole(sandboxruntime.NodeExpert1Role))
	assert.Equal(t, "/.sofa/harness/h2", target.HarnessDirForRole(sandboxruntime.NodeExpert2Role))
}
