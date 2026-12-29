package runner

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	arbitratorspec "github.com/lonegunmanb/sofa/internal/arbitrator/spec"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	configpkg "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	plan "github.com/lonegunmanb/sofa/internal/plan"
	planner "github.com/lonegunmanb/sofa/internal/planner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const (
	stage16WritableRoots           = 8
	stage16OverBudgetWritableRoots = 11
	stage16HarnessSlots            = 3
	stage16PrevEpochContent        = "epoch-two-prev-epoch-content"
	stage16PrevEpochSHA            = "1111111111111111111111111111111111111111"
)

func stage16ShortTempBase(t *testing.T, prefix string) string {
	t.Helper()
	candidates := []string{"/tmp", ".", os.TempDir()}
	if goruntime.GOOS == "windows" {
		candidates = []string{".", os.TempDir()}
	}
	for _, root := range candidates {
		base, err := os.MkdirTemp(root, prefix)
		if err != nil {
			continue
		}
		abs, absErr := filepath.Abs(base)
		if absErr != nil {
			_ = os.RemoveAll(base)
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(abs) })
		return abs
	}
	t.Fatal("create controlled short stage16 fixture base")
	return ""
}

func stage16WritablePathsFor(count int) []string {
	paths := make([]string, 0, count)
	for index := 0; index < count; index++ {
		paths = append(paths, fmt.Sprintf("out%02d/**", index))
	}
	return paths
}

func stage16WritablePaths() []string { return stage16WritablePathsFor(stage16WritableRoots) }

func stage16CreateWorkspace(t *testing.T, workspace string, writablePaths []string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o700))
	for _, raw := range writablePaths {
		top := strings.TrimSuffix(strings.SplitN(raw, "/", 2)[0], "/")
		require.NoError(t, os.MkdirAll(filepath.Join(workspace, top), 0o700))
	}
}

func stage16AssertPathPerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	if goruntime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	require.NoError(t, err, path)
	assert.Equal(t, want, info.Mode().Perm(), path)
}

func stage16NerdctlTOML(t *testing.T, base string) {
	t.Helper()
	toml := filepath.Join(base, "nerdctl.toml")
	require.NoError(t, os.WriteFile(toml, []byte(
		"data_root = \"/var/lib/nerdctl\"\nnamespace = \"default\"\n",
	), 0o600))
	t.Setenv("NERDCTL_TOML", toml)
	t.Setenv("CONTAINERD_ADDRESS", "")
	t.Setenv("CONTAINERD_NAMESPACE", "")
}

func stage16PlanSource(runtimeName string, writable []string, threeHarnesses bool) string {
	quoted := make([]string, 0, len(writable))
	for _, path := range writable {
		quoted = append(quoted, fmt.Sprintf("%q", path))
	}
	harnessBlocks := `harness "work" {}
harness "expert1" {}
harness "expert2" {}`
	expert1, expert2 := "harness.expert1", "harness.expert2"
	if !threeHarnesses {
		harnessBlocks = `harness "work" {}`
		expert1, expert2 = "harness.work", "harness.work"
	}
	return fmt.Sprintf(`
source "project" {
  url    = "https://github.com/example/project.git"
  branch = "main"
}
sandbox "env" {
  runtime          = %q
  image            = "golang:1.27"
  network          = "bridge"
  container_nesting {}
}
%s
model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}
arbitrator "duo_review" "default" {
  expert1 {
    harness = %s
    model   = "expert-model-1"
  }
  expert2 {
    harness = %s
    model   = "expert-model-2"
  }
}
worker "work" {
  upstream       = { source = source.project, ref = "main" }
  sandbox        = sandbox.env
  harness        = harness.work
  model_provider = model_provider.openai
  model          = "test-model"
  system_prompt  = "do work"
  writable_paths = [%s]
  qc {
    criteria   = { correctness = "ok" }
    arbitrator = arbitrator.duo_review.default
  }
}
`, runtimeName, harnessBlocks, expert1, expert2, strings.Join(quoted, ", "))
}

func stage16RunPlanner(t *testing.T, source string) (*plan.Plan, error) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.sofa.hcl"), []byte(source), 0o644))
	loaded, diags, err := configpkg.LoadDirectoryContext(t.Context(), dir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: t.Context(), Directory: dir})
	require.NoError(t, cfg.Init(loaded.Blocks))
	if err := cfg.RunPlan(); err != nil {
		return nil, err
	}
	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	return exported, nil
}

func stage16PlanWorker(t *testing.T, exported *plan.Plan) plan.NodeSpec {
	t.Helper()
	for _, node := range exported.Nodes() {
		if node.Kind == "worker" {
			return node
		}
	}
	t.Fatal("planner export has no worker node")
	return plan.NodeSpec{}
}

