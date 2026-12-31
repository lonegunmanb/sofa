package runner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newSofaNodeSpecFor283b(t *testing.T, hostOS string) SofaNodeContainerSpec {
	t.Helper()
	workspace := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	root := t.TempDir()
	return SofaNodeContainerSpec{
		Sandbox:             sandboxspec.SandboxConfig{Runtime: sandboxspec.PodmanRuntime, Image: "alpine:3.20", Network: "bridge"},
		HostOS:              hostOS,
		ContainerName:       "sofa-node-283b",
		HostWorkspaceDir:    workspace,
		BundleDir:           filepath.Join(root, "bundle"),
		ImportsDir:          filepath.Join(root, "imports"),
		ArtifactsDir:        filepath.Join(root, "artifacts"),
		PreviousEpochDir:    filepath.Join(root, "prev-epoch"),
		QCReprosDir:         filepath.Join(root, "qc-repros"),
		WorkHarnessDir:      filepath.Join(root, "work-harness"),
		QCHarnessDir:        filepath.Join(root, "qc-harness"),
		WorkSkillsDir:       filepath.Join(root, "work-skills"),
		QCSkillsDir:         filepath.Join(root, "qc-skills"),
		WorkToolsDir:        filepath.Join(root, "work-tools"),
		QCToolsDir:          filepath.Join(root, "qc-tools"),
		WorkSessionStoreDir: filepath.Join(root, "work-store"),
		QCSessionStoreDir:   filepath.Join(root, "qc-store"),
		WorkToolIPCDir:      filepath.Join(root, "work-ipc"),
		QCToolIPCDir:        filepath.Join(root, "qc-ipc"),
		PluginSocketDir:     filepath.Join(root, "plugin-sock"),
	}
}

func TestNodeContainerWorkQCRoleMounts(t *testing.T) {
	t.Parallel()
	spec := newSofaNodeSpecFor283b(t, "linux")
	managed := BuildManagedContainerSpec(spec)
	require.Len(t, managed.SystemMounts, 5)
	require.Len(t, managed.RoleMounts, 10, "a node container keeps exactly the work/qc mounts")
	want := []sandboxruntime.BindMount{
		{Source: spec.WorkHarnessDir, Target: sandboxruntime.ContainerHarnessDir + "/" + NodeWorkRole, ReadOnly: true},
		{Source: spec.QCHarnessDir, Target: sandboxruntime.ContainerHarnessDir + "/" + NodeQCRole, ReadOnly: true},
		{Source: spec.WorkSkillsDir, Target: sandboxruntime.ContainerSkillsDir + "/" + NodeWorkRole, ReadOnly: true},
		{Source: spec.QCSkillsDir, Target: sandboxruntime.ContainerSkillsDir + "/" + NodeQCRole, ReadOnly: true},
		{Source: spec.WorkToolsDir, Target: sandboxruntime.ContainerToolsDir + "/" + NodeWorkRole, ReadOnly: true},
		{Source: spec.QCToolsDir, Target: sandboxruntime.ContainerToolsDir + "/" + NodeQCRole, ReadOnly: true},
		{Source: spec.WorkSessionStoreDir, Target: sandboxruntime.ContainerSessionStoreDir + "/" + NodeWorkRole, ReadOnly: false},
		{Source: spec.QCSessionStoreDir, Target: sandboxruntime.ContainerSessionStoreDir + "/" + NodeQCRole, ReadOnly: false},
		{Source: spec.WorkToolIPCDir, Target: NodeWorkToolIPCDir, ReadOnly: false},
		{Source: spec.QCToolIPCDir, Target: NodeQCToolIPCDir, ReadOnly: false},
	}
	require.Equal(t, want, managed.RoleMounts)

	layout, err := sandboxruntime.ManagedContainerLayout(managed)
	require.NoError(t, err)
	runArgs, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	volumes := mountFlagValuesFor283b(runArgs)
	for _, mount := range want {
		assert.Contains(t, volumes, mount.FlagValue(), "each role mount must reach the container argv")
	}
}

func mountFlagValuesFor283b(args []string) []string {
	values := make([]string, 0, len(args)/2)
	for index := 0; index+1 < len(args); index++ {
		if args[index] == "-v" || args[index] == "--volume" {
			values = append(values, args[index+1])
		}
	}
	return values
}

