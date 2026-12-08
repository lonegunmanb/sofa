package planner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/golden"
	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

var _ actionspec.ToolRegistry = (*SofaConfig)(nil)

func exportActionPlan(t *testing.T, source string) *plan.Plan {
	t.Helper()

	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "main.sofa.hcl"), source)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(ExportOptions{})
	require.NoError(t, err)
	return exported
}

func actionNodesByAddress(t *testing.T, exported *plan.Plan) map[string]plan.NodeSpec {
	t.Helper()

	byAddr := make(map[string]plan.NodeSpec, len(exported.Nodes()))
	for _, node := range exported.Nodes() {
		byAddr[node.Address] = node
	}
	return byAddr
}

func TestPlanAcceptsActionBlocks(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, `
sandbox "dev" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}
`+actionTestGoTool+`
action "tool" "list_files" {
  tool    = go_tool.list.id
  timeout = "5m"
}

action "git_push" "push" {
  env_refs = { GITHUB_TOKEN = "SOFA_GITHUB_TOKEN" }
  config {
    from = "main"
    into = "release"
  }
}

action "github_pr" "open" {
  config {
    title = "Release"
  }
}
`)
	byAddr := actionNodesByAddress(t, exported)
	actionCount := 0
	for _, node := range byAddr {
		if node.Kind == "action" {
			actionCount++
		}
	}
	require.Equal(t, 3, actionCount)

	for address, actionType := range map[string]string{
		"action.tool.list_files": "tool",
		"action.git_push.push":   "git_push",
		"action.github_pr.open":  "github_pr",
	} {
		node, ok := byAddr[address]
		require.True(t, ok, "missing exported node %s", address)
		assert.Equal(t, "action", node.Kind)
		assert.Equal(t, actionType, node.Config.GetAttr("type").AsString())
		if address == "action.tool.list_files" {
			assert.False(t, node.Config.GetAttr("has_config").True())
			assert.Empty(t, node.Config.GetAttr("config_expr").AsString())
			continue
		}
		assert.True(t, node.Config.GetAttr("has_config").True(), "%s must record its config block", address)
		assert.NotEmpty(t, node.Config.GetAttr("config_expr").AsString(), "%s must persist config_expr", address)
	}

	toolNode := byAddr["action.tool.list_files"]
	assert.Contains(t, toolNode.Config.GetAttr("tool_id").AsString(), "tool_go_tool_list_")
	assert.True(t, cty.NumberIntVal(int64(5*60*1e9)).RawEquals(toolNode.Config.GetAttr("timeout_nanoseconds")))
	assert.Equal(t, "5m", toolNode.Config.GetAttr("timeout_raw").AsString())

	pushNode := byAddr["action.git_push.push"]
	assert.Equal(t, "SOFA_GITHUB_TOKEN", pushNode.Config.GetAttr("env_refs").Index(cty.StringVal("GITHUB_TOKEN")).AsString())
	assert.False(t, pushNode.Config.GetAttr("has_retry").True())
	assert.Contains(t, pushNode.Config.GetAttr("config_expr").AsString(), "from")
	assert.Contains(t, pushNode.Config.GetAttr("config_expr").AsString(), "into")
}

func TestPlanActionNodeKindAndAddress(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, `
action "git_push" "push" {
  config {
    into = "release"
  }
}
`)
	nodes := exported.Nodes()
	require.Len(t, nodes, 1)

	node := nodes[0]
	assert.Equal(t, "action", node.Kind)
	assert.Equal(t, "action.git_push.push", node.Address)
	assert.Equal(t, "action.git_push.push", node.CanonicalAddress)
	assert.Equal(t, "git_push", node.Config.GetAttr("type").AsString())
	assert.Equal(t, "push", node.Config.GetAttr("name").AsString())
}