func stage16PlanHarnessAddress(value cty.Value) string {
	if value == cty.NilVal || value.IsNull() || !value.IsKnown() {
		return ""
	}
	if !value.Type().IsObjectType() || !value.Type().HasAttribute("address") {
		return ""
	}
	address := value.GetAttr("address")
	if address.IsNull() || !address.IsKnown() || address.Type() != cty.String {
		return ""
	}
	return address.AsString()
}

func stage16PlanHarnessCount(_ *testing.T, worker plan.NodeSpec) int {
	seen := make(map[string]struct{}, 4)
	add := func(value cty.Value) {
		if address := stage16PlanHarnessAddress(value); address != "" {
			seen[address] = struct{}{}
		}
	}
	add(worker.Config.GetAttr("harness"))
	if qc := worker.Config.GetAttr("qc"); !qc.IsNull() {
		add(qc.GetAttr("harness"))
		if arb := qc.GetAttr("arbitrator_config"); !arb.IsNull() {
			add(arb.GetAttr("expert1").GetAttr("harness"))
			add(arb.GetAttr("expert2").GetAttr("harness"))
		}
	}
	return len(seen)
}

func stage16PlanWritablePaths(t *testing.T, worker plan.NodeSpec) []string {
	t.Helper()
	value := worker.Config.GetAttr("writable_paths")
	require.False(t, value.IsNull())
	paths := make([]string, 0, value.LengthInt())
	for index := 0; index < value.LengthInt(); index++ {
		paths = append(paths, value.Index(cty.NumberIntVal(int64(index))).AsString())
	}
	return paths
}

func stage16PlanHasNesting(exported *plan.Plan) bool {
	for _, node := range exported.Nodes() {
		if node.Kind == "sandbox" {
			return !node.Config.GetAttr("container_nesting").IsNull()
		}
	}
	return false
}

func stage16PlanBudget(t *testing.T, runtimeName, driver string, exported *plan.Plan) sandboxspec.MountBudget {
	t.Helper()
	worker := stage16PlanWorker(t, exported)
	writable := stage16PlanWritablePaths(t, worker)
	opts := sandboxspec.DualRootMountBudgetOptions{
		DistinctHarnesses:   stage16PlanHarnessCount(t, worker),
		HasContainerNesting: stage16PlanHasNesting(exported),
	}
	require.Equal(t, stage16WritableRoots, len(writable))
	require.Equal(t, stage16HarnessSlots, opts.DistinctHarnesses)
	require.True(t, opts.HasContainerNesting)
	require.NoError(t, sandboxspec.ValidateDualRootNerdctlMountBudgetForDriver(runtimeName, driver, nil, writable, 0, opts))
	return sandboxspec.DualRootNerdctlMountBudgetForDriver(runtimeName, driver, nil, writable, 0, opts)
}

type stage16PreviousEpochGit struct {
	git.Adapter
}

func (g *stage16PreviousEpochGit) PrepareWorkspace(_ context.Context, _, branch, _, destDir string, _ git.AuthConfig) error {
	if err := os.MkdirAll(filepath.Join(destDir, ".git"), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(destDir, ".git", "HEAD"), []byte("ref: refs/heads/"+branch+"\n"), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(destDir, "prev-epoch.txt"), []byte(stage16PrevEpochContent), 0o644)
}

type stage16BudgetCase struct {
	cfg         runConfig
	req         NodeExecutionRequest
	roots       *runRoots
	params      nodeContainerStartParams
	workHarness string
	qcHarness   string
	expert1     string
	expert2     string
	captured    []sandboxruntime.ManagedContainerSpec
}

func stage16FixtureDir(t *testing.T, path string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(path, 0o700))
	return path
}

