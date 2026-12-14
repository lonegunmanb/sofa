package planner

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// trapTestHuman is a minimal valid human trap carrying every nested block shape 051a supports.
const trapTestHuman = `
trap "human" "review" {
  prompt  = "Review please"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }

  rework "revise" {
    on          = ["reject"]
    max_reworks = 2
  }
}
`

const trapTestTimer = `
trap "timer" "bake" {
  duration = "10m"
}
`

const trapTestProbe = `
trap "probe" "ci" {
  tool    = "go_tool.list"
  pass_on = ["ok"]
}
`

const trapTestGitHubPR = `
trap "github_pr" "land" {
  source    = source.project
  pr_number = 7
  pass_on   = ["merged"]
}
`

const allTrapTestKinds = trapTestHuman + trapTestTimer + trapTestProbe + trapTestGitHubPR

func trapConfigKeys() []string {
	return []string{
		"address",
		"type",
		"name",
		"timeout_nanoseconds",
		"timeout_raw",
		"pass_on",
		"reworks",
		"options",
		"prompt",
		"prompt_expr",
		"bind_sha",
		"bind_sha_expr",
		"artifacts",
		"artifacts_expr",
		"duration_nanoseconds",
		"duration_raw",
		"tool",
		"sandbox",
		"input",
		"input_expr",
		"env_refs",
		"poll_interval_nanoseconds",
		"poll_interval_raw",
		"source",
		"source_expr",
		"pr_number",
		"pr_number_expr",
		"checks_fail_fast",
		"tolerations",
		"tolerations_expr",
		"each",
	}
}

func TestPlanExportsEveryTrapTypeAsDeclarationNode(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+allTrapTestKinds)
	nodes := actionNodesByAddress(t, exported)

	for address, trapType := range map[string]string{
		"trap.human.review":   "human",
		"trap.timer.bake":     "timer",
		"trap.probe.ci":       "probe",
		"trap.github_pr.land": "github_pr",
	} {
		node, ok := nodes[address]
		require.True(t, ok, "trap %s must be exported even when no after chain references it", address)
		assert.Equal(t, "trap", node.Kind)
		assert.Equal(t, address, node.Address)
		assert.Equal(t, trapType, node.Config.GetAttr("type").AsString())
		assert.Equal(t, address, node.Config.GetAttr("address").AsString())
	}
}

func TestTrapExportConfigKeySetIsFrozen(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+allTrapTestKinds)
	nodes := actionNodesByAddress(t, exported)

	wantKeys := trapConfigKeys()
	for address, node := range nodes {
		if node.Kind != "trap" {
			continue
		}
		gotKeys := node.Config.Type().AttributeTypes()
		require.Len(t, gotKeys, len(wantKeys), "%s config key set drifted: %v", address, gotKeys)
		for _, key := range wantKeys {
			require.Contains(t, gotKeys, key, "%s config is missing key %q", address, key)
		}
	}
}

func TestTrapExportHumanConfigValues(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+trapTestHuman)
	node, ok := actionNodesByAddress(t, exported)["trap.human.review"]
	require.True(t, ok, "missing exported human trap")

	assert.Equal(t, "human", node.Config.GetAttr("type").AsString())
	assert.Equal(t, "review", node.Config.GetAttr("name").AsString())
	assert.Equal(t, "Review please", node.Config.GetAttr("prompt").AsString())
	assert.Equal(t, trapTestHumanPromptExpr(), node.Config.GetAttr("prompt_expr").AsString())

	passOn := node.Config.GetAttr("pass_on")
	assert.True(t, passOn.Type().IsListType())
	assert.Equal(t, 1, passOn.LengthInt())
	assert.Equal(t, "approve", passOn.Index(cty.NumberIntVal(0)).AsString())

	options := node.Config.GetAttr("options")
	require.Equal(t, 2, options.LengthInt())
	approve := options.Index(cty.NumberIntVal(0))
	assert.Equal(t, "approve", approve.GetAttr("id").AsString())
	assert.Equal(t, "Approve", approve.GetAttr("label").AsString())
	assert.False(t, approve.GetAttr("require_feedback").True())
	reject := options.Index(cty.NumberIntVal(1))
	assert.Equal(t, "reject", reject.GetAttr("id").AsString())
	assert.True(t, reject.GetAttr("require_feedback").True())

	reworks := node.Config.GetAttr("reworks")
	require.Equal(t, 1, reworks.LengthInt())
	rework := reworks.Index(cty.NumberIntVal(0))
	assert.Equal(t, "revise", rework.GetAttr("name").AsString())
	assert.Equal(t, 1, rework.GetAttr("on").LengthInt())
	assert.Equal(t, "reject", rework.GetAttr("on").Index(cty.NumberIntVal(0)).AsString())
	assert.Equal(t, "caller", rework.GetAttr("target").AsString())
	assert.Equal(t, "", rework.GetAttr("target_raw").AsString())
	assert.True(t, cty.NumberIntVal(2).RawEquals(rework.GetAttr("max_reworks")))
	assert.True(t, rework.GetAttr("max_reworks_set").True())

	assert.True(t, node.Config.GetAttr("timeout_nanoseconds").IsNull())
	assert.True(t, node.Config.GetAttr("duration_nanoseconds").IsNull())
	assert.True(t, node.Config.GetAttr("sandbox").IsNull())
	assert.True(t, node.Config.GetAttr("each").IsNull())
	assert.Equal(t, 0, node.Config.GetAttr("env_refs").LengthInt())
}

