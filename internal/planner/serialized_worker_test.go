package planner

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/config"
	mergespec "github.com/lonegunmanb/sofa/internal/merge/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const serializedWorkerTestModule = `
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

serialized_worker "impl" {
  upstream = source.project

  workers = [
    {
      name          = "slice-0"
      model         = "gpt-5"
      system_prompt = "Implement slice 0."
    },
    {
      name          = "slice-1"
      model         = "gpt-5"
      system_prompt = "Implement slice 1."
    },
  ]
}

merge "integrate" {
  upstream = serialized_worker.impl
  sources  = [serialized_worker.impl]
}

worker "post_merge" {
  upstream      = merge.integrate
  model         = "gpt-5"
  system_prompt = "Validate integrated branch."
}

preserve "final" {
  upstream = serialized_worker.impl
}

output "final_branch" {
  value = serialized_worker.impl.work_branch
}
`

func planSerializedWorkerModule(t *testing.T) *SofaConfig {
	t.Helper()
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), serializedWorkerTestModule)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())
	return cfg
}

func serializedWorkerBlock(t *testing.T, cfg *SofaConfig, name string) *workerspec.SerializedWorkerBlock {
	t.Helper()
	for _, vertex := range cfg.GetVertices() {
		if block, ok := vertex.(*workerspec.SerializedWorkerBlock); ok && block.Name() == name {
			return block
		}
	}
	t.Fatalf("serialized_worker %q was not planned", name)
	return nil
}

func TestSerializedWorkerEndToEndPlan(t *testing.T) {
	cfg := planSerializedWorkerModule(t)

	ancestors, err := cfg.GetAncestors("serialized_worker.impl")
	require.NoError(t, err)
	require.Contains(t, ancestors, "source.project")
	require.Contains(t, ancestors, "sandbox.go_env")
	require.Contains(t, ancestors, "harness.local")
	require.Contains(t, ancestors, "model_provider.openai")

	mergeAncestors, err := cfg.GetAncestors("merge.integrate")
	require.NoError(t, err)
	require.Contains(t, mergeAncestors, "serialized_worker.impl")

	preserveAncestors, err := cfg.GetAncestors("preserve.final")
	require.NoError(t, err)
	require.Contains(t, preserveAncestors, "serialized_worker.impl")

	block := serializedWorkerBlock(t, cfg, "impl")
	blockCfg := block.SerializedWorkerConfig()
	require.Equal(t, "impl", blockCfg.Name)
	require.Len(t, blockCfg.Items, 2)
	require.Equal(t, "slice-0", blockCfg.Items[0].Name)
	require.Equal(t, "slice-1", blockCfg.Items[1].Name)
	require.Equal(t, "https://github.com/example/sofa.git", blockCfg.UpstreamURL)
	require.Equal(t, "main", blockCfg.UpstreamRef)
	require.Contains(t, blockCfg.UpstreamExpr, "source.project")
	require.Contains(t, blockCfg.WorkersExpr, "slice-0")
	// Every slice inherits the serialized upstream and the module singletons.
	for _, item := range blockCfg.Items {
		require.Equal(t, "https://github.com/example/sofa.git", item.Config.UpstreamURL)
		require.Equal(t, "main", item.Config.UpstreamRef)
		require.Equal(t, "sandbox.go_env", item.Config.Sandbox.GetAttr("address").AsString())
		require.Equal(t, "harness.local", item.Config.Harness.GetAttr("address").AsString())
	}

	mergeBlock := cfg.GetVertices()["merge.integrate"].(*mergespec.MergeBlock)
	mergeCfg := mergeBlock.MergeConfig()
	require.Equal(t, "https://github.com/example/sofa.git", mergeCfg.UpstreamURL)
	require.Equal(t, "https://github.com/example/sofa.git", mergeCfg.SourceURL)
}

func TestSerializedWorkerExportRoundTripPreservesOrderAndExprs(t *testing.T) {
	cfg := planSerializedWorkerModule(t)

	exported, err := cfg.ExportPlan(ExportOptions{})
	require.NoError(t, err)

	var exportedNode *plan.NodeSpec
	for _, node := range exported.Nodes() {
		if node.Address == "serialized_worker.impl" {
			found := node
			exportedNode = &found
		}
	}
	require.NotNil(t, exportedNode, "serialized_worker.impl must appear in the exported node set")
	require.Equal(t, "serialized_worker", exportedNode.Kind)

	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	roundTripped, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	var roundTrippedNode *plan.NodeSpec
	for _, node := range roundTripped.Nodes() {
		if node.Address == "serialized_worker.impl" {
			found := node
			roundTrippedNode = &found
		}
	}
	require.NotNil(t, roundTrippedNode)
	require.Equal(t, "serialized_worker", roundTrippedNode.Kind)
	require.True(t, exportedNode.Config.RawEquals(roundTrippedNode.Config))

	configMap := roundTrippedNode.Config.AsValueMap()
	for _, key := range []string{"name", "upstream", "upstream_expr", "workers", "workers_expr"} {
		require.Contains(t, configMap, key)
	}
	require.Equal(t, "impl", configMap["name"].AsString())
	require.Contains(t, configMap["upstream_expr"].AsString(), "source.project")
	require.Contains(t, configMap["workers_expr"].AsString(), "slice-0")

	workers := configMap["workers"]
	require.True(t, workers.IsKnown())
	require.Equal(t, 2, workers.LengthInt())
	first := workers.Index(cty.NumberIntVal(0))
	second := workers.Index(cty.NumberIntVal(1))
	require.Equal(t, "slice-0", first.GetAttr("name").AsString())
	require.Equal(t, "slice-1", second.GetAttr("name").AsString())
}

func TestSerializedWorkerDeferredWorkersExportKeepsExpr(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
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

worker "discover" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Discover slices."
}

serialized_worker "impl" {
  upstream = worker.discover

  workers = [
    for key in jsondecode(worker.discover.work_branch) : {
      name          = key
      model         = "gpt-5"
      system_prompt = "Implement one slice."
    }
  ]
}
`)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	require.NoError(t, cfg.RunPlan())

	block := serializedWorkerBlock(t, cfg, "impl")
	blockCfg := block.SerializedWorkerConfig()
	require.Empty(t, blockCfg.Items)
	require.False(t, blockCfg.Workers.IsKnown())
	require.Contains(t, blockCfg.WorkersExpr, "for key in")

	exported, err := cfg.ExportPlan(ExportOptions{})
	require.NoError(t, err)
	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	roundTripped, err := plan.Unmarshal(encoded)
	require.NoError(t, err)
	for _, node := range roundTripped.Nodes() {
		if node.Address != "serialized_worker.impl" {
			continue
		}
		configMap := node.Config.AsValueMap()
		require.False(t, configMap["workers"].IsKnown())
		require.Contains(t, configMap["workers_expr"].AsString(), "for key in")
		return
	}
	t.Fatal("serialized_worker.impl missing from the round-tripped plan")
}