func newStage16BudgetCase(t *testing.T, runtimeName, base string) *stage16BudgetCase {
	t.Helper()
	writable := stage16WritablePaths()
	tc := &stage16BudgetCase{
		cfg: runConfig{
			hostOS:      "linux",
			workHarness: harnessspec.HarnessConfig{Name: "work"},
			workSandbox: sandboxspec.SandboxConfig{
				Runtime: runtimeName,
				Image:   "golang:1.27",
				Network: "bridge",
				ContainerNesting: &sandboxspec.ContainerNestingSpec{
					Runtime:        "docker",
					Image:          sandboxspec.DefaultNestedDockerImage,
					Privileged:     true,
					StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
				},
			},
			duo: &arbitratorspec.DuoReviewConfig{},
		},
		req: NodeExecutionRequest{
			RunID:     "stage16-budget-run",
			NodeAddr:  "worker.stage16",
			Epoch:     2,
			TempRoot:  base,
			BundleDir: filepath.Join(base, "bundle"),
			Worker:    workerspec.Config{WritablePaths: writable},
			PreviousBaselineCheckpoints: []checkpoint.CheckpointRecord{{
				Seq: 7, Epoch: 1, Branch: "ckpt-prev", BaseSHA: stage16PrevEpochSHA,
				InitialSHA: stage16PrevEpochSHA, FinalSHA: stage16PrevEpochSHA,
				Status: checkpoint.StatusComplete,
			}},
		},
	}
	require.NoError(t, os.MkdirAll(filepath.Join(tc.req.BundleDir, "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tc.req.BundleDir, "config", "worker.hcl"), []byte("# bundle\n"), 0o644))
	tc.workHarness = stage16FixtureDir(t, filepath.Join(base, "h-work"))
	tc.qcHarness = stage16FixtureDir(t, filepath.Join(base, "h-qc"))
	tc.expert1 = stage16FixtureDir(t, filepath.Join(base, "h-expert"))
	tc.expert2 = tc.expert1
	tc.installStubs(t)
	tc.prepareRoots(t)
	return tc
}

func (tc *stage16BudgetCase) installStubs(t *testing.T) {
	t.Helper()
	origPrepare := prepareNodeHarnessDir
	t.Cleanup(func() { prepareNodeHarnessDir = origPrepare })
	prepareNodeHarnessDir = func(_ context.Context, cfg harnessspec.HarnessConfig, _ harnessinstaller.Platform, _ harnessinstaller.ResolveOptions) (string, error) {
		switch cfg.Name {
		case "qc":
			return tc.qcHarness, nil
		case "expert1":
			return tc.expert1, nil
		case "expert2":
			return tc.expert2, nil
		default:
			return tc.workHarness, nil
		}
	}
	origStart := startNodeContainerFn
	t.Cleanup(func() { startNodeContainerFn = origStart })
	startNodeContainerFn = func(_ context.Context, _ sandboxruntime.Engine, spec sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
		tc.captured = append(tc.captured, spec)
		return sandboxruntime.ManagedContainerHandle{ContainerName: "stage16-node"}, nil
	}
}

func stage16StagePreviousEpoch(t *testing.T, st *runState, roots *runRoots) {
	t.Helper()
	runner := &WorkerRunner{deps: WorkerRunnerDeps{GitAdapter: &stage16PreviousEpochGit{}}}
	ref := runner.preparePreviousEpochReferenceTo(t.Context(), st.req, roots.execRoot, roots.previousEpochDir)
	require.NotNil(t, ref)
	assert.Equal(t, uint64(7), ref.Seq)
	assert.Equal(t, roots.previousEpochDir, filepath.Dir(ref.WorkspaceDir))
	assert.Equal(t, filepath.Join(roots.sofaRORoot, "prev_epoch"), filepath.Dir(ref.WorkspaceDir))
	st.req.PreviousEpochReference = ref
	content, err := os.ReadFile(filepath.Join(roots.previousEpochDir, "workspace", "prev-epoch.txt"))
	require.NoError(t, err)
	assert.Equal(t, stage16PrevEpochContent, string(content))
}

func (tc *stage16BudgetCase) prepareRoots(t *testing.T) {
	t.Helper()
	tc.roots = computeRunRoots(tc.req, &tc.cfg)
	t.Cleanup(tc.roots.clearContainerMountSources)
	require.NoError(t, createRunRootDirs(tc.roots, &tc.cfg))
	stage16CreateWorkspace(t, tc.roots.workspaceDir, tc.req.Worker.WritablePaths)
	st := &runState{
		cfg:              tc.cfg,
		req:              tc.req,
		roots:            *tc.roots,
		workWorkspaceDir: tc.roots.workspaceDir,
		workPlatform:     harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
	}
	require.NoError(t, stageRunBundle(st))
	stage16StagePreviousEpoch(t, st, tc.roots)
	qc := harnessspec.HarnessConfig{Name: "qc"}
	expert1 := &resolvedDuoReviewExpert{Harness: harnessspec.HarnessConfig{Name: "expert1"}}
	expert2 := &resolvedDuoReviewExpert{Harness: harnessspec.HarnessConfig{Name: "expert2"}}
	tc.params = st.nodeContainerStartParams(&qc, expert1, expert2)
	stage16AssertPreviousEpochMount(t, tc.params.PreviousEpochDir, tc.roots.previousEpochDir)
}

func stage16AssertPreviousEpochMount(t *testing.T, mountedDir, stagedDir string) {
	t.Helper()
	require.NotEmpty(t, mountedDir)
	resolvedMounted, err := filepath.EvalSymlinks(mountedDir)
	require.NoError(t, err, mountedDir)
	resolvedStaged, err := filepath.EvalSymlinks(stagedDir)
	require.NoError(t, err, stagedDir)
	assert.Equal(t, resolvedStaged, resolvedMounted)
	content, err := os.ReadFile(filepath.Join(mountedDir, "workspace", "prev-epoch.txt"))
	require.NoError(t, err, mountedDir)
	assert.Equal(t, stage16PrevEpochContent, string(content))
}

func stage16LaunchDescriptors(t *testing.T, tc *stage16BudgetCase, runtimeName string) (sandboxruntime.ManagedContainerSpec, []sandboxspec.MountDescriptor, sandboxspec.MountBudget) {
	t.Helper()
	target, err := (&WorkerRunner{}).startNodeContainerForEpoch(t.Context(), tc.params)
	require.NoError(t, err)
	require.NotNil(t, target)
	require.Len(t, tc.captured, 1)
	spec := tc.captured[0]
	descriptors, err := sandboxruntime.ManagedContainerMountDescriptors(spec, "")
	require.NoError(t, err)
	require.NoError(t, sandboxspec.ValidateRenderedNerdctlMountBudgetForDriver(runtimeName, spec.Sandbox.Driver, descriptors))
	budget := sandboxspec.RenderedNerdctlMountBudgetForDriver(runtimeName, spec.Sandbox.Driver, descriptors)
	return spec, descriptors, budget
}

func stage16ExpectedMountModes(runtimeName string) map[string]bool {
	expected := map[string]bool{
		sandboxruntime.ContainerSofaRORoot:         true,
		sandboxruntime.ContainerSofaRWRoot:         false,
		sandboxruntime.ContainerHarnessDir + "/h0": true,
		sandboxruntime.ContainerHarnessDir + "/h1": true,
		sandboxruntime.ContainerHarnessDir + "/h2": true,
		"/workspace":      true,
		"/workspace/.git": true,
		"/tmp":            false,
	}
	for index := 0; index < stage16WritableRoots; index++ {
		expected[fmt.Sprintf("/workspace/out%02d", index)] = false
	}
	if runtimeName == sandboxspec.NerdctlRuntime {
		expected["/.sofa/engine"] = false
	}
	return expected
}

func stage16AssertLaunchDescriptors(t *testing.T, runtimeName string, tc *stage16BudgetCase, descriptors []sandboxspec.MountDescriptor) {
	t.Helper()
	byTarget := make(map[string]sandboxspec.MountDescriptor, len(descriptors))
	for _, descriptor := range descriptors {
		_, duplicate := byTarget[descriptor.Target]
		assert.False(t, duplicate, "duplicate mount target %s", descriptor.Target)
		byTarget[descriptor.Target] = descriptor
	}
	expected := stage16ExpectedMountModes(runtimeName)
	require.Len(t, byTarget, len(expected))
	for target, wantReadOnly := range expected {
		descriptor, ok := byTarget[target]
		require.True(t, ok, "missing required mount target %s", target)
		assert.Equal(t, wantReadOnly, descriptor.ReadOnly, target)
	}
	assert.Equal(t, tc.roots.sofaRORoot, byTarget[sandboxruntime.ContainerSofaRORoot].Source)
	assert.Equal(t, tc.roots.sofaRWRoot, byTarget[sandboxruntime.ContainerSofaRWRoot].Source)
	stage16AssertWritableDescriptors(t, tc, byTarget)
	stage16AssertHarnessDescriptors(t, tc, byTarget)
	stage16AssertVolumeDescriptors(t, runtimeName, byTarget)
	for target := range byTarget {
		assert.NotContains(t, target, "prev_epoch")
		assert.NotContains(t, target, "prev-epoch")
	}
}

func stage16AssertWritableDescriptors(t *testing.T, tc *stage16BudgetCase, byTarget map[string]sandboxspec.MountDescriptor) {
	t.Helper()
	assert.Equal(t, tc.roots.workspaceDir, byTarget["/workspace"].Source)
	assert.Equal(t, filepath.Join(tc.roots.workspaceDir, ".git"), byTarget["/workspace/.git"].Source)
	for index := 0; index < stage16WritableRoots; index++ {
		name := fmt.Sprintf("out%02d", index)
		descriptor := byTarget["/workspace/"+name]
		assert.False(t, descriptor.ReadOnly, name)
		assert.False(t, descriptor.Volume, name)
		assert.Equal(t, filepath.Join(tc.roots.workspaceDir, name), descriptor.Source, name)
	}
}

func stage16AssertHarnessDescriptors(t *testing.T, tc *stage16BudgetCase, byTarget map[string]sandboxspec.MountDescriptor) {
	t.Helper()
	want := map[string]bool{tc.workHarness: true, tc.qcHarness: true, tc.expert1: true}
	require.Len(t, want, stage16HarnessSlots)
	seen := make(map[string]int, stage16HarnessSlots)
	for index := 0; index < stage16HarnessSlots; index++ {
		target := fmt.Sprintf("/.sofa/harness/h%d", index)
		descriptor, ok := byTarget[target]
		require.True(t, ok, "missing harness slot %s", target)
		assert.True(t, descriptor.ReadOnly, target)
		assert.False(t, descriptor.Volume, target)
		assert.True(t, want[descriptor.Source], "unexpected harness source %s", descriptor.Source)
		seen[descriptor.Source]++
	}
	for source := range want {
		assert.Equal(t, 1, seen[source], "harness source %s must be mounted exactly once", source)
	}
}

func stage16AssertVolumeDescriptors(t *testing.T, runtimeName string, byTarget map[string]sandboxspec.MountDescriptor) {
	t.Helper()
	want := map[string]bool{"/tmp": true}
	if runtimeName == sandboxspec.NerdctlRuntime {
		want["/.sofa/engine"] = true
	}
	seen := make(map[string]bool, len(want))
	for _, descriptor := range byTarget {
		if !descriptor.Volume {
			continue
		}
		seen[descriptor.Target] = true
		assert.NotEmpty(t, descriptor.VolumeName, descriptor.Target)
	}
	assert.Equal(t, want, seen, "runtime-specific named volumes")
}

func stage16AssertBudgetClosure(t *testing.T, runtimeName string) {
	t.Helper()
	exported, err := stage16RunPlanner(t, stage16PlanSource(runtimeName, stage16WritablePaths(), true))
	require.NoError(t, err)
	base := stage16ShortTempBase(t, "s16b-")
	stage16NerdctlTOML(t, base)
	tc := newStage16BudgetCase(t, runtimeName, base)
	planBudget := stage16PlanBudget(t, runtimeName, tc.params.Sandbox.Driver, exported)
	spec, descriptors, runtimeBudget := stage16LaunchDescriptors(t, tc, runtimeName)
	require.Len(t, spec.SystemMounts, 2)
	assert.Equal(t, tc.roots.sofaRORoot, spec.SystemMounts[0].Source)
	stage16AssertPreviousEpochMount(t, filepath.Join(spec.SystemMounts[0].Source, "prev_epoch"), tc.roots.previousEpochDir)
	stagedContent, err := os.ReadFile(filepath.Join(tc.roots.sofaRORoot, "prev_epoch", "workspace", "prev-epoch.txt"))
	require.NoError(t, err)
	assert.Equal(t, stage16PrevEpochContent, string(stagedContent))
	stage16AssertLaunchDescriptors(t, runtimeName, tc, descriptors)
	assert.Equal(t, planBudget.MountCount, runtimeBudget.MountCount,
		"plan/runtime mount closure (QC repros live inside the RW root)")
	assert.LessOrEqual(t, planBudget.LabelBytes, sandboxspec.ContainerdMountLabelByteLimit)
	assert.LessOrEqual(t, runtimeBudget.LabelBytes, sandboxspec.ContainerdMountLabelByteLimit)
	assert.GreaterOrEqual(t, planBudget.LabelBytes, runtimeBudget.LabelBytes,
		"planner model must conservatively bound the rendered mount label")
}

func TestStage16DualRootBudgetClosureKataDuoPrevEpochNesting(t *testing.T) {
	for _, runtimeName := range []string{sandboxspec.KataRuntime, sandboxspec.NerdctlRuntime} {
		t.Run(runtimeName, func(t *testing.T) { stage16AssertBudgetClosure(t, runtimeName) })
	}
}

func TestStage16DualRootBudgetClosureWithLongTempParent(t *testing.T) {
	base := t.TempDir()
	pad := 60 - len(base) - 1
	if pad < 16 {
		pad = 16
	}
	parent := filepath.Join(base, strings.Repeat("x", pad))
	require.NoError(t, os.MkdirAll(parent, 0o700))
	require.GreaterOrEqual(t, len(parent), 60)
	t.Setenv("TMPDIR", parent)
	t.Setenv("TMP", parent)
	t.Setenv("TEMP", parent)
	for _, runtimeName := range []string{sandboxspec.KataRuntime, sandboxspec.NerdctlRuntime} {
		t.Run(runtimeName, func(t *testing.T) { stage16AssertBudgetClosure(t, runtimeName) })
	}
}

func TestStage16DualRootPlannerRejectsOverBudgetThreeHarnessFixture(t *testing.T) {
	for _, runtimeName := range []string{sandboxspec.KataRuntime, sandboxspec.NerdctlRuntime} {
		t.Run(runtimeName, func(t *testing.T) {
			_, err := stage16RunPlanner(t, stage16PlanSource(runtimeName, stage16WritablePathsFor(stage16OverBudgetWritableRoots), true))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "nerdctl/mounts")
			assert.Contains(t, err.Error(), runtimeName)
			_, controlErr := stage16RunPlanner(t, stage16PlanSource(runtimeName, stage16WritablePathsFor(stage16OverBudgetWritableRoots), false))
			require.NoError(t, controlErr, "one-harness control must fit, proving the planner derived three harnesses")
		})
	}
}

func TestStage16DualRootHostPermissionChainAndTLSKeyIsolation(t *testing.T) {
	cfg := &runConfig{
		workIsHost: false,
		hostOS:     "linux",
		duo:        &arbitratorspec.DuoReviewConfig{},
	}
	req := NodeExecutionRequest{
		RunID:    "stage16-perm-run",
		NodeAddr: "worker.perm",
		Epoch:    1,
		TempRoot: t.TempDir(),
	}
	roots := computeRunRoots(req, cfg)
	t.Cleanup(roots.clearContainerMountSources)
	require.NoError(t, createRunRootDirs(roots, cfg))

	stage16AssertPathPerm(t, roots.execRoot, 0o700)
	stage16AssertPathPerm(t, roots.sofaRORoot, 0o755)
	stage16AssertPathPerm(t, roots.sofaRWRoot, 0o755)
	for _, dir := range []string{
		roots.toolIPCRoot,
		roots.workToolIPCDir,
		roots.qcToolIPCDir,
		roots.expert1Paths.ToolIPCDir,
		roots.expert2Paths.ToolIPCDir,
	} {
		stage16AssertPathPerm(t, dir, 0o711)
	}
	stage16AssertPathPerm(t, roots.qcReprosDir, 0o777)

	for _, dir := range []string{
		filepath.Join(roots.sofaRORoot, "bundle"),
		filepath.Join(roots.sofaRORoot, "imports"),
		filepath.Join(roots.sofaRORoot, "skills"),
		filepath.Join(roots.sofaRORoot, "tools"),
		filepath.Join(roots.sofaRORoot, "prev_epoch"),
		filepath.Join(roots.sofaRWRoot, "artifacts"),
		filepath.Join(roots.sofaRWRoot, "qc-repros"),
		filepath.Join(roots.sofaRWRoot, "session-store"),
		filepath.Join(roots.sofaRWRoot, "tool-ipc"),
		filepath.Join(roots.sofaRWRoot, "plugin"),
	} {
		info, err := os.Stat(dir)
		require.NoError(t, err, dir)
		assert.True(t, info.IsDir(), dir)
	}

	stage16AssertEngineTLSIsolation(t, roots.sofaRORoot, t.TempDir())
}

func stage16AssertEngineTLSIsolation(t *testing.T, sofaRORoot, tempRoot string) {
	t.Helper()
	bundle, err := sandboxruntime.PrepareSidecarTLSBundle(tempRoot)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(bundle.OuterHostDir) })

	dest := filepath.Join(sofaRORoot, "engine-tls")
	require.NoError(t, bundle.StageClientCerts(dest))
	stage16AssertPathPerm(t, dest, 0o711)

	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	assert.ElementsMatch(t, []string{"ca.pem", "cert.pem", "key.pem"}, names)

	for _, forbidden := range []string{"server-key.pem", "probe-key.pem", "server-cert.pem", "probe-cert.pem"} {
		_, statErr := os.Stat(filepath.Join(dest, forbidden))
		assert.True(t, os.IsNotExist(statErr), "%s must never be staged into sofa-ro/engine-tls", forbidden)
	}
	serverKey := stage16FindFileContent(t, bundle.OuterHostDir, "server-key.pem")
	probeKey := stage16FindFileContent(t, bundle.OuterHostDir, "probe-key.pem")
	require.NotEmpty(t, serverKey)
	require.NotEmpty(t, probeKey)
	for _, name := range names {
		staged, readErr := os.ReadFile(filepath.Join(dest, name))
		require.NoError(t, readErr)
		assert.False(t, string(staged) == serverKey, "server private key leaked into %s", name)
		assert.False(t, string(staged) == probeKey, "probe private key leaked into %s", name)
	}
}