func trapTestHumanPromptExpr() string {
	return `"Review please"`
}

func TestTrapExportTypeSpecificConfigValues(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+allTrapTestKinds)
	nodes := actionNodesByAddress(t, exported)

	timer, ok := nodes["trap.timer.bake"]
	require.True(t, ok, "missing exported timer trap")
	assert.True(t, cty.NumberIntVal(int64(10*60*1e9)).RawEquals(timer.Config.GetAttr("duration_nanoseconds")))
	assert.Equal(t, "10m", timer.Config.GetAttr("duration_raw").AsString())
	assert.True(t, timer.Config.GetAttr("reworks").Type().IsListType())
	assert.Equal(t, 0, timer.Config.GetAttr("reworks").LengthInt())
	assert.Equal(t, 0, timer.Config.GetAttr("options").LengthInt())

	probe, ok := nodes["trap.probe.ci"]
	require.True(t, ok, "missing exported probe trap")
	assert.Equal(t, "go_tool.list", probe.Config.GetAttr("tool").AsString())
	assert.Equal(t, 1, probe.Config.GetAttr("pass_on").LengthInt())
	assert.True(t, cty.NumberIntVal(int64(60*1e9)).RawEquals(probe.Config.GetAttr("poll_interval_nanoseconds")))
	assert.Equal(t, "sandbox.go_env", probe.Config.GetAttr("sandbox").GetAttr("address").AsString())

	githubPR, ok := nodes["trap.github_pr.land"]
	require.True(t, ok, "missing exported github_pr trap")
	assert.True(t, cty.NumberIntVal(7).RawEquals(githubPR.Config.GetAttr("pr_number")))
	assert.Equal(t, "7", githubPR.Config.GetAttr("pr_number_expr").AsString())
	assert.Equal(t, "source.project", githubPR.Config.GetAttr("source").GetAttr("address").AsString())
	assert.False(t, githubPR.Config.GetAttr("checks_fail_fast").True())
}

func TestTrapPlanRoundTripsLosslessly(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+allTrapTestKinds)

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	original := actionNodesByAddress(t, exported)
	restoredNodes := actionNodesByAddress(t, restored)
	for address, node := range original {
		if node.Kind != "trap" {
			continue
		}
		restoredNode, ok := restoredNodes[address]
		require.True(t, ok, "round-trip dropped %s", address)
		assert.Equal(t, "trap", restoredNode.Kind)
		assert.True(t, node.Config.RawEquals(restoredNode.Config), "%s config changed during round-trip", address)
	}
}

func TestTrapForEachInstancesAreExportedWithKeyedAddresses(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+`
trap "human" "review" {
  for_each = { blue = "blue" }
  prompt   = "Review ${each.value}"
  pass_on  = ["approve"]

  option "approve" {
    label = "Approve"
  }
}
`)
	nodes := actionNodesByAddress(t, exported)
	node, ok := nodes["trap.human.review[blue]"]
	require.True(t, ok, "for_each trap instance must be exported with its keyed address, got %v", trapNodeAddresses(nodes))
	assert.Equal(t, "trap", node.Kind)
	assert.Equal(t, "trap.human.review[blue]", node.Config.GetAttr("address").AsString())
}

func trapNodeAddresses(nodes map[string]plan.NodeSpec) []string {
	var addresses []string
	for address, node := range nodes {
		if node.Kind == "trap" {
			addresses = append(addresses, address)
		}
	}
	return addresses
}