func TestPlanActionForEachIndexAddress(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, `
action "git_push" "push" {
  for_each = {
    main    = "main"
    release = "release"
  }
}
`)
	byAddr := actionNodesByAddress(t, exported)
	require.Len(t, byAddr, 2)
	for _, address := range []string{"action.git_push.push[main]", "action.git_push.push[release]"} {
		node, ok := byAddr[address]
		require.True(t, ok, "missing indexed action node %s", address)
		assert.Equal(t, "action", node.Kind)
		assert.True(t, node.Config.GetAttr("each").Type().IsObjectType())
	}
}

func TestPlanActionToolSandboxReferenceRoundTrip(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, `
sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}
`+actionTestGoTool+`
action "tool" "list_files" {
  tool    = go_tool.list.id
  sandbox = sandbox.go_env
}
`)

	node, ok := actionNodesByAddress(t, exported)["action.tool.list_files"]
	require.True(t, ok, "missing exported action tool node")

	sandbox := node.Config.GetAttr("sandbox")
	require.False(t, sandbox.IsNull(), "sandbox reference must be exported")
	require.Equal(t, "sandbox.go_env", sandbox.GetAttr("address").AsString())
	require.Equal(t, "sandbox", sandbox.GetAttr("kind").AsString())
	require.Equal(t, "podman", sandbox.GetAttr("runtime").AsString())

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	restoredNode, ok := actionNodesByAddress(t, restored)["action.tool.list_files"]
	require.True(t, ok, "round-trip dropped action.tool.list_files")
	assert.True(t, node.Config.RawEquals(restoredNode.Config), "sandbox reference changed during round-trip")
}

func TestPlanActionToolRejectsInvalidSandbox(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "main.sofa.hcl"), `
action "tool" "list_files" {
  tool    = "go_tool.list"
  sandbox = "sandbox.go_env"
}
`)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	err := cfg.RunPlan()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "action sandbox must reference a sandbox object")
}

func TestPlanActionRoundTripLossless(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, `
sandbox "dev" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}
`+actionTestGoToolWithPath+`
action "tool" "list_files" {
  tool = go_tool.list.id
  retry {
    lifecycle_retries = 3
  }
  config {
    path = "docs"
  }
}

action "github_pr" "open" {
  for_each = { main = "main" }
  config {
    title = "Release"
  }
}
`)

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	original := actionNodesByAddress(t, exported)
	restoredNodes := actionNodesByAddress(t, restored)
	require.Len(t, restoredNodes, len(original))

	for address, node := range original {
		restoredNode, ok := restoredNodes[address]
		require.True(t, ok, "round-trip dropped %s", address)
		assert.Equal(t, node.Kind, restoredNode.Kind)
		assert.Equal(t, node.CanonicalAddress, restoredNode.CanonicalAddress)
		assert.ElementsMatch(t, node.Dependencies, restoredNode.Dependencies)
		assert.True(t, node.Config.RawEquals(restoredNode.Config), "config of %s changed during round-trip", address)
	}

	reEncoded, err := plan.Marshal(restored)
	require.NoError(t, err)
	assert.Equal(t, string(encoded), string(reEncoded))
}

// actionTestGoTool is a minimal registered tool used by tool-action fixtures. Its empty
// Input object means no `config {}` block is required; its Output is a string.
const actionTestGoTool = `
go_tool "list" {
  description = "List files"
  source      = <<-GO
    import "context"

    type Input struct{}

    type Output string

    func Invoke(ctx context.Context, in Input) (ToolResponse[Output], error) {
      out := Output("ok")
      return ToolResponse[Output]{Accepted: true, Output: &out}, nil
    }
  GO
}
`

// planActionError plans source and returns the first error, whether it is raised while
// injecting module defaults, while decoding blocks, or while planning.
// actionTestGoToolWithPath is a registered tool whose input is a single required string,
// used to exercise `config {}` round-tripping.
const actionTestGoToolWithPath = `
go_tool "list" {
  description = "List files"
  source      = <<-GO
    import "context"

    type Input struct {
      Path string ` + "`json:\"path\"`" + `
    }

    type Output string

    func Invoke(ctx context.Context, in Input) (ToolResponse[Output], error) {
      out := Output("ok")
      return ToolResponse[Output]{Accepted: true, Output: &out}, nil
    }
  GO
}
`