func stage16FindFileContent(t *testing.T, root, name string) string {
	t.Helper()
	var content string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Name() != name {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		content = string(data)
		return nil
	})
	require.NoError(t, err)
	return content
}

func TestStage16DualRootDeduplicatedHarnessMountsAndPluginGuard(t *testing.T) {
	root := t.TempDir()
	dirA := filepath.Join(root, "plugins", "a")
	dirB := filepath.Join(root, "plugins", "b")
	dirC := filepath.Join(root, "plugins", "c")
	for _, dir := range []string{dirA, dirB, dirC} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}

	mounts, byRole, err := sandboxruntime.DeduplicateHarnessMounts([]sandboxruntime.RoleHarnessInput{
		{Role: NodeWorkRole, HostDir: dirA},
		{Role: NodeQCRole, HostDir: dirA + string(filepath.Separator) + "."},
		{Role: NodeExpert1Role, HostDir: dirB},
		{Role: NodeExpert2Role, HostDir: dirC},
	})
	require.NoError(t, err)
	require.Len(t, mounts, 3)
	want := []struct{ source, target string }{
		{source: filepath.Clean(dirA), target: "/.sofa/harness/h0"},
		{source: filepath.Clean(dirB), target: "/.sofa/harness/h1"},
		{source: filepath.Clean(dirC), target: "/.sofa/harness/h2"},
	}
	for index, item := range want {
		assert.Equal(t, item.source, mounts[index].Source)
		assert.Equal(t, item.target, mounts[index].Target)
		assert.True(t, mounts[index].ReadOnly, item.target)
	}
	assert.Equal(t, "/.sofa/harness/h0", byRole[NodeWorkRole])
	assert.Equal(t, "/.sofa/harness/h0", byRole[NodeQCRole])
	assert.Equal(t, "/.sofa/harness/h1", byRole[NodeExpert1Role])
	assert.Equal(t, "/.sofa/harness/h2", byRole[NodeExpert2Role])

	spec := BuildManagedContainerSpec(SofaNodeContainerSpec{
		Sandbox:           sandboxspec.SandboxConfig{Runtime: sandboxspec.DockerRuntime, Image: "golang:1.27", Network: "bridge"},
		HostOS:            "linux",
		ContainerName:     "stage16-harness-node",
		HostWorkspaceDir:  root,
		WorkHarnessDir:    dirA,
		QCHarnessDir:      dirA,
		Expert1HarnessDir: dirB,
		Expert2HarnessDir: dirC,
		SofaRORootDir:     filepath.Join(root, "sofa-ro"),
		SofaRWRootDir:     filepath.Join(root, "sofa-rw"),
	})
	layout, err := sandboxruntime.ManagedContainerLayout(spec)
	require.NoError(t, err)
	require.Len(t, layout.RoleMounts, 3)
	for index, item := range want {
		assert.Equal(t, item.source, filepath.Clean(layout.RoleMounts[index].Source))
		assert.Equal(t, item.target, layout.RoleMounts[index].Target)
		assert.True(t, layout.RoleMounts[index].ReadOnly, item.target)
	}
	require.Len(t, layout.Args, 2)
	assert.Equal(t, "-c", layout.Args[0])
	assert.Equal(t, map[string]string{
		"artifacts":  "rw/artifacts",
		"imports":    "ro/imports",
		"bundle":     "ro/bundle",
		"qc-repros":  "rw/qc-repros",
		"prev_epoch": "ro/prev_epoch",
	}, layout.ExtraSymlinks)
	assert.Contains(t, layout.Args[1], "trap 'exit 0' TERM INT;")
	assert.Contains(t, layout.Args[1], "qc-repros:rw/qc-repros")
	assert.Contains(t, layout.Args[1], "ln -sfn")

	descriptors, err := sandboxruntime.ManagedContainerMountDescriptors(spec, "")
	require.NoError(t, err)
	stage16AssertRenderedHarnessDescriptors(t, descriptors, dirA, dirB, dirC)
	stage16AssertPluginHarnessDetectors(t)
}

