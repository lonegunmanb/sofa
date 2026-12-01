package planner

import (
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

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
action "tool" "list_files" {
  tool    = "go_tool.list"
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
	require.Len(t, byAddr, 3)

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
	assert.Equal(t, "go_tool.list", toolNode.Config.GetAttr("tool_id").AsString())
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

action "tool" "list_files" {
  tool    = "go_tool.list"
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
action "tool" "list_files" {
  tool = "go_tool.list"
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