func planActionError(t *testing.T, source string) error {
	t.Helper()

	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "main.sofa.hcl"), source)
	cfg := newTestPlanner(t, dir, nil)
	loaded, diags, err := config.LoadDirectoryContext(context.Background(), dir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	if err := cfg.Init(loaded.Blocks); err != nil {
		return err
	}
	return cfg.RunPlan()
}

func TestPlanAutoBindsSingleRootSandboxToToolAction(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, `
sandbox "dev" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}
`+actionTestGoTool+`
action "tool" "list_files" {
  tool = go_tool.list.id
}
`)

	node, ok := actionNodesByAddress(t, exported)["action.tool.list_files"]
	require.True(t, ok, "missing exported action tool node")

	sandbox := node.Config.GetAttr("sandbox")
	require.False(t, sandbox.IsNull(), "sandbox must be auto-bound")
	require.Equal(t, "sandbox.dev", sandbox.GetAttr("address").AsString())
	require.Equal(t, "sandbox", sandbox.GetAttr("kind").AsString())
}

func TestPlanErrorsWhenToolActionHasNoSandbox(t *testing.T) {
	t.Parallel()

	err := planActionError(t, actionTestGoTool+`
action "tool" "list_files" {
  tool = go_tool.list.id
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "action.tool.list_files requires a sandbox, but the root module declares no sandbox block")
}

func TestPlanErrorsWhenToolActionSandboxIsAmbiguous(t *testing.T) {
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
`+actionTestGoTool+`
action "tool" "list_files" {
  tool = go_tool.list.id
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "action.tool.list_files encounters multiple sandbox blocks in root module (a, b); set sandbox explicitly")
}

func TestPlanToolActionExplicitSandboxWins(t *testing.T) {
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
`+actionTestGoTool+`
action "tool" "list_files" {
  tool    = go_tool.list.id
  sandbox = sandbox.other
}
`)

	node, ok := actionNodesByAddress(t, exported)["action.tool.list_files"]
	require.True(t, ok, "missing exported action tool node")
	assert.Equal(t, "sandbox.other", node.Config.GetAttr("sandbox").GetAttr("address").AsString())
}

func TestPlanDoesNotInjectSandboxIntoGitPushOrGitHubPRAction(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, `
sandbox "dev" {
  runtime = "podman"
  image   = "img:dev"
}

action "git_push" "push" {}

action "github_pr" "open" {}
`)

	byAddr := actionNodesByAddress(t, exported)
	for _, address := range []string{"action.git_push.push", "action.github_pr.open"} {
		node, ok := byAddr[address]
		require.True(t, ok, "missing exported node %s", address)
		assert.Equal(t, "action", node.Kind)
	}
}

func TestPlanNestedModuleInheritsParentSandboxForToolAction(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	childDir := filepath.Join(rootDir, "child")
	require.NoError(t, os.MkdirAll(childDir, 0o755))
	writePlannerFile(t, filepath.Join(childDir, "child.sofa.hcl"), actionTestGoTool+`
action "tool" "list_files" {
  tool = go_tool.list.id
}
`)
	writePlannerFile(t, filepath.Join(rootDir, "workflow.sofa.hcl"), `
sandbox "dev" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

module "audit" {
  source = "./child"
}
`)

	cfg := newTestPlanner(t, rootDir, nil)
	initPlanner(t, cfg, rootDir)
	require.NoError(t, cfg.RunPlan())

	childCfg, ok := cfg.PlannedModules()["module.audit"].ChildConfig.(*SofaConfig)
	require.True(t, ok, "missing planned child module")
	blocks := golden.Blocks[actionspec.PlannedBlock](childCfg)
	require.Len(t, blocks, 1)

	sandbox := blocks[0].ActionConfig().Sandbox
	require.False(t, sandbox.IsNull(), "child tool action must inherit the root sandbox")
	assert.Equal(t, "sandbox.dev", sandbox.GetAttr("address").AsString())
}