func stage16AssertRenderedHarnessDescriptors(t *testing.T, descriptors []sandboxspec.MountDescriptor, dirs ...string) {
	t.Helper()
	seen := make(map[string]bool, stage16HarnessSlots)
	for _, descriptor := range descriptors {
		if !strings.HasPrefix(descriptor.Target, "/.sofa/harness/") {
			continue
		}
		assert.True(t, descriptor.ReadOnly, descriptor.Target)
		assert.False(t, descriptor.Volume, descriptor.Target)
		assert.True(t, seen[descriptor.Target] == false, "duplicate harness target %s", descriptor.Target)
		seen[descriptor.Target] = true
	}
	require.Len(t, seen, stage16HarnessSlots)
	for index, dir := range dirs {
		descriptor, ok := stage16DescriptorForTarget(descriptors, fmt.Sprintf("/.sofa/harness/h%d", index))
		require.True(t, ok)
		assert.Equal(t, filepath.Clean(dir), descriptor.Source)
	}
}

func stage16DescriptorForTarget(descriptors []sandboxspec.MountDescriptor, target string) (sandboxspec.MountDescriptor, bool) {
	for _, descriptor := range descriptors {
		if descriptor.Target == target {
			return descriptor, true
		}
	}
	return sandboxspec.MountDescriptor{}, false
}