func TestCanConsolidateRoleGroup(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	t.Run("sibling roles consolidate", func(t *testing.T) {
		t.Parallel()
		got, ok := canConsolidateRoleGroup([]roleMountEntry{
			{role: NodeWorkRole, source: filepath.Join(parent, NodeWorkRole)},
			{role: NodeQCRole, source: filepath.Join(parent, NodeQCRole)},
			{role: "helper", source: filepath.Join(parent, "helper")},
		})
		assert.True(t, ok)
		assert.Equal(t, parent, got)
	})
	t.Run("non-empty siblings consolidate", func(t *testing.T) {
		t.Parallel()
		got, ok := canConsolidateRoleGroup([]roleMountEntry{
			{role: NodeWorkRole, source: filepath.Join(parent, NodeWorkRole)},
			{role: NodeQCRole, source: ""},
			{role: "helper", source: filepath.Join(parent, "helper")},
		})
		assert.True(t, ok)
		assert.Equal(t, parent, got)
	})
	t.Run("single role does not consolidate", func(t *testing.T) {
		t.Parallel()
		_, ok := canConsolidateRoleGroup([]roleMountEntry{{role: NodeWorkRole, source: filepath.Join(parent, NodeWorkRole)}})
		assert.False(t, ok)
	})
	t.Run("different parents do not consolidate", func(t *testing.T) {
		t.Parallel()
		_, ok := canConsolidateRoleGroup([]roleMountEntry{
			{role: NodeWorkRole, source: filepath.Join(parent, "a", NodeWorkRole)},
			{role: NodeQCRole, source: filepath.Join(parent, "b", NodeQCRole)},
		})
		assert.False(t, ok)
	})
	t.Run("non-role basename does not consolidate", func(t *testing.T) {
		t.Parallel()
		_, ok := canConsolidateRoleGroup([]roleMountEntry{
			{role: NodeWorkRole, source: filepath.Join(parent, "work-extra")},
			{role: NodeQCRole, source: filepath.Join(parent, NodeQCRole)},
		})
		assert.False(t, ok)
	})
}

func TestBuildSofaNodeContainerMountsConsolidationAndBudget(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	consolidated := newSofaNodeSpecFor283b(t, "linux")
	consolidated.Sandbox.Runtime = sandboxspec.KataRuntime
	consolidated.Sandbox.ContainerNesting = &sandboxspec.ContainerNestingSpec{
		Runtime:        "docker",
		Image:          "docker:27-dind",
		Privileged:     true,
		StartupTimeout: "60s",
	}
	consolidated.PublishPluginPort = true
	consolidated.PluginSocketDir = ""
	consolidated.WorkSkillsDir = filepath.Join(root, "skills", NodeWorkRole)
	consolidated.QCSkillsDir = filepath.Join(root, "skills", NodeQCRole)
	consolidated.WorkToolsDir = filepath.Join(root, "tools", NodeWorkRole)
	consolidated.QCToolsDir = filepath.Join(root, "tools", NodeQCRole)
	consolidated.WorkToolIPCDir = filepath.Join(root, "tool-ipc", NodeWorkRole)
	consolidated.QCToolIPCDir = filepath.Join(root, "tool-ipc", NodeQCRole)

	consolidatedSpec := BuildManagedContainerSpec(consolidated)
	require.Len(t, consolidatedSpec.RoleMounts, 7, "two harnesses, consolidated skills/tools/tool-ipc, and two stores")
	assert.Contains(t, consolidatedSpec.RoleMounts, sandboxruntime.BindMount{Source: filepath.Join(root, "skills"), Target: sandboxruntime.ContainerSkillsDir, ReadOnly: true})
	assert.Contains(t, consolidatedSpec.RoleMounts, sandboxruntime.BindMount{Source: filepath.Join(root, "tools"), Target: sandboxruntime.ContainerToolsDir, ReadOnly: true})
	assert.Contains(t, consolidatedSpec.RoleMounts, sandboxruntime.BindMount{Source: filepath.Join(root, "tool-ipc"), Target: sandboxruntime.ContainerToolIPCDir, ReadOnly: false})

	unmerged := consolidated
	unmerged.WorkSkillsDir = filepath.Join(root, "skills-work")
	unmerged.QCSkillsDir = filepath.Join(root, "skills-qc")
	unmerged.WorkToolsDir = filepath.Join(root, "tools-work")
	unmerged.QCToolsDir = filepath.Join(root, "tools-qc")
	unmerged.WorkToolIPCDir = filepath.Join(root, "ipc-work")
	unmerged.QCToolIPCDir = filepath.Join(root, "ipc-qc")
	unmergedSpec := BuildManagedContainerSpec(unmerged)
	require.Len(t, unmergedSpec.RoleMounts, 10)

	consolidatedDescriptors, err := sandboxruntime.ManagedContainerMountDescriptors(consolidatedSpec, "")
	require.NoError(t, err)
	unmergedDescriptors, err := sandboxruntime.ManagedContainerMountDescriptors(unmergedSpec, "")
	require.NoError(t, err)
	consolidatedBudget := sandboxspec.RenderedNerdctlMountBudgetForDriver(sandboxspec.KataRuntime, "", consolidatedDescriptors)
	unmergedBudget := sandboxspec.RenderedNerdctlMountBudgetForDriver(sandboxspec.KataRuntime, "", unmergedDescriptors)
	assert.Less(t, consolidatedBudget.LabelBytes, unmergedBudget.LabelBytes, "consolidation must not increase the nerdctl/mounts label")
	assert.LessOrEqual(t, consolidatedBudget.LabelBytes, sandboxspec.ContainerdMountLabelByteLimit)
	require.NoError(t, sandboxspec.ValidateRenderedNerdctlMountBudgetForDriver(sandboxspec.KataRuntime, "", consolidatedDescriptors))
}

