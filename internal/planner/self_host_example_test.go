package planner_test

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"

	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/internal/project"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// selfHostExamplePlannedNodes is the frozen top-level node set of the self-host example
// when every boolean toggle keeps its documented `false` default. Declaring the
// after-chain blocks unconditionally keeps the plan shape stable while the toggles only
// change the resolved `after` lists.
var selfHostExamplePlannedNodes = []string{
	// infrastructure
	"source.repo",
	"sandbox.go_dev",
	"sandbox.qc_audit",
	"harness.copilot",
	"harness.agy",
	"model_provider.work",
	// ordered slice plan
	"go_tool.submit_slice_plan",
	"worker.plan_slices",
	"serialized_worker.implement_slices",
	// after-chain steps, declared unconditionally and mounted by the four toggles
	"trap.human.approve_plan",
	"trap.human.review_code",
	"action.github_pr.upsert_pr",
	"trap.human.review_pr",
	"trap.github_pr.wait_merged",
	// terminal node
	"preserve.integration_branch",
}

const (
	selfHostExampleRepoURL     = "https://github.com/lonegunmanb/sofa.git"
	selfHostExampleSlicePrompt = "Implement Slice 055 with strict TDD."

	// selfHostPlanResult is the worker.plan_slices terminate-tool output consumed by the
	// serialized_worker `for` comprehension.
	selfHostPlanResult = `{"slices":[{"name":"slice-0","prompt":"Add pkg/foo/foo.go."},{"name":"slice-1","prompt":"Add pkg/foo/bar.go on top of slice-0."}]}`
)

// planSelfHostExample plans a *copy* of examples/copilot-agy-self-host with the given
// CLI-assigned variables and returns the exported plan. Copying keeps every test case
// hermetic: project.Init writes a .sofa state directory that must never land in the repo.
func planSelfHostExample(t *testing.T, extraVars map[string]string) *plan.Plan {
	t.Helper()

	ctx := context.Background()
	repoRoot, err := os.Getwd()
	require.NoError(t, err)
	repoRoot = filepath.Clean(filepath.Join(repoRoot, "..", ".."))

	exampleDir := filepath.Join(t.TempDir(), "copilot-agy-self-host")
	require.NoError(t, copySelfHostExampleDir(t, filepath.Join(repoRoot, "examples", "copilot-agy-self-host"), exampleDir))

	stateDir := filepath.Join(t.TempDir(), ".sofa")
	require.NoError(t, project.Init(ctx, exampleDir, stateDir, project.InitOptions{}))
	proj, err := project.OpenProject(stateDir)
	require.NoError(t, err)

	loadedDir, diags, err := config.LoadDirectoryContext(ctx, proj.ConfigDirectory)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	assigned := []golden.CliFlagAssignedVariables{
		golden.NewCliFlagAssignedVariable("repo_url", strconv.Quote(selfHostExampleRepoURL)),
		golden.NewCliFlagAssignedVariable("slice_prompt", strconv.Quote(selfHostExampleSlicePrompt)),
	}
	for name, raw := range extraVars {
		assigned = append(assigned, golden.NewCliFlagAssignedVariable(name, raw))
	}

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:                  ctx,
		Directory:                proj.ConfigDirectory,
		ModulesDirectory:         proj.ModulesDirectory,
		BundlePath:               "config",
		CliFlagAssignedVariables: assigned,
	})
	require.NoError(t, cfg.Init(loadedDir.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	return exported
}

func copySelfHostExampleDir(t *testing.T, src, dst string) error {
	t.Helper()
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(src, path)
		if relErr != nil {
			return relErr
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func selfHostFindNode(t *testing.T, p *plan.Plan, addr string) plan.NodeSpec {
	t.Helper()
	for _, node := range p.Nodes() {
		if node.Address == addr {
			return node
		}
	}
	t.Fatalf("expected node %q in compiled plan", addr)
	return plan.NodeSpec{}
}

// selfHostAfterAddresses reads the frozen `after` attribute of a planned host node and
// returns the referenced block addresses in declaration order.
func selfHostAfterAddresses(t *testing.T, after cty.Value) []string {
	t.Helper()
	if after == cty.NilVal || after.IsNull() || !after.IsKnown() || after.LengthInt() == 0 {
		return nil
	}
	out := make([]string, 0, after.LengthInt())
	for _, elem := range after.AsValueSlice() {
		if !elem.Type().IsObjectType() || !elem.Type().HasAttribute("address") {
			continue
		}
		addr := elem.GetAttr("address")
		if addr.IsNull() || !addr.IsKnown() {
			continue
		}
		out = append(out, addr.AsString())
	}
	return out
}

// selfHostSliceAfterAddresses resolves the ordered after chain of every implemented slice.
func selfHostSliceAfterAddresses(t *testing.T, planned *plan.Plan) [][]string {
	t.Helper()
	evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.repo": {
				URL:       selfHostExampleRepoURL,
				Branch:    "main",
				CommitSHA: "1111111111111111111111111111111111111111",
			},
		},
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.plan_slices": {
				WorkBranch: "sofa/work/run-1/plan_slices",
				CommitSHA:  "1111111111111111111111111111111111111111",
				Result:     strPtrOf(selfHostPlanResult),
			},
		},
	}, applyeval.WithBaseDir(t.TempDir()))
	require.NoError(t, err)

	node := selfHostFindNode(t, planned, "serialized_worker.implement_slices")
	evaluated, err := applyeval.EvalSerializedWorker(
		evalCtx,
		node,
		workerspec.ResolveInheritedWorkerDefaults(evalCtx),
		applyeval.WithPlan(planned),
	)
	require.NoError(t, err)
	require.Len(t, evaluated.Workers, 2, "the example must materialize one worker per planned slice")

	chains := make([][]string, 0, len(evaluated.Workers))
	for _, slice := range evaluated.Workers {
		chains = append(chains, selfHostAfterAddresses(t, slice.Config.After))
	}
	return chains
}