// afterActionRoots provides the single-root orthogonal defaults plus the source used by
// the worker/merge `after` round-trip fixtures.
const afterActionRoots = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}
`

func TestWorkerAfterActionListRoundTripsThroughSofaPlan(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoTool+`
action "tool" "list_files" {
  tool = go_tool.list.id
}

worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.tool.list_files]
}
`)

	byAddr := actionNodesByAddress(t, exported)
	_, ok := byAddr["action.tool.list_files"]
	require.True(t, ok, "missing exported action node")

	node, ok := byAddr["worker.w"]
	require.True(t, ok, "missing exported worker node")

	after := node.Config.GetAttr("after")
	require.True(t, after.Type().IsTupleType())
	require.Equal(t, 1, after.LengthInt())
	elem := after.Index(cty.NumberIntVal(0))
	assert.Equal(t, "action", elem.GetAttr("kind").AsString())
	assert.Equal(t, "action.tool.list_files", elem.GetAttr("address").AsString())

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	restoredNode, ok := actionNodesByAddress(t, restored)["worker.w"]
	require.True(t, ok, "round-trip dropped worker.w")
	assert.True(t, node.Config.RawEquals(restoredNode.Config), "after list changed during round-trip")
}

func TestMergeAfterActionListRoundTripsThroughSofaPlan(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoTool+`
action "tool" "list_files" {
  tool = go_tool.list.id
}

worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
}

merge "integrate" {
  upstream = worker.w
  sources  = worker.w
  after    = [action.tool.list_files]
}
`)

	byAddr := actionNodesByAddress(t, exported)
	node, ok := byAddr["merge.integrate"]
	require.True(t, ok, "missing exported merge node")

	after := node.Config.GetAttr("after")
	require.True(t, after.Type().IsTupleType())
	require.Equal(t, 1, after.LengthInt())
	elem := after.Index(cty.NumberIntVal(0))
	assert.Equal(t, "action", elem.GetAttr("kind").AsString())
	assert.Equal(t, "action.tool.list_files", elem.GetAttr("address").AsString())

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	restoredNode, ok := actionNodesByAddress(t, restored)["merge.integrate"]
	require.True(t, ok, "round-trip dropped merge.integrate")
	assert.True(t, node.Config.RawEquals(restoredNode.Config), "after list changed during round-trip")
}

func TestDynamicWorkerAfterActionListRoundTripsThroughSofaPlan(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoTool+`
action "tool" "list_files" {
  tool = go_tool.list.id
}

dynamic_worker "impl" {
  workers = [{
    name          = "impl"
    upstream      = source.project
    model         = "gpt-5"
    system_prompt = "sys"
    after         = [action.tool.list_files]
  }]
}
`)

	node, ok := actionNodesByAddress(t, exported)["dynamic_worker.impl"]
	require.True(t, ok, "missing exported dynamic_worker node")

	workers := node.Config.GetAttr("workers")
	require.Equal(t, 1, workers.LengthInt())
	after := workers.Index(cty.NumberIntVal(0)).GetAttr("after")
	require.True(t, after.Type().IsTupleType())
	require.Equal(t, 1, after.LengthInt())
	elem := after.Index(cty.NumberIntVal(0))
	assert.Equal(t, "action", elem.GetAttr("kind").AsString())
	assert.Equal(t, "action.tool.list_files", elem.GetAttr("address").AsString())

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	restoredNode, ok := actionNodesByAddress(t, restored)["dynamic_worker.impl"]
	require.True(t, ok, "round-trip dropped dynamic_worker.impl")
	restoredWorkers := restoredNode.Config.GetAttr("workers")
	require.Equal(t, 1, restoredWorkers.LengthInt())
	restoredAfter := restoredWorkers.Index(cty.NumberIntVal(0)).GetAttr("after")
	assert.True(t, after.RawEquals(restoredAfter), "element after list changed during round-trip")
}

func TestPlanRejectsWorkerAfterWithNonActionKind(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+`
worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [source.project]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `worker "w" after element 0 must reference an action block`)
	assert.Contains(t, err.Error(), `"source"`)
}