func stage16AssertPluginHarnessDetectors(t *testing.T) {
	t.Helper()
	serverDir := filepath.Join("..", "..", "..", "plugins", "sofa-harness-codex", "internal", "server")
	stage16AssertCodexHarnessDetector(t, filepath.Join(serverDir, "env.go"), filepath.Join(serverDir, "auth.go"))
	stage16AssertClaudeHarnessDetector(t, filepath.Join("..", "..", "..", "plugins", "sofa-harness-claude", "src", "sofa_harness_claude", "auth.py"))
}

func stage16AssertCodexHarnessDetector(t *testing.T, envPath, authPath string) {
	t.Helper()
	require.FileExists(t, envPath)
	require.FileExists(t, authPath)
	envFile, err := parser.ParseFile(token.NewFileSet(), envPath, nil, 0)
	require.NoError(t, err)
	foundMarker := false
	for _, decl := range envFile.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok || len(valueSpec.Names) != 1 || valueSpec.Names[0].Name != "containerMarker" || len(valueSpec.Values) != 1 {
				continue
			}
			literal, ok := valueSpec.Values[0].(*ast.BasicLit)
			if ok && literal.Kind == token.STRING && literal.Value == `"/.sofa/harness"` {
				foundMarker = true
			}
		}
	}
	assert.True(t, foundMarker, "codex plugin must define containerMarker = \"/.sofa/harness\"")
	authFile, err := parser.ParseFile(token.NewFileSet(), authPath, nil, 0)
	require.NoError(t, err)
	body := stage16GoFuncBody(authFile, "detectContainer")
	require.NotNil(t, body, "codex plugin must retain detectContainer")
	require.NotEmpty(t, body.List)
	assert.True(t, stage16ASTMarkerStatIf(body.List[0]), "detectContainer must first return true when containerMarker exists")
}