func TestPlanAutoBindsSingleRootSandboxToProbeTrapOnly(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+trapTestHuman+trapTestProbe+trapTestGitHubPR)
	nodes := actionNodesByAddress(t, exported)

	probe, ok := nodes["trap.probe.ci"]
	require.True(t, ok, "missing exported probe trap")
	assert.Equal(t, "sandbox.go_env", probe.Config.GetAttr("sandbox").GetAttr("address").AsString())

	for _, address := range []string{"trap.human.review", "trap.github_pr.land"} {
		node, ok := nodes[address]
		require.True(t, ok, "missing exported node %s", address)
		assert.True(t, node.Config.GetAttr("sandbox").IsNull(), "%s must never receive a sandbox default", address)
	}
}

func TestPlanErrorsWhenProbeTrapHasNoSandbox(t *testing.T) {
	t.Parallel()

	err := planActionError(t, trapTestProbe)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `trap "probe" "ci" requires a sandbox, but the root module declares no sandbox block`)
}

func TestPlanErrorsWhenProbeTrapSandboxIsAmbiguous(t *testing.T) {
	t.Parallel()

	err := planActionError(t, `
sandbox "a" {
  runtime = "podman"
  image   = "img:a"
}
sandbox "b" {
  runtime = "podman"
  image   = "img:b"
}
`+trapTestProbe)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `trap "probe" "ci" encounters multiple sandbox blocks in root module (a, b); set sandbox explicitly`)
}

func TestPlanProbeTrapExplicitSandboxWins(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, `
sandbox "dev" {
  runtime = "podman"
  image   = "img:dev"
}
sandbox "other" {
  runtime = "podman"
  image   = "img:other"
}

trap "probe" "ci" {
  tool    = "go_tool.list"
  sandbox = sandbox.other
  pass_on = ["ok"]
}
`)
	node, ok := actionNodesByAddress(t, exported)["trap.probe.ci"]
	require.True(t, ok, "missing exported probe trap")
	assert.Equal(t, "sandbox.other", node.Config.GetAttr("sandbox").GetAttr("address").AsString())
}

func TestPlanAcceptsMixedActionAndTrapAfterChains(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoTool+trapTestHuman+trapTestTimer+`
action "tool" "list_files" {
  tool = go_tool.list.id
}

worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.tool.list_files, trap.human.review, trap.timer.bake]
}

merge "integrate" {
  upstream = worker.w
  sources  = worker.w
  after    = [trap.timer.bake, action.tool.list_files]
}

dynamic_worker "impl" {
  workers = [{
    name          = "impl"
    upstream      = source.project
    model         = "gpt-5"
    system_prompt = "sys"
    after         = [trap.timer.bake, action.tool.list_files]
  }]
}
`)
	nodes := actionNodesByAddress(t, exported)

	workerAfter := nodes["worker.w"].Config.GetAttr("after")
	require.Equal(t, 3, workerAfter.LengthInt())
	assert.Equal(t, "action", workerAfter.Index(cty.NumberIntVal(0)).GetAttr("kind").AsString())
	assert.Equal(t, "trap", workerAfter.Index(cty.NumberIntVal(1)).GetAttr("kind").AsString())
	assert.Equal(t, "trap.human.review", workerAfter.Index(cty.NumberIntVal(1)).GetAttr("address").AsString())
	assert.Equal(t, "trap.timer.bake", workerAfter.Index(cty.NumberIntVal(2)).GetAttr("address").AsString())

	mergeAfter := nodes["merge.integrate"].Config.GetAttr("after")
	require.Equal(t, 2, mergeAfter.LengthInt())
	assert.Equal(t, "trap", mergeAfter.Index(cty.NumberIntVal(0)).GetAttr("kind").AsString())
	assert.Equal(t, "trap.timer.bake", mergeAfter.Index(cty.NumberIntVal(0)).GetAttr("address").AsString())

	dynamicWorkers := nodes["dynamic_worker.impl"].Config.GetAttr("workers")
	dynamicAfter := dynamicWorkers.Index(cty.NumberIntVal(0)).GetAttr("after")
	require.Equal(t, 2, dynamicAfter.LengthInt())
	assert.Equal(t, "trap.timer.bake", dynamicAfter.Index(cty.NumberIntVal(0)).GetAttr("address").AsString())
}