// actionTestGitHubPROpen is the first step of the ordered after-chain fixtures.
const actionTestGitHubPROpen = `
action "github_pr" "open" {
  config {
    title = "Release"
  }
}
`

// actionTestNotifyReadsOpen is the second step: it reads the PR output of the first step.
const actionTestNotifyReadsOpen = `
action "tool" "notify" {
  tool = go_tool.list.id
  config {
    path = action.github_pr.open.pr_url
  }
}
`

func TestPlanAcceptsOrderedWorkerAfterChainReadingEarlierActionOutput(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoToolWithPath+
		actionTestGitHubPROpen+actionTestNotifyReadsOpen+`
worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  prompt        = "notify"
  after         = [action.github_pr.open, action.tool.notify]
}
`)

	node, ok := actionNodesByAddress(t, exported)["worker.w"]
	require.True(t, ok, "missing exported worker node")

	after := node.Config.GetAttr("after")
	require.True(t, after.Type().IsTupleType())
	require.Equal(t, 2, after.LengthInt())
	for index, address := range []string{"action.github_pr.open", "action.tool.notify"} {
		elem := after.Index(cty.NumberIntVal(int64(index)))
		assert.Equal(t, "action", elem.GetAttr("kind").AsString())
		assert.Equal(t, address, elem.GetAttr("address").AsString())
	}
}

func TestPlanAcceptsOrderedMergeAfterChainReadingEarlierActionOutput(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoToolWithPath+
		actionTestGitHubPROpen+actionTestNotifyReadsOpen+`
worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
}

merge "integrate" {
  upstream = worker.w
  sources  = worker.w
  after    = [action.github_pr.open, action.tool.notify]
}
`)

	node, ok := actionNodesByAddress(t, exported)["merge.integrate"]
	require.True(t, ok, "missing exported merge node")

	after := node.Config.GetAttr("after")
	require.True(t, after.Type().IsTupleType())
	require.Equal(t, 2, after.LengthInt())
	for index, address := range []string{"action.github_pr.open", "action.tool.notify"} {
		elem := after.Index(cty.NumberIntVal(int64(index)))
		assert.Equal(t, "action", elem.GetAttr("kind").AsString())
		assert.Equal(t, address, elem.GetAttr("address").AsString())
	}
}

func TestPlanAcceptsOrderedDynamicWorkerAfterChainReadingEarlierActionOutput(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoToolWithPath+
		actionTestGitHubPROpen+actionTestNotifyReadsOpen+`
dynamic_worker "impl" {
  workers = [{
    name          = "impl"
    upstream      = source.project
    model         = "gpt-5"
    system_prompt = "sys"
    after         = [action.github_pr.open, action.tool.notify]
  }]
}
`)

	node, ok := actionNodesByAddress(t, exported)["dynamic_worker.impl"]
	require.True(t, ok, "missing exported dynamic_worker node")

	workers := node.Config.GetAttr("workers")
	require.Equal(t, 1, workers.LengthInt())
	after := workers.Index(cty.NumberIntVal(0)).GetAttr("after")
	require.True(t, after.Type().IsTupleType())
	require.Equal(t, 2, after.LengthInt())
	for index, address := range []string{"action.github_pr.open", "action.tool.notify"} {
		elem := after.Index(cty.NumberIntVal(int64(index)))
		assert.Equal(t, "action", elem.GetAttr("kind").AsString())
		assert.Equal(t, address, elem.GetAttr("address").AsString())
	}
}

func TestPlanAcceptsAfterChainReadingActionTwoPositionsEarlier(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoToolWithPath+
		actionTestGitHubPROpen+actionTestNotifyReadsOpen+`
action "tool" "audit" {
  tool = go_tool.list.id
  config {
    path = action.tool.notify.result
  }
}

worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.github_pr.open, action.tool.notify, action.tool.audit]
}
`)

	node, ok := actionNodesByAddress(t, exported)["worker.w"]
	require.True(t, ok, "missing exported worker node")

	after := node.Config.GetAttr("after")
	require.True(t, after.Type().IsTupleType())
	require.Equal(t, 3, after.LengthInt())
	for index, address := range []string{"action.github_pr.open", "action.tool.notify", "action.tool.audit"} {
		elem := after.Index(cty.NumberIntVal(int64(index)))
		assert.Equal(t, address, elem.GetAttr("address").AsString())
	}
}