func stage16GoFuncBody(file *ast.File, name string) *ast.BlockStmt {
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == name {
			return fn.Body
		}
	}
	return nil
}

func stage16ASTMarkerStatIf(stmt ast.Stmt) bool {
	ifStmt, ok := stmt.(*ast.IfStmt)
	if !ok || ifStmt.Init == nil || ifStmt.Cond == nil {
		return false
	}
	assign, ok := ifStmt.Init.(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != 2 || len(assign.Rhs) != 1 {
		return false
	}
	ignored, ok := assign.Lhs[0].(*ast.Ident)
	if !ok || ignored.Name != "_" {
		return false
	}
	errIdent, ok := assign.Lhs[1].(*ast.Ident)
	if !ok || errIdent.Name != "err" {
		return false
	}
	call, ok := assign.Rhs[0].(*ast.CallExpr)
	if !ok || len(call.Args) != 1 || !stage16ASTSelector(call.Fun, "os", "Stat") {
		return false
	}
	arg, ok := call.Args[0].(*ast.Ident)
	if !ok || arg.Name != "containerMarker" {
		return false
	}
	condition, ok := ifStmt.Cond.(*ast.BinaryExpr)
	if !ok || condition.Op != token.EQL {
		return false
	}
	x, xOK := condition.X.(*ast.Ident)
	y, yOK := condition.Y.(*ast.Ident)
	return xOK && yOK && x.Name == "err" && y.Name == "nil" && stage16ASTReturnsTrue(ifStmt.Body)
}

func stage16ASTSelector(expr ast.Expr, pkg, name string) bool {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != name {
		return false
	}
	ident, ok := selector.X.(*ast.Ident)
	return ok && ident.Name == pkg
}

func stage16ASTReturnsTrue(body *ast.BlockStmt) bool {
	if len(body.List) != 1 {
		return false
	}
	returnStmt, ok := body.List[0].(*ast.ReturnStmt)
	if !ok || len(returnStmt.Results) != 1 {
		return false
	}
	ident, ok := returnStmt.Results[0].(*ast.Ident)
	return ok && ident.Name == "true"
}

func stage16AssertClaudeHarnessDetector(t *testing.T, path string) {
	t.Helper()
	require.FileExists(t, path)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), `CONTAINER_HARNESS_MARKER = Path("/.sofa/harness")`)
	block := stage16PythonFunctionBlock(t, string(data), "default_is_container")
	assert.Contains(t, block, "marker: Path = CONTAINER_HARNESS_MARKER")
	markerIndex := strings.Index(block, "if marker.exists():")
	require.GreaterOrEqual(t, markerIndex, 0, "default_is_container must check marker.exists()")
	assert.Contains(t, block[markerIndex:], "return True", "marker-only detection must return true")
}

func stage16PythonFunctionBlock(t *testing.T, source, name string) string {
	t.Helper()
	lines := strings.Split(source, "\n")
	start := -1
	for index, line := range lines {
		if strings.HasPrefix(line, "def "+name+"(") {
			start = index
			break
		}
	}
	require.GreaterOrEqual(t, start, 0, "missing python function %s", name)
	var block []string
	inSignature := true
	for index := start; index < len(lines); index++ {
		line := lines[index]
		if !inSignature && index > start && line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			break
		}
		block = append(block, line)
		trimmed := strings.TrimSpace(line)
		if inSignature && strings.HasSuffix(trimmed, ":") && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			inSignature = false
		}
	}
	return strings.Join(block, "\n")
}