func TestPlanAcceptsTrapAfterStepReadingEarlierOutputs(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoTool+`
action "tool" "list_files" {
  tool = go_tool.list.id
}

trap "timer" "bake" {
  duration = "1m"
}

trap "human" "review" {
  prompt  = "Review ${action.tool.list_files.result} after ${trap.timer.bake.completed_at}"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }
}

worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.tool.list_files, trap.timer.bake, trap.human.review]
}
`)
	workerAfter := actionNodesByAddress(t, exported)["worker.w"].Config.GetAttr("after")
	require.Equal(t, 3, workerAfter.LengthInt())
	assert.Equal(t, "trap.human.review", workerAfter.Index(cty.NumberIntVal(2)).GetAttr("address").AsString())
}

func TestPlanRejectsTrapAfterStepReadingLaterTrapOutput(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+`
trap "timer" "bake" {
  duration = "1m"
}

trap "human" "review" {
  prompt  = "Review ${trap.timer.bake.completed_at}"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }
}

worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [trap.human.review, trap.timer.bake]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `worker "w" after element 0 (trap.human.review) reads trap.timer.bake output, but trap.timer.bake is declared later at position 1`)
}

func TestPlanRejectsTrapAfterStepReadingItsOwnOutput(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+`
trap "human" "review" {
  prompt  = "Outcome was ${trap.human.review.outcome}"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }
}

worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [trap.human.review]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `worker "w" after element 0 (trap.human.review) reads its own trap.human.review output`)
}

func TestPlanRejectsTrapAfterStepReadingUnlistedTrapOutput(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+`
trap "timer" "bake" {
  duration = "1m"
}

trap "human" "review" {
  prompt  = "Review ${trap.timer.bake.completed_at}"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }
}

worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [trap.human.review]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `reads trap.timer.bake output, but trap.timer.bake is not listed in the same after list`)
}

func TestPlanRejectsTrapOutputReadOutsideAfter(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+trapTestHuman+`
worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "see ${trap.human.review.outcome}"
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `worker "w" system_prompt reads trap.human.review output outside after`)
	assert.Contains(t, err.Error(), "trap runtime outputs may only be read by a block listed later in the same after list")
}

func TestPlanAcceptsWorkerMountedTrapReworkDefaultingToCaller(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+trapTestHuman+`
worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [trap.human.review]
}
`)
	reworks := actionNodesByAddress(t, exported)["trap.human.review"].Config.GetAttr("reworks")
	require.Equal(t, 1, reworks.LengthInt())
	assert.Equal(t, "caller", reworks.Index(cty.NumberIntVal(0)).GetAttr("target").AsString())
}

func TestPlanRejectsMergeMountedTrapReworkDefaultingToCaller(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+trapTestHuman+`
worker "impl" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
}

merge "integrate" {
  upstream = worker.impl
  sources  = worker.impl
  after    = [trap.human.review]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `trap trap.human.review rework "revise" is mounted on merge.integrate and must declare an explicit target = worker.<name>`)
	assert.Contains(t, err.Error(), "rework targets may only default to caller on worker or dynamic_worker hosts")
}

func TestPlanAcceptsMergeMountedTrapReworkWithAncestorTarget(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+`
worker "impl" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
}

trap "human" "review" {
  prompt  = "Review please"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label = "Reject"
  }

  rework "revise" {
    on     = ["reject"]
    target = worker.impl
  }
}

merge "integrate" {
  upstream = worker.impl
  sources  = worker.impl
  after    = [trap.human.review]
}
`)
	reworks := actionNodesByAddress(t, exported)["trap.human.review"].Config.GetAttr("reworks")
	require.Equal(t, 1, reworks.LengthInt())
	assert.Equal(t, "worker.impl", reworks.Index(cty.NumberIntVal(0)).GetAttr("target").AsString())
}

func TestPlanRejectsMergeMountedTrapReworkWithUnknownTarget(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+`
worker "impl" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
}

trap "human" "review" {
  prompt  = "Review please"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label = "Reject"
  }

  rework "revise" {
    on     = ["reject"]
    target = worker.other
  }
}

merge "integrate" {
  upstream = worker.impl
  sources  = worker.impl
  after    = [trap.human.review]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `trap trap.human.review rework "revise": trap rework target worker.other is not a positive ancestor of merge.integrate`)
	assert.Contains(t, err.Error(), `worker merge.integrate fallback target worker.other does not exist`)
}