func TestQC283bPartialSofaRootsFailsBeforeEngineStart(t *testing.T) {
	workspace := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	udsDir := t.TempDir()
	harnessDir := t.TempDir()

	origPrepare := prepareNodeHarnessDir
	t.Cleanup(func() { prepareNodeHarnessDir = origPrepare })
	prepareNodeHarnessDir = func(context.Context, harnessspec.HarnessConfig, harnessinstaller.Platform, harnessinstaller.ResolveOptions) (string, error) {
		return harnessDir, nil
	}
	origStart := startNodeContainerFn
	t.Cleanup(func() { startNodeContainerFn = origStart })
	starts := 0
	captured := make([]sandboxruntime.ManagedContainerSpec, 0, 2)
	startNodeContainerFn = func(_ context.Context, _ sandboxruntime.Engine, spec sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
		starts++
		captured = append(captured, spec)
		return sandboxruntime.ManagedContainerHandle{ContainerName: "sofa-node-qc283b"}, nil
	}

	baseParams := func() nodeContainerStartParams {
		return nodeContainerStartParams{
			Sandbox:          sandboxspec.SandboxConfig{Runtime: sandboxspec.PodmanRuntime, Image: "alpine:3.20", Network: "none"},
			HostOS:           "linux",
			HostWorkspaceDir: workspace,
			PluginSocketDir:  udsDir,
			WorkHarness:      harnessspec.HarnessConfig{Name: "work"},
		}
	}

	for _, tc := range []struct {
		name string
		ro   string
		rw   string
	}{
		{name: "only RO root", ro: t.TempDir()},
		{name: "only RW root", rw: t.TempDir()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := baseParams()
			params.NibRORootDir = tc.ro
			params.NibRWRootDir = tc.rw
			_, err := (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), params)
			require.ErrorContains(t, err, "dual-root")
			assert.Zero(t, starts, "a half-configured dual-root pair must fail before any engine start")
		})
	}

	t.Run("legacy mode with neither root", func(t *testing.T) {
		params := baseParams()
		target, err := (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), params)
		require.NoError(t, err)
		require.NotNil(t, target)
		assert.Equal(t, 1, starts)
		assert.False(t, target.DualRoot)
		assert.Equal(t, sandboxruntime.ContainerPluginDirForRoot("/.sofa"), target.ContainerPluginDir)
		require.Len(t, captured, 1)
		assert.False(t, captured[0].DualRootLayout)
	})

	t.Run("Stage 16 mode with both roots", func(t *testing.T) {
		params := baseParams()
		params.NibRORootDir = t.TempDir()
		params.NibRWRootDir = t.TempDir()
		target, err := (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), params)
		require.NoError(t, err)
		require.NotNil(t, target)
		assert.Equal(t, 2, starts)
		assert.True(t, target.DualRoot)
		assert.Equal(t, sandboxruntime.ContainerRWPluginDir, target.ContainerPluginDir)
		require.Len(t, captured, 2)
		assert.True(t, captured[1].DualRootLayout)
		require.Len(t, captured[1].SystemMounts, 2)
	})
}