func TestPlanAcceptsConditionalWorkerAfterChainWithOrderedBranches(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoToolWithPath+`
action "tool" "publish" {
  tool = go_tool.list.id
  config {
    path = "release"
  }
}

action "tool" "audit" {
  tool = go_tool.list.id
  config {
    path = action.tool.publish.result
  }
}

variable "flag" {
  type    = bool
  default = true
}

worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = var.flag ? [action.tool.publish, action.tool.audit] : [action.tool.publish]
}
`)

	node, ok := actionNodesByAddress(t, exported)["worker.w"]
	require.True(t, ok, "missing exported worker node")
	require.False(t, node.Config.GetAttr("after").IsNull(), "conditional after list should be known")
}

func TestPlanRejectsWorkerAfterChainReadingLaterActionOutput(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+actionTestGoToolWithPath+
		actionTestGitHubPROpen+actionTestNotifyReadsOpen+`
worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.tool.notify, action.github_pr.open]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `worker "w" after element 0 (action.tool.notify)`)
	assert.Contains(t, err.Error(), `reads action.github_pr.open output`)
	assert.Contains(t, err.Error(), `declared later at position 1`)
	assert.Contains(t, err.Error(), `must appear before position 0`)
}

func TestPlanRejectsWorkerAfterChainMissingPredecessor(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+actionTestGoToolWithPath+
		actionTestGitHubPROpen+actionTestNotifyReadsOpen+`
worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.tool.notify]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `worker "w" after element 0 (action.tool.notify)`)
	assert.Contains(t, err.Error(), `reads action.github_pr.open output`)
	assert.Contains(t, err.Error(), `not listed in the same after list`)
	assert.Contains(t, err.Error(), `before position 0`)
}

func TestPlanRejectsWorkerAfterChainSelfReference(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+actionTestGoToolWithPath+`
action "tool" "notify" {
  tool = go_tool.list.id
  config {
    path = action.tool.notify.result
  }
}

worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.tool.notify]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `worker "w" after element 0 (action.tool.notify)`)
	assert.Contains(t, err.Error(), `reads its own action.tool.notify output`)
}

func TestPlanRejectsConditionalWorkerAfterChainWithReverseBranch(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+actionTestGoToolWithPath+`
action "tool" "publish" {
  tool = go_tool.list.id
  config {
    path = "release"
  }
}

action "tool" "audit" {
  tool = go_tool.list.id
  config {
    path = action.tool.publish.result
  }
}

variable "flag" {
  type    = bool
  default = false
}

worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = var.flag ? [action.tool.audit, action.tool.publish] : [action.tool.publish]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `worker "w" after element 0 (action.tool.audit)`)
	assert.Contains(t, err.Error(), `reads action.tool.publish output`)
	assert.Contains(t, err.Error(), `declared later at position 1`)
}

func TestPlanRejectsActionOutputReadInWorkerPrompt(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+actionTestGitHubPROpen+`
worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  prompt        = "see ${action.github_pr.open.pr_url}"
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `worker "w" prompt reads action.github_pr.open output outside after`)
	assert.Contains(t, err.Error(), `may only be read by an action listed later in the same after list`)
}

func TestPlanRejectsActionOutputReadInMergeAttribute(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+actionTestGitHubPROpen+`
worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
}

merge "integrate" {
  upstream = worker.w
  sources  = worker.w
  strategy = action.github_pr.open.pr_url
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `merge "integrate" strategy reads action.github_pr.open output outside after`)
	assert.Contains(t, err.Error(), `may only be read by an action listed later in the same after list`)
}