func TestPlanRejectsWorkerMountedTrapReworkWithUnknownTarget(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+`
worker "impl" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
}

trap "human" "review" {
  prompt  = "Review please"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label = "Reject"
  }

  rework "revise" {
    on     = ["reject"]
    target = worker.other
  }
}

worker "w" {
  upstream      = worker.impl
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [trap.human.review]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `trap trap.human.review rework "revise": trap rework target worker.other is not a positive ancestor of worker.w`)
	assert.Contains(t, err.Error(), `worker worker.w fallback target worker.other does not exist`)
}

func TestPlanAcceptsWorkerMountedTrapReworkWithAncestorTarget(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+`
worker "impl" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
}

trap "human" "review" {
  prompt  = "Review please"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label = "Reject"
  }

  rework "revise" {
    on     = ["reject"]
    target = worker.impl
  }
}

worker "w" {
  upstream      = worker.impl
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [trap.human.review]
}
`)
	rework := actionNodesByAddress(t, exported)["trap.human.review"].Config.GetAttr("reworks").Index(cty.NumberIntVal(0))
	assert.Equal(t, "worker.impl", rework.GetAttr("target").AsString())
	assert.Equal(t, "worker.impl", rework.GetAttr("target_raw").AsString())
}

func TestPlanAcceptsDynamicWorkerMountedTrapReworkDefaultingToCaller(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+trapTestHuman+`
dynamic_worker "impl" {
  workers = [{
    name          = "impl"
    upstream      = source.project
    model         = "gpt-5"
    system_prompt = "sys"
    after         = [trap.human.review]
  }]
}
`)
	reworks := actionNodesByAddress(t, exported)["trap.human.review"].Config.GetAttr("reworks")
	require.Equal(t, 1, reworks.LengthInt())
	assert.Equal(t, "caller", reworks.Index(cty.NumberIntVal(0)).GetAttr("target").AsString())
}

// TestTrapProbeEnvRefsReachPollTrapConfig is the cross-boundary regression test for the planner
// export / applyeval read contract: `env_refs` is exported as a `cty.MapVal`, so EvalPollTrapConfig
// must read a map and never silently drop every configured environment reference.
func TestTrapProbeEnvRefsReachPollTrapConfig(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+`
trap "probe" "gate" {
  tool    = "go_tool.list"
  pass_on = ["ok"]

  env_refs = {
    GITHUB_TOKEN = "SOFA_GITHUB_TOKEN"
  }
}
`)
	node, ok := actionNodesByAddress(t, exported)["trap.probe.gate"]
	require.True(t, ok, "missing exported probe trap")

	envRefs := node.Config.GetAttr("env_refs")
	require.True(t, envRefs.Type().IsMapType(),
		"planner must export env_refs as a map, got %v", envRefs.Type())
	require.Equal(t, 1, envRefs.LengthInt())

	ctx, err := applyeval.BuildEvalContext(exported, applyeval.RuntimeState{})
	require.NoError(t, err)

	cfg, err := applyeval.EvalPollTrapConfig(ctx, applyeval.PollTrapEvalInput{
		Planned: node,
		Step:    applyeval.AfterStepSpec{Index: 0, Kind: "trap", Address: "trap.probe.gate"},
		Caller:  applyeval.CallerState{Kind: "worker", Name: "build"},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"GITHUB_TOKEN": "SOFA_GITHUB_TOKEN"}, cfg.EnvRefs,
		"poll trap config must carry every planner-exported env ref")
}

func TestPlanTrapExportsTolerations(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, `
sandbox "dev" {
  runtime = "podman"
  image   = "img:dev"
}

trap "probe" "ci" {
  tool        = "go_tool.list"
  sandbox     = sandbox.dev
  pass_on     = ["ok"]
  tolerations = ["upgrading", "canary", "upgrading"]
}

trap "github_pr" "land" {
  source      = { address = "source.project", kind = "source" }
  pr_number   = 7
  pass_on     = ["merged"]
  tolerations = [trap.probe.ci.outcome]
}
`)
	byAddr := actionNodesByAddress(t, exported)

	probeNode := byAddr["trap.probe.ci"]
	require.True(t, probeNode.Config.GetAttr("tolerations").Type().IsListType())
	assert.Equal(t, []string{"canary", "upgrading"}, stringList(t, probeNode.Config.GetAttr("tolerations")))
	assert.Contains(t, probeNode.Config.GetAttr("tolerations_expr").AsString(), "upgrading")

	prNode := byAddr["trap.github_pr.land"]
	assert.Empty(t, stringList(t, prNode.Config.GetAttr("tolerations")))
	assert.Equal(t, "[trap.probe.ci.outcome]", prNode.Config.GetAttr("tolerations_expr").AsString())
}
