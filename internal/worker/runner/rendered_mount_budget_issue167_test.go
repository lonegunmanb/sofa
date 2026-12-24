package runner

import (
	"context"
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
	base, err := os.MkdirTemp("", "i167-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	execRoot := issue167ExactLengthDir(t, filepath.Join(base, "e"), 130)
	workspace := filepath.Join(execRoot, "workspace")
	require.Len(t, workspace, 140)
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
		Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.NerdctlRuntime, Image: "golang:1.27"},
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
		PluginSocketDir:  filepath.Join(execRoot, "plugin-sock"),
		WorkHarness:      harnessspec.HarnessConfig{Name: "work"},
		QCHarness:        &harnessspec.HarnessConfig{Name: "qc"},
	}

	require.Equal(t, 3974, issue167RenderedMountBytes(t, params, workHarnessDir, qcHarnessDir))

	expanded := params
	expanded.WritablePaths = []string{"src/**", "generated/report.txt"}
	require.Equal(t, 4228, issue167RenderedMountBytes(t, expanded, workHarnessDir, qcHarnessDir))

	_, err = (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), expanded)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writable_paths")
	assert.Contains(t, err.Error(), "mount budget")
	assert.Contains(t, err.Error(), sandboxspec.ContainerdNerdctlMountsLabelKey)
	assert.Contains(t, err.Error(), "4096")
	assert.Zero(t, starts, "the rejected grant expansion must never reach the container engine")

	target, err := (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), params)
	require.NoError(t, err)
	require.NotNil(t, target)
	assert.Equal(t, 1, starts, "the fitting control layout must still start")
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

// TestIssue167_RenderedMountBudgetIncludesOptionalRoleAndPreviousEpochMounts pins QC-001's
// optional-mount gap: the exact rendered budget must charge conditional previous-epoch data and
// duo_review expert role mounts, not just the fixed work/qc system list. A resumed grant expansion
// that pushes such a layout past containerd's 4096-byte label is rejected before the container
// engine starts while the fitting control still starts.
func TestIssue167_RenderedMountBudgetIncludesOptionalRoleAndPreviousEpochMounts(t *testing.T) {
	base, err := os.MkdirTemp("", "i167opt-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(base) })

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
		Sandbox:           sandboxspec.SandboxConfig{Runtime: sandboxspec.NerdctlRuntime, Image: "golang:1.27"},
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
	spec := newNodeContainerSpec(params, workHarnessDir, qcHarnessDir, params.PluginSocketDir, false, expert1HarnessDir, expert2HarnessDir)
	descriptors, err := sandboxruntime.NodeContainerMountDescriptors(spec, "")
	require.NoError(t, err)
	budget := sandboxspec.RenderedNerdctlMountBudgetForDriver(params.Sandbox.Runtime, params.Sandbox.Driver, descriptors)
	return budget.LabelBytes
}