func TestPlanRejectsActionOutputReadInDynamicWorkerElementPrompt(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+actionTestGitHubPROpen+`
dynamic_worker "impl" {
  workers = [{
    name          = "impl"
    upstream      = source.project
    model         = "gpt-5"
    system_prompt = "sys"
    prompt        = action.github_pr.open.pr_url
  }]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `dynamic_worker "impl" workers element 0 prompt reads action.github_pr.open output outside after`)
}

func TestPlanRejectsDynamicWorkerElementAfterChainMissingPredecessor(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+actionTestGoToolWithPath+
		actionTestGitHubPROpen+actionTestNotifyReadsOpen+`
dynamic_worker "impl" {
  workers = [{
    name          = "impl"
    upstream      = source.project
    model         = "gpt-5"
    system_prompt = "sys"
    after         = [action.tool.notify]
  }]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `dynamic_worker "impl" workers element 0 after element 0 (action.tool.notify)`)
	assert.Contains(t, err.Error(), `reads action.github_pr.open output`)
	assert.Contains(t, err.Error(), `not listed in the same after list`)
}

func TestPlanRejectsMergeAfterChainReadingLaterActionOutput(t *testing.T) {
	t.Parallel()

	err := planActionError(t, afterActionRoots+actionTestGoToolWithPath+
		actionTestGitHubPROpen+actionTestNotifyReadsOpen+`
worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
}

merge "integrate" {
  upstream = worker.w
  sources  = worker.w
  after    = [action.tool.notify, action.github_pr.open]
}
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `merge "integrate" after element 0 (action.tool.notify)`)
	assert.Contains(t, err.Error(), `reads action.github_pr.open output`)
	assert.Contains(t, err.Error(), `declared later at position 1`)
}

func TestPlanDefersAfterOrderValidationForComputedAfterList(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoToolWithPath+
		actionTestGitHubPROpen+actionTestNotifyReadsOpen+`
worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [for a in [action.github_pr.open, action.tool.notify] : a]
}
`)

	_, ok := actionNodesByAddress(t, exported)["worker.w"]
	require.True(t, ok, "missing exported worker node")
}

func TestPlanAcceptsNestedGatesWithoutActionOutputReads(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, afterActionRoots+actionTestGoToolWithPath+
		actionTestGitHubPROpen+actionTestNotifyReadsOpen+`
worker "w" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "sys"
  after         = [action.github_pr.open, action.tool.notify]

  qc {
    criteria = { ok = "yes" }
  }
}
`)

	_, ok := actionNodesByAddress(t, exported)["worker.w"]
	require.True(t, ok, "missing exported worker node")
}

func TestPlanActionExportsTolerations(t *testing.T) {
	t.Parallel()

	exported := exportActionPlan(t, `
action "git_push" "push" {
  tolerations = ["upgrading", "canary", "upgrading"]
}

action "github_pr" "open" {
  tolerations = [action.git_push.push.commit_sha]
  config {
    title = "Release"
  }
}
`)
	byAddr := actionNodesByAddress(t, exported)

	pushNode := byAddr["action.git_push.push"]
	assert.Equal(t, []string{"canary", "upgrading"}, stringList(t, pushNode.Config.GetAttr("tolerations")))
	assert.Contains(t, pushNode.Config.GetAttr("tolerations_expr").AsString(), "upgrading")

	openNode := byAddr["action.github_pr.open"]
	assert.Empty(t, stringList(t, openNode.Config.GetAttr("tolerations")),
		"a deferred toleration set must export an empty static list")
	assert.Contains(t, openNode.Config.GetAttr("tolerations_expr").AsString(), "action.git_push.push.commit_sha")
}

func stringList(t *testing.T, val cty.Value) []string {
	t.Helper()
	require.True(t, val.Type().IsListType() || val.Type().IsTupleType(), "expected a list, got %s", val.Type().FriendlyName())
	items := make([]string, 0, val.LengthInt())
	for _, item := range val.AsValueSlice() {
		items = append(items, item.AsString())
	}
	return items
}
