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
		ExtraPluginPorts:    []int{ContainerExpert1PluginPort, ContainerExpert2PluginPort},
	}
}

// TestNodeContainerExpertRoleMounts migrates the slice-155 contract from the old sandbox
// runtime test: a node without experts keeps exactly the work/qc mount tree, and every expert
// adds the same five role mounts after it.
func TestNodeContainerExpertRoleMounts(t *testing.T) {
	t.Parallel()
	spec := newSofaNodeSpecFor283b(t, "linux")
	base := BuildManagedContainerSpec(spec)
	require.Len(t, base.SystemMounts, 5)
	require.Len(t, base.RoleMounts, 10, "a node container without experts keeps exactly the work/qc mounts")

	root := t.TempDir()
	spec.Expert1HarnessDir = filepath.Join(root, "expert1-harness")
	spec.Expert1SkillsDir = filepath.Join(root, "expert1-skills")
	spec.Expert1ToolsDir = filepath.Join(root, "expert1-tools")
	spec.Expert1SessionStoreDir = filepath.Join(root, "expert1-store")
	spec.Expert1ToolIPCDir = filepath.Join(root, "expert1-ipc")
	spec.Expert2HarnessDir = filepath.Join(root, "expert2-harness")
	spec.Expert2SkillsDir = filepath.Join(root, "expert2-skills")
	spec.Expert2ToolsDir = filepath.Join(root, "expert2-tools")
	spec.Expert2SessionStoreDir = filepath.Join(root, "expert2-store")
	spec.Expert2ToolIPCDir = filepath.Join(root, "expert2-ipc")

	managed := BuildManagedContainerSpec(spec)
	require.Len(t, managed.RoleMounts, 20, "each expert adds five mounts after the work/qc pairs")
	want := []sandboxruntime.BindMount{
		{Source: spec.Expert1HarnessDir, Target: sandboxruntime.ContainerHarnessDir + "/" + NodeExpert1Role, ReadOnly: true},
		{Source: spec.Expert1SkillsDir, Target: sandboxruntime.ContainerSkillsDir + "/" + NodeExpert1Role, ReadOnly: true},
		{Source: spec.Expert1ToolsDir, Target: sandboxruntime.ContainerToolsDir + "/" + NodeExpert1Role, ReadOnly: true},
		{Source: spec.Expert1SessionStoreDir, Target: sandboxruntime.ContainerSessionStoreDir + "/" + NodeExpert1Role, ReadOnly: false},
		{Source: spec.Expert1ToolIPCDir, Target: NodeExpert1ToolIPCDir, ReadOnly: false},
		{Source: spec.Expert2HarnessDir, Target: sandboxruntime.ContainerHarnessDir + "/" + NodeExpert2Role, ReadOnly: true},
		{Source: spec.Expert2SkillsDir, Target: sandboxruntime.ContainerSkillsDir + "/" + NodeExpert2Role, ReadOnly: true},
		{Source: spec.Expert2ToolsDir, Target: sandboxruntime.ContainerToolsDir + "/" + NodeExpert2Role, ReadOnly: true},
		{Source: spec.Expert2SessionStoreDir, Target: sandboxruntime.ContainerSessionStoreDir + "/" + NodeExpert2Role, ReadOnly: false},
		{Source: spec.Expert2ToolIPCDir, Target: NodeExpert2ToolIPCDir, ReadOnly: false},
	}
	require.Equal(t, want, managed.RoleMounts[10:])

	assert.Equal(t, "expert1", NodeExpert1Role)
	assert.Equal(t, "expert2", NodeExpert2Role)
	assert.Equal(t, "/.sofa/rw/tool-ipc/expert1", NodeExpert1ToolIPCDir)
	assert.Equal(t, "/.sofa/rw/tool-ipc/expert2", NodeExpert2ToolIPCDir)

	layout, err := sandboxruntime.ManagedContainerLayout(managed)
	require.NoError(t, err)
	runArgs, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	volumes := mountFlagValuesFor283b(runArgs)
	for _, mount := range want {
		assert.Contains(t, volumes, mount.FlagValue(), "the expert mount must reach the container argv")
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
			{role: NodeExpert1Role, source: filepath.Join(parent, NodeExpert1Role)},
			{role: NodeExpert2Role, source: filepath.Join(parent, NodeExpert2Role)},
		})
		assert.True(t, ok)
		assert.Equal(t, parent, got)
	})
	t.Run("non-empty siblings consolidate", func(t *testing.T) {
		t.Parallel()
		got, ok := canConsolidateRoleGroup([]roleMountEntry{
			{role: NodeWorkRole, source: filepath.Join(parent, NodeWorkRole)},
			{role: NodeQCRole, source: ""},
			{role: NodeExpert1Role, source: filepath.Join(parent, NodeExpert1Role)},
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
	consolidated.Expert1HarnessDir = filepath.Join(root, "expert1-harness")
	consolidated.Expert2HarnessDir = filepath.Join(root, "expert2-harness")
	consolidated.Expert1SessionStoreDir = filepath.Join(root, "expert1-store")
	consolidated.Expert2SessionStoreDir = filepath.Join(root, "expert2-store")
	consolidated.WorkSkillsDir = filepath.Join(root, "skills", NodeWorkRole)
	consolidated.QCSkillsDir = filepath.Join(root, "skills", NodeQCRole)
	consolidated.Expert1SkillsDir = filepath.Join(root, "skills", NodeExpert1Role)
	consolidated.Expert2SkillsDir = filepath.Join(root, "skills", NodeExpert2Role)
	consolidated.WorkToolsDir = filepath.Join(root, "tools", NodeWorkRole)
	consolidated.QCToolsDir = filepath.Join(root, "tools", NodeQCRole)
	consolidated.Expert1ToolsDir = filepath.Join(root, "tools", NodeExpert1Role)
	consolidated.Expert2ToolsDir = filepath.Join(root, "tools", NodeExpert2Role)
	consolidated.WorkToolIPCDir = filepath.Join(root, "tool-ipc", NodeWorkRole)
	consolidated.QCToolIPCDir = filepath.Join(root, "tool-ipc", NodeQCRole)
	consolidated.Expert1ToolIPCDir = filepath.Join(root, "tool-ipc", NodeExpert1Role)
	consolidated.Expert2ToolIPCDir = filepath.Join(root, "tool-ipc", NodeExpert2Role)

	consolidatedSpec := BuildManagedContainerSpec(consolidated)
	require.Len(t, consolidatedSpec.RoleMounts, 11, "four harnesses, consolidated skills/tools/tool-ipc, and four stores")
	assert.Contains(t, consolidatedSpec.RoleMounts, sandboxruntime.BindMount{Source: filepath.Join(root, "skills"), Target: sandboxruntime.ContainerSkillsDir, ReadOnly: true})
	assert.Contains(t, consolidatedSpec.RoleMounts, sandboxruntime.BindMount{Source: filepath.Join(root, "tools"), Target: sandboxruntime.ContainerToolsDir, ReadOnly: true})
	assert.Contains(t, consolidatedSpec.RoleMounts, sandboxruntime.BindMount{Source: filepath.Join(root, "tool-ipc"), Target: sandboxruntime.ContainerToolIPCDir, ReadOnly: false})

	unmerged := consolidated
	unmerged.WorkSkillsDir = filepath.Join(root, "skills-work")
	unmerged.QCSkillsDir = filepath.Join(root, "skills-qc")
	unmerged.Expert1SkillsDir = filepath.Join(root, "skills-expert1")
	unmerged.Expert2SkillsDir = filepath.Join(root, "skills-expert2")
	unmerged.WorkToolsDir = filepath.Join(root, "tools-work")
	unmerged.QCToolsDir = filepath.Join(root, "tools-qc")
	unmerged.Expert1ToolsDir = filepath.Join(root, "tools-expert1")
	unmerged.Expert2ToolsDir = filepath.Join(root, "tools-expert2")
	unmerged.WorkToolIPCDir = filepath.Join(root, "ipc-work")
	unmerged.QCToolIPCDir = filepath.Join(root, "ipc-qc")
	unmerged.Expert1ToolIPCDir = filepath.Join(root, "ipc-expert1")
	unmerged.Expert2ToolIPCDir = filepath.Join(root, "ipc-expert2")
	unmergedSpec := BuildManagedContainerSpec(unmerged)
	require.Len(t, unmergedSpec.RoleMounts, 20)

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
			params.SofaRORootDir = tc.ro
			params.SofaRWRootDir = tc.rw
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
		params.SofaRORootDir = t.TempDir()
		params.SofaRWRootDir = t.TempDir()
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