func strPtrOf(s string) *string { return &s }

// selfHostAssertExactNodeSet asserts set equality between the frozen node list and the planned
// addresses, so an unexpected block joining the shipped pipeline fails instead of being silently
// accepted by a membership check.
func selfHostAssertExactNodeSet(t *testing.T, planned *plan.Plan, want []string) {
	t.Helper()

	got := make([]string, 0, len(planned.Nodes()))
	for _, node := range planned.Nodes() {
		got = append(got, node.Address)
	}
	gotSorted := append([]string(nil), got...)
	wantSorted := append([]string(nil), want...)
	sort.Strings(gotSorted)
	sort.Strings(wantSorted)

	assert.Equal(t, wantSorted, gotSorted,
		"the self-host example must plan exactly the frozen node set (no missing and no unexpected nodes)")
}

func TestSelfHostExamplePlansWithAllTogglesOff(t *testing.T) {
	t.Parallel()

	planned := planSelfHostExample(t, nil)

	selfHostAssertExactNodeSet(t, planned, selfHostExamplePlannedNodes)

	planNode := selfHostFindNode(t, planned, "worker.plan_slices")
	assert.Empty(t, selfHostAfterAddresses(t, planNode.Config.GetAttr("after")),
		"plan_human_approval defaults to false so the planning worker has no after chain")

	for _, chain := range selfHostSliceAfterAddresses(t, planned) {
		assert.Empty(t, chain, "every slice toggle defaults to false so the slice after chain is empty")
	}

	outputs := planned.Outputs()
	assert.Contains(t, outputs, "final_commit_sha")
	assert.Contains(t, outputs, "final_branch")
	assert.NotContains(t, outputs, "work_branch")
	assert.NotContains(t, outputs, "commit_sha")
	assert.NotContains(t, outputs, "slice_branches")
}

func TestSelfHostExamplePlansWithAllTogglesOn(t *testing.T) {
	t.Parallel()

	planned := planSelfHostExample(t, map[string]string{
		"plan_human_approval": "true",
		"review_before_pr":    "true",
		"enable_pr_delivery":  "true",
		"review_pr":           "true",
	})

	selfHostAssertExactNodeSet(t, planned, selfHostExamplePlannedNodes)

	planNode := selfHostFindNode(t, planned, "worker.plan_slices")
	assert.Equal(t, []string{"trap.human.approve_plan"}, selfHostAfterAddresses(t, planNode.Config.GetAttr("after")))

	wantChain := []string{
		"trap.human.review_code",
		"action.github_pr.upsert_pr",
		"trap.human.review_pr",
		"trap.github_pr.wait_merged",
	}
	chains := selfHostSliceAfterAddresses(t, planned)
	require.Len(t, chains, 2)
	for _, chain := range chains {
		assert.Equal(t, wantChain, chain)
	}
}

func TestSelfHostExampleLocalChainingOmitsPRDelivery(t *testing.T) {
	t.Parallel()

	planned := planSelfHostExample(t, map[string]string{
		"review_before_pr": "true",
	})

	chains := selfHostSliceAfterAddresses(t, planned)
	require.Len(t, chains, 2)
	for _, chain := range chains {
		assert.Equal(t, []string{"trap.human.review_code"}, chain,
			"without enable_pr_delivery slices chain locally behind the code review trap")
	}
}

// TestSelfHostExampleReviewPRRequiresPRDelivery pins that review_pr is inert on its own: the
// PR review trap only exists to gate a pull request, so switching it on while
// enable_pr_delivery keeps its default false must leave the local chain untouched.
func TestSelfHostExampleReviewPRRequiresPRDelivery(t *testing.T) {
	t.Parallel()

	planned := planSelfHostExample(t, map[string]string{
		"review_pr":           "true",
		"enable_pr_delivery":  "false",
		"review_before_pr":    "true",
		"plan_human_approval": "false",
	})

	chains := selfHostSliceAfterAddresses(t, planned)
	require.Len(t, chains, 2)
	for _, chain := range chains {
		assert.Equal(t, []string{"trap.human.review_code"}, chain,
			"review_pr=true is ignored while enable_pr_delivery is false")
		assert.NotContains(t, chain, "trap.human.review_pr")
		assert.NotContains(t, chain, "action.github_pr.upsert_pr")
		assert.NotContains(t, chain, "trap.github_pr.wait_merged")
	}
}

// TestSelfHostExamplePRDeliveryDefaultsToNoPRReview covers the complementary combination: PR
// delivery on with review_pr left at its default false.
func TestSelfHostExamplePRDeliveryDefaultsToNoPRReview(t *testing.T) {
	t.Parallel()

	planned := planSelfHostExample(t, map[string]string{
		"review_before_pr":   "true",
		"enable_pr_delivery": "true",
	})

	chains := selfHostSliceAfterAddresses(t, planned)
	require.Len(t, chains, 2)
	for _, chain := range chains {
		assert.Equal(t, []string{
			"trap.human.review_code",
			"action.github_pr.upsert_pr",
			"trap.github_pr.wait_merged",
		}, chain, "review_pr defaults to false so the PR review trap is not mounted")
	}
}