func TestSerializedWorkerFallbackTargetsValidatedLikeDynamicWorker(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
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

worker "discover" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Discover slices."
}

worker "unrelated" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Unrelated work."
}

serialized_worker "impl" {
  upstream = worker.discover

  workers = [
    {
      name          = "slice-0"
      model         = "gpt-5"
      system_prompt = "Implement slice 0."
      fallbacks = [{
        name   = "rework"
        on     = ["gatekeeper_exhausted"]
        target = worker.unrelated
      }]
    },
  ]
}
`)
	cfg := newTestPlanner(t, dir, nil)
	loaded, diags, err := config.LoadDirectoryContext(context.Background(), dir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	err = cfg.Init(loaded.Blocks)
	require.Error(t, err)
	require.Contains(t, err.Error(), "serialized_worker.impl fallback target worker.unrelated is not a positive ancestor")
}

func TestSerializedWorkerFailingPreconditionSurfaces(t *testing.T) {
	dir := t.TempDir()
	writePlannerFile(t, filepath.Join(dir, "workflow.sofa.hcl"), `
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

variable "slices" {
  type    = list(string)
  default = []
}

serialized_worker "impl" {
  upstream = source.project

  precondition {
    condition     = length(var.slices) > 0
    error_message = "at least one slice is required"
  }

  workers = [{
    name          = "slice-0"
    model         = "gpt-5"
    system_prompt = "Implement slice 0."
  }]
}
`)
	cfg := newTestPlanner(t, dir, nil)
	initPlanner(t, cfg, dir)
	err := cfg.RunPlan()
	require.Error(t, err)
	require.Contains(t, err.Error(), "at least one slice is required")
}
