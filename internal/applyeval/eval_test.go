package applyeval_test

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	nibbrand "github.com/lonegunmanb/sofa/nib/brand"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func compileTestPlan(t *testing.T, rootDir string) *plan.Plan {
	t.Helper()
	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:    context.Background(),
		Directory:  rootDir,
		BundlePath: "config",
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	return exported
}

func nodeByAddress(t *testing.T, p *plan.Plan, addr string) plan.NodeSpec {
	t.Helper()
	for _, n := range p.Nodes() {
		if n.Address == addr {
			return n
		}
	}
	t.Fatalf("node %q not found in plan", addr)
	return plan.NodeSpec{}
}

func writeHCLFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(strings.TrimLeft(content, "\n")), 0o600))
}

func TestEndToEndPlanArchiveRoundTripDeletedSourceAndSensitivity(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	archiveDir := t.TempDir()
	extractDir := t.TempDir()

	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
variable "api_secret" {
  type      = string
  sensitive = true
  default   = "sk-top-secret-token"
}

source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

model_provider "main" {
  type     = "openai"
  endpoint = "https://api.example.com/v1"
  api_key  = var.api_secret
}

go_tool "submit" {
  description = "Submit design JSON"
  source = <<-GO
    import "context"
    type Input struct {
      Plan string `+"`json:\"plan\"`"+`
    }
    type Output struct {
      Tasks map[string]string `+"`json:\"tasks\"`"+`
    }
    func Invoke(context.Context, Input) (ToolResponse[Output], error) {
      return ToolResponse[Output]{Accepted: true}, nil
    }
  GO
}

worker "design" {
  upstream          = source.project
  model             = "gpt-5"
  system_prompt     = "Design carefully"
  prompt            = "Write ${artifact("spec_doc").path} with ${var.api_secret}"
  terminate_tool_id = go_tool.submit.id

  artifact "spec_doc" {
    type        = "file"
    path        = "docs/spec.md"
    description = "Specification document"
    required    = true
    non_empty   = true
  }
}

locals {
  design_payload = jsondecodewithtype(
    worker.design.result,
    object({
      summary = string
      tasks   = map(string)
    })
  )
  design_summary = local.design_payload.summary
}

worker "implement" {
  upstream      = worker.design
  model         = "gpt-5"
  system_prompt = "Implement ${local.design_summary}"
  prompt        = "Read ${import_artifact.spec.path}, write ${artifact("impl_log").path}, secret=${var.api_secret}"

  import_artifact "spec" {
    desc    = "Approved specification"
    path    = "spec.md"
    sources = [worker.design.artifact.spec_doc]
  }

  artifact "impl_log" {
    type        = "file"
    path        = "logs/impl.txt"
    description = "Implementation log"
  }

  tool_use "submit_step" {
    tool_id = go_tool.submit.id
    input = {
      plan = "${local.design_summary}:${var.api_secret}"
    }
  }

  qc {
    criteria = {
      auth = "Ensure ${var.api_secret} is never hardcoded"
    }
  }
}

dynamic_worker "coding" {
  parallelism = 2
  workers = [
    for task_key, task_value in local.design_payload.tasks : {
      name          = task_key
      upstream      = worker.design
      model         = "gpt-5"
      system_prompt = "Code task ${task_key}"
      prompt        = "Task ${task_key}: ${task_value} using ${import_artifact.spec.path} and write ${artifact("task_report").path}"

      imports = {
        spec = {
          desc    = "Spec for coding"
          path    = "spec.md"
          sources = [worker.design.artifact.spec_doc]
        }
      }

      artifacts = {
        task_report = {
          type        = "file"
          path        = "reports/task.json"
          description = "Task report"
        }
      }
    }
  ]
}

merge "int" {
  upstream     = worker.design
  sources      = [worker.implement, dynamic_worker.coding]

  gatekeeper "unit" {
    command = ["go", "test", "./...", "-count=1"]
  }
}

output "final_branch" {
  value = merge.int.work_branch
}

output "secret_summary" {
  value     = "${local.design_summary}:${merge.int.work_branch}"
  sensitive = true
}

output "propagated_secret" {
  value = {
    public = merge.int.work_branch
    token  = var.api_secret
  }
}
`)

	exported := compileTestPlan(t, rootDir)
	archivePath := filepath.Join(archiveDir, "run.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, exported, plan.ArchiveSource{ConfigDir: rootDir}))
	loadedArchive, err := plan.LoadArchive(archivePath, extractDir, plan.LoadArchiveOptions{})
	require.NoError(t, err)

	// Delete the original .sofa.hcl directory completely to prove zero host source re-reading.
	require.NoError(t, os.RemoveAll(rootDir))
	// Also remove extracted .sofa.hcl files to verify Apply evaluation relies strictly on Plan.
	require.NoError(t, os.Remove(filepath.Join(loadedArchive.ConfigDir, "main.sofa.hcl")))

	planned := loadedArchive.Plan
	state := applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.project": {
				CommitSHA: "1111111111111111111111111111111111111111",
			},
		},
		Workers:        map[string]applyeval.WorkerRuntimeResult{},
		DynamicWorkers: map[string]applyeval.DynamicWorkerRuntimeResult{},
		Merges:         map[string]applyeval.MergeRuntimeResult{},
		Modules:        map[string]applyeval.ModuleRuntimeResult{},
	}

	// Step 1: Materialize worker.design
	ctx0, err := applyeval.BuildEvalContext(planned, state, applyeval.WithBaseDir(extractDir))
	require.NoError(t, err)
	designCfg, err := applyeval.EvalReadyWorker(ctx0, nodeByAddress(t, planned, "worker.design"), applyeval.WithPlan(planned))
	require.NoError(t, err)
	assert.Equal(t, "main", designCfg.UpstreamRef)
	assert.Equal(t, "https://github.com/example/sofa.git", designCfg.SourceURL)
	assert.Equal(t, "sandbox.go_env", designCfg.Sandbox.GetAttr("address").AsString())
	assert.Equal(t, "harness.copilot", designCfg.Harness.GetAttr("address").AsString())
	assert.Equal(t, "model_provider.main", designCfg.ModelProvider.GetAttr("address").AsString())
	assert.True(t, designCfg.Prompt.HasMark(golden.SensitiveMark))
	unmarkedDesignPrompt, _ := designCfg.Prompt.UnmarkDeep()
	assert.Contains(t, unmarkedDesignPrompt.AsString(), "/.sofa/rw/artifacts/docs/spec.md")

	// Record worker.design completion
	designResultJSON := `{"summary":"Auth overhaul","tasks":{"api":"Add JWT","ui":"Add login form"}}`
	state.Workers["worker.design"] = applyeval.WorkerRuntimeResult{
		WorkBranch: "sofa/run-1/worker.design",
		CommitSHA:  "2222222222222222222222222222222222222222",
		Result:     &designResultJSON,
		Artifacts: map[string]applyeval.ArtifactRuntimeState{
			"spec_doc": {
				ID:            "art-spec-doc-001",
				Name:          "spec_doc",
				Type:          "file",
				RelPath:       "docs/spec.md",
				ContainerPath: "/.sofa/rw/artifacts/docs/spec.md",
				Description:   "Specification document",
				Required:      true,
				NonEmpty:      true,
			},
		},
	}

	// Step 2: Materialize worker.implement (consumes local.design_summary, artifact(), import_artifact, sensitive var)
	ctx1, err := applyeval.BuildEvalContext(planned, state, applyeval.WithBaseDir(extractDir))
	require.NoError(t, err)
	implCfg, err := applyeval.EvalReadyWorker(ctx1, nodeByAddress(t, planned, "worker.implement"), applyeval.WithPlan(planned))
	require.NoError(t, err)
	assert.Equal(t, "sofa/run-1/worker.design", implCfg.UpstreamRef)
	assert.Equal(t, "https://github.com/example/sofa.git", implCfg.SourceURL)
	assert.Equal(t, "Implement Auth overhaul", implCfg.SystemPrompt.AsString())
	assert.True(t, implCfg.Prompt.HasMark(golden.SensitiveMark))
	unmarkedImplPrompt, _ := implCfg.Prompt.UnmarkDeep()
	assert.Contains(t, unmarkedImplPrompt.AsString(), "/.sofa/ro/imports/spec.md")
	assert.Contains(t, unmarkedImplPrompt.AsString(), "/.sofa/rw/artifacts/logs/impl.txt")
	require.Contains(t, implCfg.Imports, "spec")
	assert.Equal(t, "spec.md", implCfg.Imports["spec"].Path)
	assert.Equal(t, "/.sofa/ro/imports/spec.md", implCfg.Imports["spec"].ContainerPath())
	require.True(t, implCfg.Imports["spec"].Sources.IsWhollyKnown())
	assert.Equal(t, "art-spec-doc-001", implCfg.Imports["spec"].Sources.Index(cty.NumberIntVal(0)).GetAttr("id").AsString())
	require.Len(t, implCfg.ToolUses, 1)
	assert.True(t, implCfg.ToolUses[0].Input.GetAttr("plan").HasMark(golden.SensitiveMark))
	require.NotNil(t, implCfg.QC)
	assert.True(t, implCfg.QC.Criteria.GetAttr("auth").HasMark(golden.SensitiveMark))

	// Step 3: Expand dynamic_worker.coding and project instances
	dynNode := nodeByAddress(t, planned, "dynamic_worker.coding")
	items, err := applyeval.EvalDynamicWorkerList(ctx1, dynNode, workerspec.ResolveInheritedWorkerDefaults(ctx1), applyeval.WithPlan(planned))
	require.NoError(t, err)
	require.Len(t, items, 2)
	assert.Equal(t, []string{"api", "ui"}, []string{items[0].Name, items[1].Name})

	apiCfg := items[0].Config
	assert.Equal(t, "sofa/run-1/worker.design", apiCfg.UpstreamRef)
	assert.Equal(t, "https://github.com/example/sofa.git", apiCfg.SourceURL)
	assert.Equal(t, "Code task api", apiCfg.SystemPrompt.AsString())
	assert.Equal(t, "Task api: Add JWT using /.sofa/ro/imports/spec.md and write /.sofa/rw/artifacts/reports/task.json", apiCfg.Prompt.AsString())
	assert.Equal(t, "spec.md", apiCfg.Imports["spec"].Path)
	assert.Equal(t, "art-spec-doc-001", apiCfg.Imports["spec"].Sources.Index(cty.NumberIntVal(0)).GetAttr("id").AsString())

	// Step 3b: Streaming merge readiness via EvalMergeBase before dynamic_worker.coding finishes.
	stateBeforeDyn := applyeval.RuntimeState{
		Sources: state.Sources,
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.design": state.Workers["worker.design"],
			"worker.implement": {
				WorkBranch: "sofa/run-1/worker.implement",
				CommitSHA:  "3333333333333333333333333333333333333333",
			},
		},
	}
	ctxBeforeDyn, err := applyeval.BuildEvalContext(planned, stateBeforeDyn, applyeval.WithBaseDir(extractDir))
	require.NoError(t, err)
	mergeNode := nodeByAddress(t, planned, "merge.int")
	streamingMerge, err := applyeval.EvalMergeBase(ctxBeforeDyn, mergeNode, applyeval.WithPlan(planned))
	require.NoError(t, err)
	assert.False(t, streamingMerge.SourcesKnown)
	assert.Nil(t, streamingMerge.Sources)
	assert.False(t, streamingMerge.MaxReworksSet)
	assert.Equal(t, "sofa/run-1/worker.design", streamingMerge.Upstream.Ref)
	assert.Equal(t, "https://github.com/example/sofa.git", streamingMerge.SourceURL)

	// Record worker.implement & dynamic_worker.coding completions
	state.Workers["worker.implement"] = applyeval.WorkerRuntimeResult{
		WorkBranch: "sofa/run-1/worker.implement",
		CommitSHA:  "3333333333333333333333333333333333333333",
	}
	state.DynamicWorkers["dynamic_worker.coding"] = applyeval.DynamicWorkerRuntimeResult{
		Keys: []string{"api", "ui"},
		Instances: map[string]applyeval.WorkerRuntimeResult{
			"api": {WorkBranch: "sofa/run-1/dyn.api", CommitSHA: "4444444444444444444444444444444444444444"},
			"ui":  {WorkBranch: "sofa/run-1/dyn.ui", CommitSHA: "5555555555555555555555555555555555555555"},
		},
	}

	// Step 4: Materialize merge.int
	ctx2, err := applyeval.BuildEvalContext(planned, state, applyeval.WithBaseDir(extractDir))
	require.NoError(t, err)
	merged, err := applyeval.EvalMergeBase(ctx2, mergeNode, applyeval.WithPlan(planned))
	require.NoError(t, err)
	assert.True(t, merged.SourcesKnown)
	assert.Equal(t, "sofa/run-1/worker.design", merged.Upstream.Ref)
	assert.Equal(t, "https://github.com/example/sofa.git", merged.SourceURL)
	assert.Equal(t, []string{"sofa/run-1/worker.implement", "sofa/run-1/dyn.api", "sofa/run-1/dyn.ui"}, merged.Sources)
	assert.False(t, merged.MaxReworksSet)
	assert.Equal(t, 3, merged.MaxReworks, "omitted max_reworks defaults to the resolved branch count at apply time")
	require.Len(t, merged.Gatekeepers, 1)
	assert.Equal(t, "unit", merged.Gatekeepers[0].Name)

	state.Merges["merge.int"] = applyeval.MergeRuntimeResult{
		WorkBranch: "sofa/run-1/merge.int",
		CommitSHA:  "6666666666666666666666666666666666666666",
	}

	// Step 5: Evaluate Plan outputs + sensitive marks
	ctx3, err := applyeval.BuildEvalContext(planned, state, applyeval.WithBaseDir(extractDir))
	require.NoError(t, err)
	outputs, err := applyeval.EvalPlanOutputs(planned, ctx3)
	require.NoError(t, err)
	assert.Equal(t, "sofa/run-1/merge.int", outputs["final_branch"].AsString())
	assert.False(t, corespec.IsSensitive(outputs["final_branch"]))

	assert.True(t, outputs["secret_summary"].HasMark(golden.SensitiveMark))
	unmarkedSecretSummary, _ := outputs["secret_summary"].UnmarkDeep()
	assert.Equal(t, "Auth overhaul:sofa/run-1/merge.int", unmarkedSecretSummary.AsString())

	propOut := outputs["propagated_secret"]
	assert.False(t, propOut.GetAttr("public").HasMark(golden.SensitiveMark))
	assert.True(t, propOut.GetAttr("token").HasMark(golden.SensitiveMark))
	unmarkedToken, _ := propOut.GetAttr("token").UnmarkDeep()
	assert.Equal(t, "sk-top-secret-token", unmarkedToken.AsString())
}

func TestDynamicWorkerEmptyAndInvalidForEach(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

go_tool "discover" {
  description = "Discover"
  source = <<-GO
    import "context"
    type Input struct{}
    type Output struct {
      Checks map[string]string `+"`json:\"checks\"`"+`
    }
    func Invoke(context.Context, Input) (ToolResponse[Output], error) {
      return ToolResponse[Output]{Accepted: true}, nil
    }
  GO
}

worker "discover" {
  upstream          = source.project
  model             = "gpt-5"
  system_prompt     = "Discover"
  terminate_tool_id = go_tool.discover.id
}

dynamic_worker "checks" {
  workers = [
    for key, value in jsondecodewithtype(worker.discover.result, object({ checks = map(string) })).checks : {
      name          = key
      upstream      = worker.discover
      model         = "gpt-5"
      system_prompt = "Check ${key}: ${value}"
    }
  ]
}

merge "integrate" {
  upstream     = worker.discover
  sources      = dynamic_worker.checks
}

output "branches" {
  value = dynamic_worker.checks.work_branches
}

output "worker_map_count" {
  value = length(keys(dynamic_worker.checks.workers))
}
`)

	planned := compileTestPlan(t, rootDir)
	emptyResult := `{"checks":{}}`
	state := applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.discover": {
				WorkBranch: "sofa/run-1/worker.discover",
				CommitSHA:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Result:     &emptyResult,
			},
		},
	}

	ctx, err := applyeval.BuildEvalContext(planned, state)
	require.NoError(t, err)

	dynNode := nodeByAddress(t, planned, "dynamic_worker.checks")
	items, err := applyeval.EvalDynamicWorkerList(ctx, dynNode, workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.NoError(t, err)
	assert.Empty(t, items)

	// Record empty dynamic_worker completion and verify downstream merge & outputs succeed cleanly.
	state.DynamicWorkers = map[string]applyeval.DynamicWorkerRuntimeResult{
		"dynamic_worker.checks": {
			Keys:      []string{},
			Instances: map[string]applyeval.WorkerRuntimeResult{},
		},
	}
	ctx2, err := applyeval.BuildEvalContext(planned, state)
	require.NoError(t, err)

	merged, err := applyeval.EvalMergeBase(ctx2, nodeByAddress(t, planned, "merge.integrate"))
	require.NoError(t, err)
	assert.True(t, merged.SourcesKnown)
	assert.Empty(t, merged.Sources)

	outputs, err := applyeval.EvalPlanOutputs(planned, ctx2)
	require.NoError(t, err)
	assert.Equal(t, 0, outputs["branches"].LengthInt())
	cnt, _ := outputs["worker_map_count"].AsBigFloat().Int64()
	assert.Equal(t, int64(0), cnt)

	// Null workers rejection
	nullNode := plan.NodeSpec{
		Address: "dynamic_worker.bad_null",
		Kind:    "dynamic_worker",
		Config: cty.ObjectVal(map[string]cty.Value{
			"name":         cty.StringVal("bad_null"),
			"workers_expr": cty.StringVal("null"),
			"workers":      cty.NullVal(cty.List(cty.String)),
		}),
	}
	_, err = applyeval.EvalDynamicWorkerList(ctx, nullNode, workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.ErrorContains(t, err, "workers must not be null")

	// Set rejection (workers must be a list, not a set)
	setNode := plan.NodeSpec{
		Address: "dynamic_worker.bad_set",
		Kind:    "dynamic_worker",
		Config: cty.ObjectVal(map[string]cty.Value{
			"name":         cty.StringVal("bad_set"),
			"workers_expr": cty.StringVal(`toset(["a", "b"])`),
			"workers":      cty.UnknownVal(cty.Set(cty.String)),
		}),
	}
	_, err = applyeval.EvalDynamicWorkerList(ctx, setNode, workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.ErrorContains(t, err, "must be a list of objects")

	// Map rejection (workers must be a list, not a map)
	mapNode := plan.NodeSpec{
		Address: "dynamic_worker.bad_map",
		Kind:    "dynamic_worker",
		Config: cty.ObjectVal(map[string]cty.Value{
			"name":         cty.StringVal("bad_map"),
			"workers_expr": cty.StringVal(`{ a = "b" }`),
			"workers":      cty.UnknownVal(cty.Map(cty.String)),
		}),
	}
	_, err = applyeval.EvalDynamicWorkerList(ctx, mapNode, workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.ErrorContains(t, err, "must be a list of objects")

	// Primitive rejection
	listNode := plan.NodeSpec{
		Address: "dynamic_worker.bad_list",
		Kind:    "dynamic_worker",
		Config: cty.ObjectVal(map[string]cty.Value{
			"name":         cty.StringVal("bad_list"),
			"workers_expr": cty.StringVal(`"not a list"`),
			"workers":      cty.UnknownVal(cty.String),
		}),
	}
	_, err = applyeval.EvalDynamicWorkerList(ctx, listNode, workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.ErrorContains(t, err, "must be a list of objects")
}

// TestDynamicWorkerListPreservesIndexOrder proves the workers list is dispatched in list
// index order rather than lexical order, and that parallelism is carried through the plan.
func TestDynamicWorkerListPreservesIndexOrder(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "host"
}

harness "copilot" {}

worker "design" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Design."
}

dynamic_worker "slices" {
  parallelism = 1
  workers = [
    {
      name          = "2-second"
      upstream      = worker.design
      model         = "gpt-5"
      system_prompt = "Second."
    },
    {
      name          = "10-tenth"
      upstream      = worker.design
      model         = "gpt-5"
      system_prompt = "Tenth."
    },
  ]
}

dynamic_worker "empty" {
  workers = []
}

output "slices_branches" {
  value = dynamic_worker.slices.work_branches
}

output "empty_branches" {
  value = dynamic_worker.empty.work_branches
}
`)

	planned := compileTestPlan(t, rootDir)

	dynNode := nodeByAddress(t, planned, "dynamic_worker.slices")
	parallelism, _ := dynNode.Config.GetAttr("parallelism").AsBigFloat().Int64()
	assert.Equal(t, int64(1), parallelism)

	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.design": {Address: "worker.design", Name: "design", WorkBranch: "sofa/run/design", CommitSHA: "abc123"},
		},
	})
	require.NoError(t, err)

	items, err := applyeval.EvalDynamicWorkerList(ctx, dynNode, workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.NoError(t, err)
	require.Len(t, items, 2)
	assert.Equal(t, []string{"2-second", "10-tenth"}, []string{items[0].Name, items[1].Name})

	emptyNode := nodeByAddress(t, planned, "dynamic_worker.empty")
	emptyItems, err := applyeval.EvalDynamicWorkerList(ctx, emptyNode, workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.NoError(t, err)
	assert.Empty(t, emptyItems)

	// A completed empty list publishes an empty branch list so downstream merges resolve.
	state := applyeval.RuntimeState{
		DynamicWorkers: map[string]applyeval.DynamicWorkerRuntimeResult{
			"dynamic_worker.slices": {
				Keys: []string{"2-second", "10-tenth"},
				Instances: map[string]applyeval.WorkerRuntimeResult{
					"2-second": {WorkBranch: "sofa/run/second"},
					"10-tenth": {WorkBranch: "sofa/run/tenth"},
				},
			},
			"dynamic_worker.empty": {Keys: []string{}, Instances: map[string]applyeval.WorkerRuntimeResult{}},
		},
	}
	doneCtx, err := applyeval.BuildEvalContext(planned, state)
	require.NoError(t, err)
	outputs, err := applyeval.EvalPlanOutputs(planned, doneCtx)
	require.NoError(t, err)
	branches := outputs["slices_branches"]
	require.Equal(t, 2, branches.LengthInt())
	assert.Equal(t, "sofa/run/second", branches.Index(cty.NumberIntVal(0)).AsString())
	assert.Equal(t, "sofa/run/tenth", branches.Index(cty.NumberIntVal(1)).AsString())
	assert.Equal(t, 0, outputs["empty_branches"].LengthInt())
}

func TestEvalMergeSourcesFlattensBlockReferences(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "alpha" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Alpha."
}

worker "beta" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Beta."
}

dynamic_worker "impl" {
  workers = [
    {
      name          = "one"
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Implement one."
    },
    {
      name          = "two"
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Implement two."
    },
  ]
}

merge "pre" {
  upstream = worker.alpha
  sources  = [worker.alpha]
}

merge "integrate" {
  upstream = worker.alpha
  sources  = [worker.alpha, worker.beta, merge.pre, dynamic_worker.impl]
}
`)

	planned := compileTestPlan(t, rootDir)
	integrate := nodeByAddress(t, planned, "merge.integrate")

	instances := map[string]applyeval.WorkerRuntimeResult{
		"two": {WorkBranch: "sofa/run-1/dynamic_worker.impl.two", CommitSHA: "2222222222222222222222222222222222222222"},
		"one": {WorkBranch: "sofa/run-1/dynamic_worker.impl.one", CommitSHA: "1111111111111111111111111111111111111111"},
	}
	state := applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.alpha": {WorkBranch: "sofa/run-1/worker.alpha", CommitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			"worker.beta":  {WorkBranch: "sofa/run-1/worker.beta", CommitSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		},
		Merges: map[string]applyeval.MergeRuntimeResult{
			"merge.pre": {WorkBranch: "sofa/run-1/merge.pre", CommitSHA: "cccccccccccccccccccccccccccccccccccccccc"},
		},
		DynamicWorkers: map[string]applyeval.DynamicWorkerRuntimeResult{
			// Keys are intentionally not sorted: expansion must follow the frozen dynamic key order.
			"dynamic_worker.impl": {Keys: []string{"two", "one"}, Instances: instances},
		},
	}

	ctx, err := applyeval.BuildEvalContext(planned, state)
	require.NoError(t, err)

	merged, err := applyeval.EvalMergeBase(ctx, integrate)
	require.NoError(t, err)
	assert.True(t, merged.SourcesKnown)
	assert.Equal(t, []string{
		"sofa/run-1/worker.alpha",
		"sofa/run-1/worker.beta",
		"sofa/run-1/merge.pre",
		"sofa/run-1/dynamic_worker.impl.two",
		"sofa/run-1/dynamic_worker.impl.one",
	}, merged.Sources)

	t.Run("sibling_unknown_defers_sources", func(t *testing.T) {
		pending := applyeval.RuntimeState{
			Workers: state.Workers,
			Merges:  state.Merges,
		}
		pendingCtx, err := applyeval.BuildEvalContext(planned, pending)
		require.NoError(t, err)

		partial, err := applyeval.EvalMergeBase(pendingCtx, integrate)
		require.NoError(t, err)
		assert.False(t, partial.SourcesKnown)
		assert.Nil(t, partial.Sources)
	})

	t.Run("zero_instance_expansion_is_known_empty", func(t *testing.T) {
		empty := applyeval.RuntimeState{
			Workers: state.Workers,
			Merges:  state.Merges,
			DynamicWorkers: map[string]applyeval.DynamicWorkerRuntimeResult{
				"dynamic_worker.impl": {Keys: []string{}, Instances: map[string]applyeval.WorkerRuntimeResult{}},
			},
		}
		emptyCtx, err := applyeval.BuildEvalContext(planned, empty)
		require.NoError(t, err)

		merged, err := applyeval.EvalMergeBase(emptyCtx, integrate)
		require.NoError(t, err)
		assert.True(t, merged.SourcesKnown)
		assert.Equal(t, []string{
			"sofa/run-1/worker.alpha",
			"sofa/run-1/worker.beta",
			"sofa/run-1/merge.pre",
		}, merged.Sources)
	})
}

func TestChildModuleDeferredValidationAndOutputs(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	childDir := filepath.Join(rootDir, "modules", "audit")

	writeHCLFile(t, filepath.Join(childDir, "main.sofa.hcl"), `
variable "branch_in" {
  type = string
  validation {
    condition     = startswith(var.branch_in, "sofa/")
    error_message = "branch_in must start with sofa/"
  }
}

variable "secret_note" {
  type      = string
  sensitive = true
}

source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

worker "review" {
  upstream      = { source = source.project, ref = var.branch_in }
  model         = "gpt-5"
  system_prompt = "Review branch"
  prompt        = "Note: ${var.secret_note}"
}

output "reviewed_branch" {
  value = worker.review.work_branch
}

output "audit_secret" {
  value = var.secret_note
}
`)

	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "prep" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Prep"
}

module "audit" {
  source      = "./modules/audit"
  branch_in   = worker.prep.work_branch
  secret_note = "child-secret-payload"
}

output "final_reviewed" {
  value = module.audit.reviewed_branch
}

output "final_secret" {
  value = module.audit.audit_secret
}
`)

	planned := compileTestPlan(t, rootDir)
	modNode := nodeByAddress(t, planned, "module.audit")

	// Case 1: Invalid runtime input violates child variable.validation -> returns exact error_message.
	badState := applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.prep": {
				WorkBranch: "feature/not-sofa-prefixed",
				CommitSHA:  "1111111111111111111111111111111111111111",
			},
		},
	}
	badCtx, err := applyeval.BuildEvalContext(planned, badState)
	require.NoError(t, err)
	_, err = applyeval.EvalModuleInputsAndValidate(badCtx, modNode)
	require.ErrorContains(t, err, "branch_in must start with sofa/")

	// Case 2: Valid runtime input passes validation, binds child Plan, materializes child worker inheriting parent sandbox/harness, and propagates child outputs.
	goodState := applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.prep": {
				WorkBranch: "sofa/run-1/worker.prep",
				CommitSHA:  "2222222222222222222222222222222222222222",
			},
		},
	}
	parentCtx, err := applyeval.BuildEvalContext(planned, goodState)
	require.NoError(t, err)
	bound, err := applyeval.EvalModuleInputsAndValidate(parentCtx, modNode)
	require.NoError(t, err)
	assert.Equal(t, "sofa/run-1/worker.prep", bound.Inputs["branch_in"].AsString())
	assert.True(t, bound.Inputs["secret_note"].HasMark(golden.SensitiveMark))

	childState := applyeval.RuntimeState{}
	childCtx, err := applyeval.BuildEvalContext(bound.Plan, childState, applyeval.WithParentPlans(planned))
	require.NoError(t, err)
	childWorkerCfg, err := applyeval.EvalReadyWorker(
		childCtx,
		nodeByAddress(t, bound.Plan, "worker.review"),
		applyeval.WithPlan(bound.Plan),
		applyeval.WithParentPlans(planned),
	)
	require.NoError(t, err)
	assert.Equal(t, "sofa/run-1/worker.prep", childWorkerCfg.UpstreamRef)
	assert.Equal(t, "https://github.com/example/sofa.git", childWorkerCfg.SourceURL)
	assert.Equal(t, "sandbox.go_env", childWorkerCfg.Sandbox.GetAttr("address").AsString())
	assert.Equal(t, "harness.copilot", childWorkerCfg.Harness.GetAttr("address").AsString())
	assert.True(t, childWorkerCfg.Prompt.HasMark(golden.SensitiveMark))

	childState.Workers = map[string]applyeval.WorkerRuntimeResult{
		"worker.review": {
			WorkBranch: "sofa/run-1/module.audit.worker.review",
			CommitSHA:  "3333333333333333333333333333333333333333",
		},
	}
	childDoneCtx, err := applyeval.BuildEvalContext(bound.Plan, childState, applyeval.WithParentPlans(planned))
	require.NoError(t, err)
	childOutputs, err := applyeval.EvalPlanOutputs(bound.Plan, childDoneCtx)
	require.NoError(t, err)
	assert.Equal(t, "sofa/run-1/module.audit.worker.review", childOutputs["reviewed_branch"].AsString())
	assert.True(t, childOutputs["audit_secret"].HasMark(golden.SensitiveMark))

	goodState.Modules = map[string]applyeval.ModuleRuntimeResult{
		"module.audit": {Outputs: childOutputs},
	}
	parentDoneCtx, err := applyeval.BuildEvalContext(planned, goodState)
	require.NoError(t, err)
	parentOutputs, err := applyeval.EvalPlanOutputs(planned, parentDoneCtx)
	require.NoError(t, err)
	assert.Equal(t, "sofa/run-1/module.audit.worker.review", parentOutputs["final_reviewed"].AsString())
	assert.True(t, parentOutputs["final_secret"].HasMark(golden.SensitiveMark))
	unmarkedFinalSecret, _ := parentOutputs["final_secret"].UnmarkDeep()
	assert.Equal(t, "child-secret-payload", unmarkedFinalSecret.AsString())
}

func TestChainedLocalsStaticForEachAndDefaultWorkerIterator(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "matrix" {
  for_each      = toset(["linux", "darwin"])
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Build ${each.key}"
}

locals {
  step1 = worker.matrix["linux"].work_branch
  step2 = "${local.step1}-step2"
  step3 = upper(local.step2)
  items = ["alpha", "beta"]
}

dynamic_worker "fanout" {
  workers = [
    for item in local.items : {
      name          = item
      upstream      = { source = source.project, ref = local.step1 }
      model         = "gpt-5"
      system_prompt = "Item ${item}=${item} from ${worker.matrix["darwin"].work_branch}"
    }
  ]
}

output "chained" {
  value = local.step3
}
`)

	planned := compileTestPlan(t, rootDir)
	state := applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.matrix[linux]": {
				WorkBranch: "sofa/run-1/linux",
				CommitSHA:  "1111111111111111111111111111111111111111",
			},
			"worker.matrix[darwin]": {
				WorkBranch: "sofa/run-1/darwin",
				CommitSHA:  "2222222222222222222222222222222222222222",
			},
		},
	}

	ctx, err := applyeval.BuildEvalContext(planned, state)
	require.NoError(t, err)

	dynNode := nodeByAddress(t, planned, "dynamic_worker.fanout")
	items, err := applyeval.EvalDynamicWorkerList(ctx, dynNode, workerspec.ResolveInheritedWorkerDefaults(ctx), applyeval.WithPlan(planned))
	require.NoError(t, err)
	require.Len(t, items, 2)
	assert.Equal(t, []string{"alpha", "beta"}, []string{items[0].Name, items[1].Name})

	alphaCfg := items[0].Config
	assert.Equal(t, "sofa/run-1/linux", alphaCfg.UpstreamRef)
	assert.Equal(t, "Item alpha=alpha from sofa/run-1/darwin", alphaCfg.SystemPrompt.AsString())

	outputs, err := applyeval.EvalPlanOutputs(planned, ctx)
	require.NoError(t, err)
	assert.Equal(t, "SOFA/RUN-1/LINUX-STEP2", outputs["chained"].AsString())
}

func TestDynamicWorkerSensitiveElementsBadLocalJSONAndForEachModule(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	childDir := filepath.Join(rootDir, "modules", "region")
	writeHCLFile(t, filepath.Join(childDir, "main.sofa.hcl"), `
variable "region_name" {
  type = string
}

variable "branch_in" {
  type = string
}

output "tag" {
  value = "${var.region_name}:${var.branch_in}"
}
`)

	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
variable "secret_val" {
  type      = string
  sensitive = true
  default   = "dyn-secret-xyz"
}

source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

go_tool "emit" {
  description = "Emit JSON"
  source = <<-GO
    import "context"
    type Input struct{}
    type Output struct {
      Key string `+"`json:\"key\"`"+`
    }
    func Invoke(context.Context, Input) (ToolResponse[Output], error) {
      return ToolResponse[Output]{Accepted: true}, nil
    }
  GO
}

worker "prep" {
  upstream          = source.project
  model             = "gpt-5"
  system_prompt     = "Prep"
  terminate_tool_id = go_tool.emit.id
}

locals {
  decoded = jsondecodewithtype(worker.prep.result, object({ key = string }))
  dyn_map = {
    one = {
      msg = var.secret_val
    }
  }
}

dynamic_worker "secret_fanout" {
  workers = [
    for key, value in local.dyn_map : {
      name          = key
      upstream      = worker.prep
      model         = "gpt-5"
      system_prompt = "Handle ${key}"
      prompt        = "Secret: ${value.msg}"
    }
  ]
}

module "region" {
  for_each    = toset(["east", "west"])
  source      = "./modules/region"
  region_name = each.key
  branch_in   = worker.prep.work_branch
}

output "east_tag" {
  value = module.region["east"].tag
}
`)

	planned := compileTestPlan(t, rootDir)

	// Invalid JSON from completed worker.prep must fail BuildEvalContext.
	badJSON := "{invalid-json"
	_, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.prep": {
				WorkBranch: "sofa/run-1/prep",
				CommitSHA:  "1111111111111111111111111111111111111111",
				Result:     &badJSON,
			},
		},
	})
	require.Error(t, err)

	// Valid JSON + sensitive dynamic_worker element + for_each module evaluation.
	goodJSON := `{"key":"ok"}`
	state := applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.prep": {
				WorkBranch: "sofa/run-1/prep",
				CommitSHA:  "1111111111111111111111111111111111111111",
				Result:     &goodJSON,
			},
		},
	}
	ctx, err := applyeval.BuildEvalContext(planned, state)
	require.NoError(t, err)

	dynNode := nodeByAddress(t, planned, "dynamic_worker.secret_fanout")
	items, err := applyeval.EvalDynamicWorkerList(ctx, dynNode, workerspec.ResolveInheritedWorkerDefaults(ctx), applyeval.WithPlan(planned))
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "one", items[0].Name)

	assert.True(t, corespec.IsSensitive(items[0].Value))

	instCfg := items[0].Config
	assert.True(t, instCfg.Prompt.HasMark(golden.SensitiveMark))
	unmarkedPrompt, _ := instCfg.Prompt.UnmarkDeep()
	assert.Equal(t, "Secret: dyn-secret-xyz", unmarkedPrompt.AsString())

	// Bind and evaluate for_each module.region[east]
	eastNode := nodeByAddress(t, planned, "module.region[east]")
	boundEast, err := applyeval.EvalModuleInputsAndValidate(ctx, eastNode)
	require.NoError(t, err)
	assert.Equal(t, "east", boundEast.Inputs["region_name"].AsString())
	assert.Equal(t, "sofa/run-1/prep", boundEast.Inputs["branch_in"].AsString())

	eastCtx, err := applyeval.BuildEvalContext(boundEast.Plan, applyeval.RuntimeState{}, applyeval.WithParentPlans(planned))
	require.NoError(t, err)
	eastOut, err := applyeval.EvalPlanOutputs(boundEast.Plan, eastCtx)
	require.NoError(t, err)
	assert.Equal(t, "east:sofa/run-1/prep", eastOut["tag"].AsString())

	state.Modules = map[string]applyeval.ModuleRuntimeResult{
		"module.region[east]": {Outputs: eastOut},
	}
	parentDoneCtx, err := applyeval.BuildEvalContext(planned, state)
	require.NoError(t, err)
	parentOut, err := applyeval.EvalPlanOutputs(planned, parentDoneCtx)
	require.NoError(t, err)
	assert.Equal(t, "east:sofa/run-1/prep", parentOut["east_tag"].AsString())
}

func TestStaticForEachMixedWithUnknownInWorkerAndModule(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	childDir := filepath.Join(rootDir, "modules", "region")
	writeHCLFile(t, filepath.Join(childDir, "main.sofa.hcl"), `
variable "tag" {
  type = string
}

output "tag" {
  value = var.tag
}
`)

	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
variable "region_secret" {
  type      = string
  sensitive = true
  default   = "us-east-secret"
}

source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "prep" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Prep"
}

worker "matrix" {
  for_each      = { linux = "amd64" }
  upstream      = worker.prep
  model         = "gpt-5"
  system_prompt = "Build ${each.key}"
  prompt        = "Build ${each.key}/${each.value} on ${worker.prep.work_branch} (${var.region_secret})"
}

module "region" {
  for_each = { east = "us-east-1" }
  source   = "./modules/region"
  tag      = "${each.key}-${each.value}-${worker.prep.work_branch}-${var.region_secret}"
}

output "east_tag" {
  value = module.region["east"].tag
}
`)

	exported := compileTestPlan(t, rootDir)
	encoded, err := plan.Marshal(exported)
	require.NoError(t, err)
	restored, err := plan.Unmarshal(encoded)
	require.NoError(t, err)

	state := applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.prep": {
				WorkBranch: "sofa/run-1/prep",
				CommitSHA:  "1111111111111111111111111111111111111111",
			},
		},
	}
	ctx, err := applyeval.BuildEvalContext(restored, state)
	require.NoError(t, err)

	matrixCfg, err := applyeval.EvalReadyWorker(ctx, nodeByAddress(t, restored, "worker.matrix[linux]"), applyeval.WithPlan(restored))
	require.NoError(t, err)
	assert.Equal(t, "sofa/run-1/prep", matrixCfg.UpstreamRef)
	assert.True(t, matrixCfg.Prompt.HasMark(golden.SensitiveMark))
	unmarkedPrompt, _ := matrixCfg.Prompt.UnmarkDeep()
	assert.Equal(t, "Build linux/amd64 on sofa/run-1/prep (us-east-secret)", unmarkedPrompt.AsString())

	boundEast, err := applyeval.EvalModuleInputsAndValidate(ctx, nodeByAddress(t, restored, "module.region[east]"))
	require.NoError(t, err)
	assert.True(t, boundEast.Inputs["tag"].HasMark(golden.SensitiveMark))
	unmarkedTag, _ := boundEast.Inputs["tag"].UnmarkDeep()
	assert.Equal(t, "east-us-east-1-sofa/run-1/prep-us-east-secret", unmarkedTag.AsString())

	eastCtx, err := applyeval.BuildEvalContext(boundEast.Plan, applyeval.RuntimeState{}, applyeval.WithParentPlans(restored))
	require.NoError(t, err)
	eastOut, err := applyeval.EvalPlanOutputs(boundEast.Plan, eastCtx)
	require.NoError(t, err)
	assert.True(t, eastOut["tag"].HasMark(golden.SensitiveMark))

	// Also verify sensitive each.value mark survives Marshal/Unmarshal and propagates into EvalReadyWorker and EvalModuleInputsAndValidate.
	sensNodes := restored.Nodes()
	for i := range sensNodes {
		switch sensNodes[i].Address {
		case "worker.matrix[linux]":
			attrs := sensNodes[i].Config.AsValueMap()
			attrs["each"] = cty.ObjectVal(map[string]cty.Value{
				"key":   cty.StringVal("linux"),
				"value": corespec.MarkSensitive(cty.StringVal("secret-arch")),
			})
			attrs["deferred_expression"] = cty.StringVal(`{
  upstream     = worker.prep
  sandbox = sandbox.go_env
  harness = harness.copilot
  model = "gpt-5"
  system_prompt = "Build ${each.key}"
  prompt = "Arch=${each.value}"
}`)
			sensNodes[i].Config = cty.ObjectVal(attrs)
		case "module.region[east]":
			attrs := sensNodes[i].Config.AsValueMap()
			attrs["each"] = cty.ObjectVal(map[string]cty.Value{
				"key":   cty.StringVal("east"),
				"value": corespec.MarkSensitive(cty.StringVal("secret-az")),
			})
			sensNodes[i].Config = cty.ObjectVal(attrs)
			sensNodes[i].Module.InputExprs["tag"] = `"${each.key}-${each.value}-${worker.prep.work_branch}"`
		}
	}
	sensPlan, err := plan.New(plan.Args{
		Directory:        restored.Directory(),
		BundlePath:       restored.BundlePath(),
		Nodes:            sensNodes,
		Outputs:          restored.Outputs(),
		Context:          restored.Context(),
		LocalExpressions: restored.LocalExpressions(),
		Tools:            restored.Tools(),
	})
	require.NoError(t, err)
	sensBytes, err := plan.Marshal(sensPlan)
	require.NoError(t, err)
	sensRestored, err := plan.Unmarshal(sensBytes)
	require.NoError(t, err)

	sensCtx, err := applyeval.BuildEvalContext(sensRestored, state)
	require.NoError(t, err)
	sensWorkerCfg, err := applyeval.EvalReadyWorker(sensCtx, nodeByAddress(t, sensRestored, "worker.matrix[linux]"), applyeval.WithPlan(sensRestored))
	require.NoError(t, err)
	assert.True(t, sensWorkerCfg.Prompt.HasMark(golden.SensitiveMark))
	unmarkedSensPrompt, _ := sensWorkerCfg.Prompt.UnmarkDeep()
	assert.Equal(t, "Arch=secret-arch", unmarkedSensPrompt.AsString())

	sensModBound, err := applyeval.EvalModuleInputsAndValidate(sensCtx, nodeByAddress(t, sensRestored, "module.region[east]"))
	require.NoError(t, err)
	assert.True(t, sensModBound.Inputs["tag"].HasMark(golden.SensitiveMark))
	unmarkedSensTag, _ := sensModBound.Inputs["tag"].UnmarkDeep()
	assert.Equal(t, "east-secret-az-sofa/run-1/prep", unmarkedSensTag.AsString())
}

func TestQCNestedGatekeeperPlanRoundTripAndDynamicApplyEval(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	archiveDir := t.TempDir()
	extractDir := t.TempDir()

	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "golang:1.27"
}

harness "copilot" {}

go_tool "discover_checks" {
  description = "Discover checks"
  source = <<-GO
    import "context"
    type Input struct{}
    type Output struct {
      Checks map[string]string `+"`json:\"checks\"`"+`
    }
    func Invoke(context.Context, Input) (ToolResponse[Output], error) {
      return ToolResponse[Output]{Accepted: true}, nil
    }
  GO
}

worker "discover" {
  upstream          = source.project
  sandbox           = sandbox.go_env
  harness           = harness.copilot
  model             = "gpt-5"
  system_prompt     = "Discover checks"
  terminate_tool_id = go_tool.discover_checks.id
  qc {
    profile                = "opus-audit"
    max_gatekeeper_reworks = 0
    max_qc_negotiation_rounds = 11
    gatekeeper "lint" {
      command = ["go", "vet", "./..."]
    }
  }
}

dynamic_worker "verify" {
  workers = [
    for check_key, check_command in jsondecodewithtype(
      worker.discover.result,
      object({ checks = map(string) })
    ).checks : {
      name          = check_key
      upstream      = worker.discover
      sandbox       = sandbox.go_env
      harness       = harness.copilot
      model         = "gpt-5"
      system_prompt = "Verify ${check_key}"

      qc = {
        max_gatekeeper_reworks = 4
        max_qc_negotiation_rounds = 0
        gatekeepers = [
          {
            name    = "unit"
            command = ["go", "test", "-run", check_command]
          },
        ]
      }
    }
  ]
}
`)

	exported := compileTestPlan(t, rootDir)
	archivePath := filepath.Join(archiveDir, "qc-gk.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, exported, plan.ArchiveSource{ConfigDir: rootDir}))
	loaded, err := plan.LoadArchive(archivePath, extractDir, plan.LoadArchiveOptions{})
	require.NoError(t, err)

	planned := loaded.Plan
	discoverResult := `{"checks":{"auth":"TestAuth"}}`
	state := applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.project": {CommitSHA: "1111111111111111111111111111111111111111"},
		},
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.discover": {
				WorkBranch: "sofa/run-1/worker.discover",
				CommitSHA:  "2222222222222222222222222222222222222222",
				Result:     &discoverResult,
			},
		},
	}

	ctx, err := applyeval.BuildEvalContext(planned, state, applyeval.WithBaseDir(extractDir))
	require.NoError(t, err)

	discoverCfg, err := applyeval.EvalReadyWorker(ctx, nodeByAddress(t, planned, "worker.discover"), applyeval.WithPlan(planned))
	require.NoError(t, err)
	require.NotNil(t, discoverCfg.QC)
	assert.Equal(t, "sandbox.go_env", workerspec.BlockAddress(discoverCfg.Sandbox),
		"qc has no sandbox dimension: it always runs in the owning worker sandbox")
	assert.Equal(t, "opus-audit", discoverCfg.QC.Profile)
	assert.Equal(t, 0, discoverCfg.QC.MaxGatekeeperReworks)
	assert.True(t, discoverCfg.QC.MaxGatekeeperReworksSet)
	assert.Equal(t, 11, discoverCfg.QC.MaxQCNegotiationRounds)
	assert.Equal(t, 0, discoverCfg.QC.Criteria.LengthInt())
	require.Len(t, discoverCfg.QC.Gatekeepers, 1)
	assert.Equal(t, "lint", discoverCfg.QC.Gatekeepers[0].Name)
	assert.Equal(t, []string{"go", "vet", "./..."}, discoverCfg.QC.Gatekeepers[0].Command)

	dynNode := nodeByAddress(t, planned, "dynamic_worker.verify")
	items, err := applyeval.EvalDynamicWorkerList(ctx, dynNode, workerspec.ResolveInheritedWorkerDefaults(ctx), applyeval.WithPlan(planned))
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "auth", items[0].Name)

	authCfg := items[0].Config
	require.NotNil(t, authCfg.QC)
	assert.Equal(t, "sandbox.go_env", workerspec.BlockAddress(authCfg.Sandbox))
	assert.Equal(t, 4, authCfg.QC.MaxGatekeeperReworks)
	assert.True(t, authCfg.QC.MaxGatekeeperReworksSet)
	assert.Equal(t, 0, authCfg.QC.MaxQCNegotiationRounds)
	require.Len(t, authCfg.QC.Gatekeepers, 1)
	assert.Equal(t, "unit", authCfg.QC.Gatekeepers[0].Name)
	assert.Equal(t, []string{"go", "test", "-run", "TestAuth"}, authCfg.QC.Gatekeepers[0].Command)
}

func TestQCMaxNegotiationRoundsDelayedDynamicApplyValidation(t *testing.T) {
	t.Parallel()

	baseHCL := `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "golang:1.27"
}

harness "copilot" {}

go_tool "discover_checks" {
  description = "Discover checks"
  source = <<-GO
    import "context"
    type Input struct{}
    type Output struct {
      Checks map[string]string ` + "`json:\"checks\"`" + `
    }
    func Invoke(context.Context, Input) (ToolResponse[Output], error) {
      return ToolResponse[Output]{Accepted: true}, nil
    }
  GO
}

worker "discover" {
  upstream          = source.project
  sandbox           = sandbox.go_env
  harness           = harness.copilot
  model             = "gpt-5"
  system_prompt     = "Discover checks"
  terminate_tool_id = go_tool.discover_checks.id
}

dynamic_worker "verify" {
  workers = [
    for check_key, check_value in jsondecodewithtype(
      worker.discover.result,
      object({ checks = map(string) })
    ).checks : {
      name          = check_key
      upstream      = worker.discover
      sandbox       = sandbox.go_env
      harness       = harness.copilot
      model         = "gpt-5"
      system_prompt = "Verify ${check_key}"
      qc = {
        criteria = { quality = "ok" }
        max_qc_negotiation_rounds = %s
      }
    }
  ]
}
`

	for _, tc := range []struct {
		name    string
		expr    string
		want    int
		wantErr string
	}{
		{name: "zero disables negotiation", expr: "0", want: 0},
		{name: "positive legal value", expr: "6", want: 6},
		{name: "negative value is rejected at apply", expr: "length(check_value) - 8", wantErr: "must be non-negative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rootDir := t.TempDir()
			writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), fmt.Sprintf(baseHCL, tc.expr))
			exported := compileTestPlan(t, rootDir)
			discoverResult := `{"checks":{"auth":"x"}}`
			state := applyeval.RuntimeState{
				Sources: map[string]applyeval.SourceRuntimeState{
					"source.project": {CommitSHA: "1111111111111111111111111111111111111111"},
				},
				Workers: map[string]applyeval.WorkerRuntimeResult{
					"worker.discover": {
						WorkBranch: "sofa/run-1/worker.discover",
						CommitSHA:  "2222222222222222222222222222222222222222",
						Result:     &discoverResult,
					},
				},
			}
			ctx, err := applyeval.BuildEvalContext(exported, state)
			require.NoError(t, err)
			items, err := applyeval.EvalDynamicWorkerList(
				ctx,
				nodeByAddress(t, exported, "dynamic_worker.verify"),
				workerspec.ResolveInheritedWorkerDefaults(ctx),
				applyeval.WithPlan(exported),
			)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, items, 1)
			require.Equal(t, tc.want, items[0].Config.QC.MaxQCNegotiationRounds)
		})
	}
}

func TestQCMaxNegotiationRoundsLegacyPlanDefaultsToTen(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "go_env" {
  runtime = "podman"
  image   = "golang:1.27"
}
harness "copilot" {}
worker "implement" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.copilot
  model         = "gpt-5"
  system_prompt = "Implement"
  qc {
    criteria                  = { quality = "ok" }
    max_qc_negotiation_rounds = 3
  }
}
`)
	exported := compileTestPlan(t, rootDir)
	node := nodeByAddress(t, exported, "worker.implement")
	config := node.Config
	configMap := config.AsValueMap()
	qc := configMap["qc"]
	qcMap := qc.AsValueMap()
	delete(qcMap, "max_qc_negotiation_rounds")
	configMap["qc"] = cty.ObjectVal(qcMap)
	node.Config = cty.ObjectVal(configMap)

	state := applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.project": {CommitSHA: "1111111111111111111111111111111111111111"},
		},
	}
	ctx, err := applyeval.BuildEvalContext(exported, state)
	require.NoError(t, err)
	cfg, err := applyeval.EvalReadyWorker(ctx, node, applyeval.WithPlan(exported))
	require.NoError(t, err)
	require.NotNil(t, cfg.QC)
	require.Equal(t, workerspec.DefaultMaxQCNegotiationRounds, cfg.QC.MaxQCNegotiationRounds)
}

func TestQCLegacyPlanSandboxKeyIsIgnored(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "go_env" {
  runtime = "podman"
  image   = "golang:1.27"
}
harness "copilot" {}
worker "implement" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.copilot
  model         = "gpt-5"
  system_prompt = "Implement"
  qc {
    profile  = "opus-audit"
    criteria = { quality = "ok" }
  }
}
`)
	exported := compileTestPlan(t, rootDir)
	node := nodeByAddress(t, exported, "worker.implement")
	configMap := node.Config.AsValueMap()
	qcMap := configMap["qc"].AsValueMap()
	require.NotContains(t, qcMap, "sandbox")
	// A legacy .sofaplan may still carry the removed key; apply must decode it cleanly and
	// must never treat it as a QC sandbox.
	qcMap["sandbox"] = cty.NullVal(cty.EmptyObject)
	configMap["qc"] = cty.ObjectVal(qcMap)
	node.Config = cty.ObjectVal(configMap)

	state := applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.project": {CommitSHA: "1111111111111111111111111111111111111111"},
		},
	}
	ctx, err := applyeval.BuildEvalContext(exported, state)
	require.NoError(t, err)
	cfg, err := applyeval.EvalReadyWorker(ctx, node, applyeval.WithPlan(exported))
	require.NoError(t, err)
	require.NotNil(t, cfg.QC)
	require.Equal(t, "opus-audit", cfg.QC.Profile)
	require.Equal(t, "sandbox.go_env", workerspec.BlockAddress(cfg.Sandbox))
}

func TestApplyEvalPreservesNormalizedExternalSkillDirectoriesAcrossDeferredEval(t *testing.T) {
	t.Parallel()

	workspace := t.TempDir()
	rootDir := filepath.Join(workspace, "wf")
	extDir := filepath.Join(workspace, "ext-skills")
	extractDir := t.TempDir()
	archivePath := filepath.Join(t.TempDir(), "ext.sofaplan")

	require.NoError(t, os.MkdirAll(filepath.Join(rootDir, "skills", "local"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(rootDir, "skills", "local", "SKILL.md"), []byte("# Local\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(extDir, "ext"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(extDir, "ext", "SKILL.md"), []byte("# Ext\n"), 0o644))

	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}
sandbox "go_env" {
  runtime = "podman"
  image   = "alpine:latest"
}
harness "copilot" {}
worker "implement" {
  upstream          = source.project
  model             = "gpt-5"
  system_prompt     = "Implement"
  skill_directories = ["./skills", "../ext-skills", "/workspace/.agents/skills"]
  qc {
    skill_directories = ["../ext-skills"]
    criteria = {
      ok = "check"
    }
  }
}
`)

	exported := compileTestPlan(t, rootDir)
	require.NoError(t, plan.SaveArchive(archivePath, exported, plan.ArchiveSource{ConfigDir: rootDir}))
	loaded, err := plan.LoadArchive(archivePath, extractDir, plan.LoadArchiveOptions{})
	require.NoError(t, err)

	planned := loaded.Plan
	state := applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.project": {CommitSHA: "1111111111111111111111111111111111111111"},
		},
	}
	ctx, err := applyeval.BuildEvalContext(planned, state, applyeval.WithBaseDir(extractDir))
	require.NoError(t, err)

	cfg, err := applyeval.EvalReadyWorker(ctx, nodeByAddress(t, planned, "worker.implement"), applyeval.WithPlan(planned))
	require.NoError(t, err)
	require.Len(t, cfg.SkillDirectories, 3)
	assert.Equal(t, "config/skills", cfg.SkillDirectories[0])
	assert.True(t, strings.HasPrefix(cfg.SkillDirectories[1], "external_skills/"))
	assert.Equal(t, "/workspace/.agents/skills", cfg.SkillDirectories[2])
	require.NotNil(t, cfg.QC)
	require.Len(t, cfg.QC.SkillDirectories, 1)
	assert.Equal(t, cfg.SkillDirectories[1], cfg.QC.SkillDirectories[0])
}

func TestEndToEndHostSandboxRelativeArtifactPaths(t *testing.T) {
	t.Parallel()

	planHCL := func(sandboxBlock, sandboxRef string) string {
		return `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

` + sandboxBlock + `

harness "copilot" {}

model_provider "main" {
  type     = "openai"
  endpoint = "https://api.example.com/v1"
  api_key  = "sk-test-token"
}

worker "design" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Design carefully"

  artifact "spec_doc" {
    type        = "file"
    path        = "docs/spec.md"
    description = "Specification document"
  }
}

worker "impl" {
  upstream      = worker.design
  sandbox       = ` + sandboxRef + `
  model         = "gpt-5"
  system_prompt = "Implement carefully"
  prompt        = "Read ${import_artifact.spec.path} and write ${artifact("log").path}"

  import_artifact "spec" {
    desc    = "Approved specification"
    path    = "spec.md"
    sources = [worker.design.artifact.spec_doc]
  }

  artifact "log" {
    type        = "file"
    path        = "logs/impl.txt"
    description = "Implementation log"
  }
}

dynamic_worker "fan" {
  workers = [
    for item in ["a"] : {
      name          = item
      upstream      = worker.design
      sandbox       = ` + sandboxRef + `
      model         = "gpt-5"
      system_prompt = "Fan out"
      prompt        = "Task ${item}: ${import_artifact.spec.path} -> ${artifact("rep").path}"

      imports = {
        spec = {
          desc    = "Approved specification"
          path    = "spec.md"
          sources = [worker.design.artifact.spec_doc]
        }
      }

      artifacts = {
        rep = {
          type        = "file"
          path        = "reports/task.json"
          description = "Task report"
        }
      }
    }
  ]
}
`
	}

	cases := []struct {
		name                string
		sandboxBlock        string
		sandboxRef          string
		importsPath         string
		artifactPath        string
		dynamicArtifactPath string
	}{
		{
			name: "host sandbox",
			sandboxBlock: `sandbox "dev" {
  runtime = "host"
}`,
			sandboxRef:          "sandbox.dev",
			importsPath:         ".sofa/imports/spec.md",
			artifactPath:        ".sofa/artifacts/logs/impl.txt",
			dynamicArtifactPath: ".sofa/artifacts/reports/task.json",
		},
		{
			name: "container sandbox",
			sandboxBlock: `sandbox "dev" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}`,
			sandboxRef:          "sandbox.dev",
			importsPath:         "/.sofa/ro/imports/spec.md",
			artifactPath:        "/.sofa/rw/artifacts/logs/impl.txt",
			dynamicArtifactPath: "/.sofa/rw/artifacts/reports/task.json",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rootDir := t.TempDir()
			archiveDir := t.TempDir()
			extractDir := t.TempDir()
			writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), planHCL(tc.sandboxBlock, tc.sandboxRef))

			exported := compileTestPlan(t, rootDir)
			archivePath := filepath.Join(archiveDir, "run.sofaplan")
			require.NoError(t, plan.SaveArchive(archivePath, exported, plan.ArchiveSource{ConfigDir: rootDir}))
			loadedArchive, err := plan.LoadArchive(archivePath, extractDir, plan.LoadArchiveOptions{})
			require.NoError(t, err)
			require.NoError(t, os.RemoveAll(rootDir))
			require.NoError(t, os.Remove(filepath.Join(loadedArchive.ConfigDir, "main.sofa.hcl")))

			planned := loadedArchive.Plan

			// Neither block sets sandbox: the planner must have injected the single root sandbox.
			assert.Contains(t, nodeByAddress(t, planned, "worker.impl").Dependencies, "sandbox.dev")
			assert.Contains(t, nodeByAddress(t, planned, "dynamic_worker.fan").Dependencies, "sandbox.dev")

			state := applyeval.RuntimeState{
				Sources: map[string]applyeval.SourceRuntimeState{
					"source.project": {CommitSHA: "1111111111111111111111111111111111111111"},
				},
				Workers: map[string]applyeval.WorkerRuntimeResult{
					"worker.design": {
						WorkBranch: "sofa/run-1/worker.design",
						CommitSHA:  "2222222222222222222222222222222222222222",
						Artifacts: map[string]applyeval.ArtifactRuntimeState{
							"spec_doc": {
								ID:            "art-spec-doc-001",
								Name:          "spec_doc",
								Type:          "file",
								RelPath:       "docs/spec.md",
								ContainerPath: "/.sofa/rw/artifacts/docs/spec.md",
								Description:   "Specification document",
							},
						},
					},
				},
				DynamicWorkers: map[string]applyeval.DynamicWorkerRuntimeResult{},
				Merges:         map[string]applyeval.MergeRuntimeResult{},
				Modules:        map[string]applyeval.ModuleRuntimeResult{},
			}

			ctx, err := applyeval.BuildEvalContext(planned, state, applyeval.WithBaseDir(extractDir))
			require.NoError(t, err)

			implCfg, err := applyeval.EvalReadyWorker(ctx, nodeByAddress(t, planned, "worker.impl"), applyeval.WithPlan(planned))
			require.NoError(t, err)
			require.True(t, implCfg.Prompt.IsWhollyKnown())
			assert.Equal(t,
				"Read "+tc.importsPath+" and write "+tc.artifactPath,
				implCfg.Prompt.AsString())
			require.Contains(t, implCfg.Imports, "spec")
			assert.Equal(t, "spec.md", implCfg.Imports["spec"].Path)
			assert.Equal(t, "/.sofa/ro/imports/spec.md", implCfg.Imports["spec"].ContainerPath())

			dynNode := nodeByAddress(t, planned, "dynamic_worker.fan")
			items, err := applyeval.EvalDynamicWorkerList(ctx, dynNode, workerspec.ResolveInheritedWorkerDefaults(ctx), applyeval.WithPlan(planned))
			require.NoError(t, err)
			require.Len(t, items, 1)
			require.Equal(t, "a", items[0].Name)

			instanceCfg := items[0].Config
			assert.Equal(t,
				"Task a: "+tc.importsPath+" -> "+tc.dynamicArtifactPath,
				instanceCfg.Prompt.AsString())
			require.Contains(t, instanceCfg.Imports, "spec")
			assert.Equal(t, "spec.md", instanceCfg.Imports["spec"].Path)
		})
	}
}

// TestEndToEndRootSandboxSingletonInheritsRelativePaths proves that a path-bearing
// worker and a dynamic_worker content block that omit their own sandbox still resolve
// artifact and import paths against the single root sandbox inherited through the DAG.
// Everything is evaluated from a reloaded on-disk archive, mirroring apply-time behaviour.
func TestEndToEndRootSandboxSingletonInheritsRelativePaths(t *testing.T) {
	t.Parallel()

	planHCL := func(sandboxBlock string) string {
		return `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

` + sandboxBlock + `

harness "copilot" {}

model_provider "main" {
  type     = "openai"
  endpoint = "https://api.example.com/v1"
  api_key  = "sk-test-token"
}

worker "design" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Design carefully"

  artifact "spec_doc" {
    type        = "file"
    path        = "docs/spec.md"
    description = "Specification document"
  }
}

worker "impl" {
  upstream      = worker.design
  model         = "gpt-5"
  system_prompt = "Implement carefully"
  prompt        = "Read ${import_artifact.in.path} and write ${artifact("summary").path}"

  import_artifact "in" {
    desc    = "Approved specification"
    sources = [worker.design.artifact.spec_doc]
  }

  artifact "summary" {
    type        = "file"
    path        = "summary.md"
    description = "Implementation summary"
  }
}

dynamic_worker "fan" {
  workers = [
    for item in ["a"] : {
      name          = item
      upstream      = worker.design
      model         = "gpt-5"
      system_prompt = "Fan out"
      prompt        = "Task ${item}: ${import_artifact.in.path} -> ${artifact("report").path}"

      imports = {
        in = {
          desc    = "Approved specification"
          sources = [worker.design.artifact.spec_doc]
        }
      }

      artifacts = {
        report = {
          type        = "file"
          path        = "reports/summary.md"
          description = "Task report"
        }
      }
    }
  ]
}
`
	}

	cases := []struct {
		name                string
		sandboxBlock        string
		host                bool
		importsPath         string
		artifactPath        string
		dynamicArtifactPath string
	}{
		{
			name: "host singleton inherited",
			sandboxBlock: `sandbox "dev" {
  runtime = "host"
}`,
			host:                true,
			importsPath:         ".sofa/imports/in",
			artifactPath:        ".sofa/artifacts/summary.md",
			dynamicArtifactPath: ".sofa/artifacts/reports/summary.md",
		},
		{
			name: "container singleton inherited",
			sandboxBlock: `sandbox "dev" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}`,
			host:                false,
			importsPath:         "/.sofa/ro/imports/in",
			artifactPath:        "/.sofa/rw/artifacts/summary.md",
			dynamicArtifactPath: "/.sofa/rw/artifacts/reports/summary.md",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rootDir := t.TempDir()
			archiveDir := t.TempDir()
			extractDir := t.TempDir()
			writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), planHCL(tc.sandboxBlock))

			exported := compileTestPlan(t, rootDir)
			archivePath := filepath.Join(archiveDir, "run.sofaplan")
			require.NoError(t, plan.SaveArchive(archivePath, exported, plan.ArchiveSource{ConfigDir: rootDir}))
			loadedArchive, err := plan.LoadArchive(archivePath, extractDir, plan.LoadArchiveOptions{})
			require.NoError(t, err)
			require.NoError(t, os.RemoveAll(rootDir))
			require.NoError(t, os.Remove(filepath.Join(loadedArchive.ConfigDir, "main.sofa.hcl")))

			planned := loadedArchive.Plan
			state := applyeval.RuntimeState{
				Sources: map[string]applyeval.SourceRuntimeState{
					"source.project": {CommitSHA: "1111111111111111111111111111111111111111"},
				},
				Workers: map[string]applyeval.WorkerRuntimeResult{
					"worker.design": {
						WorkBranch: "sofa/run-1/worker.design",
						CommitSHA:  "2222222222222222222222222222222222222222",
						Artifacts: map[string]applyeval.ArtifactRuntimeState{
							"spec_doc": {
								ID:            "art-spec-doc-001",
								Name:          "spec_doc",
								Type:          "file",
								RelPath:       "docs/spec.md",
								ContainerPath: "/.sofa/rw/artifacts/docs/spec.md",
								Description:   "Specification document",
							},
						},
					},
				},
				DynamicWorkers: map[string]applyeval.DynamicWorkerRuntimeResult{},
				Merges:         map[string]applyeval.MergeRuntimeResult{},
				Modules:        map[string]applyeval.ModuleRuntimeResult{},
			}

			ctx, err := applyeval.BuildEvalContext(planned, state, applyeval.WithBaseDir(extractDir))
			require.NoError(t, err)

			implCfg, err := applyeval.EvalReadyWorker(ctx, nodeByAddress(t, planned, "worker.impl"), applyeval.WithPlan(planned))
			require.NoError(t, err)
			require.True(t, implCfg.Prompt.IsWhollyKnown())
			assert.Equal(t,
				"Read "+tc.importsPath+" and write "+tc.artifactPath,
				implCfg.Prompt.AsString())
			require.Contains(t, implCfg.Artifacts, "summary")
			assert.Equal(t, tc.artifactPath, implCfg.Artifacts["summary"].ArtifactPathFor(nibbrand.DefaultSofa(), tc.host))
			require.Contains(t, implCfg.Imports, "in")
			assert.Equal(t, tc.importsPath, implCfg.Imports["in"].ImportPath(tc.host))

			dynNode := nodeByAddress(t, planned, "dynamic_worker.fan")
			items, err := applyeval.EvalDynamicWorkerList(ctx, dynNode, workerspec.ResolveInheritedWorkerDefaults(ctx), applyeval.WithPlan(planned))
			require.NoError(t, err)
			require.Len(t, items, 1)
			require.Equal(t, "a", items[0].Name)

			instanceCfg := items[0].Config
			assert.Equal(t,
				"Task a: "+tc.importsPath+" -> "+tc.dynamicArtifactPath,
				instanceCfg.Prompt.AsString())
			require.Contains(t, instanceCfg.Artifacts, "report")
			assert.Equal(t, tc.dynamicArtifactPath, instanceCfg.Artifacts["report"].ArtifactPathFor(nibbrand.DefaultSofa(), tc.host))
			require.Contains(t, instanceCfg.Imports, "in")
			assert.Equal(t, tc.importsPath, instanceCfg.Imports["in"].ImportPath(tc.host))
		})
	}
}

func TestWorkerCheckpointThresholdsSurvivePlanArchiveLoad(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	archivePath := filepath.Join(t.TempDir(), "checkpoint-thresholds.sofaplan")
	extractDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "checkpointed" {
  upstream                    = source.project
  model                       = "gpt-5"
  system_prompt               = "Keep checkpoint state."
  checkpoint_every_tool_calls = 75
  checkpoint_interval         = "90s"
}
`)

	planned := compileTestPlan(t, rootDir)
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{ConfigDir: rootDir}))
	loaded, err := plan.LoadArchive(archivePath, extractDir, plan.LoadArchiveOptions{})
	require.NoError(t, err)

	cfg, err := applyeval.EvalReadyWorker(
		&hcl.EvalContext{},
		nodeByAddress(t, loaded.Plan, "worker.checkpointed"),
		applyeval.WithPlan(loaded.Plan),
	)
	require.NoError(t, err)
	require.Equal(t, 75, cfg.CheckpointToolCalls)
	require.Equal(t, 90*time.Second, cfg.CheckpointInterval)
}

func TestDeferredWorkerObjectCheckpointThresholdsValidation(t *testing.T) {
	t.Parallel()

	planned := workerspec.Config{
		CheckpointToolCalls: workerspec.DefaultCheckpointToolCalls,
		CheckpointInterval:  workerspec.DefaultCheckpointInterval,
	}
	tests := []struct {
		name        string
		calls       int64
		interval    string
		wantErrPart string
	}{
		{name: "valid", calls: 37, interval: "13m"},
		{name: "zero calls", calls: 0, interval: "13m", wantErrPart: "checkpoint_every_tool_calls must be positive"},
		{name: "negative calls", calls: -1, interval: "13m", wantErrPart: "checkpoint_every_tool_calls must be positive"},
		{name: "zero interval", calls: 37, interval: "0s", wantErrPart: "checkpoint_interval must be a positive duration"},
		{name: "negative interval", calls: 37, interval: "-5m", wantErrPart: "checkpoint_interval must be a positive duration"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			value := cty.ObjectVal(map[string]cty.Value{
				"checkpoint_every_tool_calls": cty.NumberIntVal(tc.calls),
				"checkpoint_interval":         cty.StringVal(tc.interval),
			})
			cfg, err := applyeval.DecodeWorkerConfigFromDeferredObjectForTest(
				value,
				planned,
				"dynamic_worker.fanout[item]",
			)
			if tc.wantErrPart != "" {
				require.ErrorContains(t, err, tc.wantErrPart)
				return
			}
			require.NoError(t, err)
			require.Equal(t, int(tc.calls), cfg.CheckpointToolCalls)
			require.Equal(t, 13*time.Minute, cfg.CheckpointInterval)
		})
	}
}

func TestDelayedDynamicWorkerCheckpointThresholdsValidation(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "seed" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Seed"
}

dynamic_worker "fanout" {
  workers = [
    for item in jsondecodewithtype(worker.seed.work_branch, list(object({ calls = number, interval = string }))) : {
      name                        = "item"
      upstream                    = worker.seed
      model                       = "gpt-5"
      system_prompt               = "Delayed item"
      checkpoint_every_tool_calls = item.calls
      checkpoint_interval         = item.interval
    }
  ]
}
`)

	planned := compileTestPlan(t, rootDir)
	tests := []struct {
		name        string
		workBranch  string
		wantErrPart string
	}{
		{name: "valid", workBranch: `[{"calls":37,"interval":"13m"}]`},
		{name: "zero calls", workBranch: `[{"calls":0,"interval":"13m"}]`, wantErrPart: "checkpoint_every_tool_calls must be positive"},
		{name: "negative calls", workBranch: `[{"calls":-1,"interval":"13m"}]`, wantErrPart: "checkpoint_every_tool_calls must be positive"},
		{name: "zero interval", workBranch: `[{"calls":37,"interval":"0s"}]`, wantErrPart: "checkpoint_interval must be a positive duration"},
		{name: "negative interval", workBranch: `[{"calls":37,"interval":"-5m"}]`, wantErrPart: "checkpoint_interval must be a positive duration"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := applyeval.RuntimeState{
				Workers: map[string]applyeval.WorkerRuntimeResult{
					"worker.seed": {
						WorkBranch: tc.workBranch,
						CommitSHA:  "1111111111111111111111111111111111111111",
					},
				},
			}
			ctx, err := applyeval.BuildEvalContext(planned, state)
			require.NoError(t, err)

			items, err := applyeval.EvalDynamicWorkerList(
				ctx,
				nodeByAddress(t, planned, "dynamic_worker.fanout"),
				workerspec.ResolveInheritedWorkerDefaults(ctx),
				applyeval.WithPlan(planned),
			)
			if tc.wantErrPart != "" {
				require.ErrorContains(t, err, tc.wantErrPart)
				return
			}
			require.NoError(t, err)
			require.Len(t, items, 1)
			require.Equal(t, 37, items[0].Config.CheckpointToolCalls)
			require.Equal(t, 13*time.Minute, items[0].Config.CheckpointInterval)
		})
	}
}

func newActionTestPlan(t *testing.T, nodes ...plan.NodeSpec) *plan.Plan {
	t.Helper()
	planned, err := plan.New(plan.Args{
		Directory:  t.TempDir(),
		BundlePath: "config",
		Nodes:      nodes,
	})
	require.NoError(t, err)
	return planned
}

func actionNodeConfig(actionType, name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"type": cty.StringVal(actionType),
		"name": cty.StringVal(name),
	})
}

func TestParseNodeAddressThreeSegments(t *testing.T) {
	t.Parallel()
	planned := newActionTestPlan(t, plan.NodeSpec{
		Address: "action.tool.list_files",
		Kind:    "action",
		Config:  actionNodeConfig("tool", "list_files"),
	})
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	actionVal := ctx.Variables["action"]
	require.True(t, actionVal.Type().IsObjectType())
	require.True(t, actionVal.Type().HasAttribute("tool"))
	assert.False(t, actionVal.Type().HasAttribute("tool.list_files"))

	toolVal := actionVal.GetAttr("tool")
	require.True(t, toolVal.Type().IsObjectType())
	require.True(t, toolVal.Type().HasAttribute("list_files"))

	listVal := toolVal.GetAttr("list_files")
	assert.Equal(t, "action.tool.list_files", listVal.GetAttr("address").AsString())
	assert.Equal(t, "tool", listVal.GetAttr("type").AsString())
	assert.Equal(t, "list_files", listVal.GetAttr("name").AsString())
}

func TestParseNodeAddressThreeSegmentsForEachKey(t *testing.T) {
	t.Parallel()
	planned := newActionTestPlan(t, plan.NodeSpec{
		Address: "action.tool.list_files[a]",
		Kind:    "action",
		Config:  actionNodeConfig("tool", "list_files"),
	})
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	actionVal, ok := ctx.Variables["action"]
	require.True(t, ok)
	require.True(t, actionVal.Type().IsObjectType())
	require.True(t, actionVal.Type().HasAttribute("tool"))

	toolVal := actionVal.GetAttr("tool")
	require.True(t, toolVal.Type().HasAttribute("list_files"))

	nameVal := toolVal.GetAttr("list_files")
	require.True(t, nameVal.Type().IsObjectType())
	require.True(t, nameVal.Type().HasAttribute("a"))

	inst := nameVal.GetAttr("a")
	assert.Equal(t, "action.tool.list_files[a]", inst.GetAttr("address").AsString())
	assert.Equal(t, "list_files", inst.GetAttr("name").AsString())
}

func TestParseNodeAddressTwoSegmentUnchanged(t *testing.T) {
	t.Parallel()
	planned := newActionTestPlan(t,
		plan.NodeSpec{Address: "sandbox.dev", Kind: "sandbox", Config: cty.EmptyObjectVal},
		plan.NodeSpec{Address: "worker.build[0]", Kind: "worker", Config: cty.EmptyObjectVal},
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	sandboxVal := ctx.Variables["sandbox"]
	require.True(t, sandboxVal.Type().HasAttribute("dev"))
	assert.Equal(t, "dev", sandboxVal.GetAttr("dev").GetAttr("name").AsString())

	workerVal := ctx.Variables["worker"]
	require.True(t, workerVal.Type().HasAttribute("build"))
	buildVal := workerVal.GetAttr("build")
	require.True(t, buildVal.Type().IsObjectType())
	require.True(t, buildVal.Type().HasAttribute("0"))
	assert.Equal(t, "build", buildVal.GetAttr("0").GetAttr("name").AsString())
}

func TestBuildEvalContextNestsActionByTypeAndName(t *testing.T) {
	t.Parallel()
	planned := newActionTestPlan(t, plan.NodeSpec{
		Address: "action.github_pr.upsert_pr",
		Kind:    "action",
		Config:  actionNodeConfig("github_pr", "upsert_pr"),
	})
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	actionVal, ok := ctx.Variables["action"]
	require.True(t, ok)
	require.True(t, actionVal.Type().IsObjectType())
	require.True(t, actionVal.Type().HasAttribute("github_pr"))

	typeVal := actionVal.GetAttr("github_pr")
	require.True(t, typeVal.Type().IsObjectType())
	assert.False(t, typeVal.Type().HasAttribute("github_pr.upsert_pr"))
	require.True(t, typeVal.Type().HasAttribute("upsert_pr"))

	prVal := typeVal.GetAttr("upsert_pr")
	assert.Equal(t, "action.github_pr.upsert_pr", prVal.GetAttr("address").AsString())
	assert.Equal(t, "action", prVal.GetAttr("kind").AsString())
	assert.Equal(t, "github_pr", prVal.GetAttr("type").AsString())
	assert.Equal(t, "upsert_pr", prVal.GetAttr("name").AsString())

	prNumber := prVal.GetAttr("pr_number")
	assert.True(t, prNumber.Type().Equals(cty.Number))
	assert.False(t, prNumber.IsKnown())
	for _, attr := range []string{"pr_url", "head_branch", "base_branch", "head_sha"} {
		got := prVal.GetAttr(attr)
		assert.True(t, got.Type().Equals(cty.String), attr)
		assert.False(t, got.IsKnown(), attr)
	}
}

func TestBuildEvalContextActionForEachIndexed(t *testing.T) {
	t.Parallel()
	planned := newActionTestPlan(t,
		plan.NodeSpec{Address: "action.tool.scan[a]", Kind: "action", Config: actionNodeConfig("tool", "scan")},
		plan.NodeSpec{Address: "action.tool.scan[b]", Kind: "action", Config: actionNodeConfig("tool", "scan")},
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	actionVal, ok := ctx.Variables["action"]
	require.True(t, ok)
	require.True(t, actionVal.Type().IsObjectType())
	require.True(t, actionVal.Type().HasAttribute("tool"))

	typeVal := actionVal.GetAttr("tool")
	require.True(t, typeVal.Type().HasAttribute("scan"))
	scanVal := typeVal.GetAttr("scan")
	require.True(t, scanVal.Type().IsObjectType())
	require.True(t, scanVal.Type().HasAttribute("a"))
	require.True(t, scanVal.Type().HasAttribute("b"))

	aVal := scanVal.GetAttr("a")
	assert.True(t, aVal.Type().IsObjectType())
	assert.Equal(t, "action.tool.scan[a]", aVal.GetAttr("address").AsString())
	assert.Equal(t, "scan", aVal.GetAttr("name").AsString())
}

func TestBuildEvalContextTwoSegmentKindsStillFlat(t *testing.T) {
	t.Parallel()
	planned := newActionTestPlan(t,
		plan.NodeSpec{Address: "sandbox.dev", Kind: "sandbox", Config: cty.EmptyObjectVal},
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	sandboxVal := ctx.Variables["sandbox"]
	require.True(t, sandboxVal.Type().IsObjectType())
	require.True(t, sandboxVal.Type().HasAttribute("dev"))
	assert.Len(t, sandboxVal.AsValueMap(), 1)
}

func TestBuildEvalContextActionKindEmpty(t *testing.T) {
	t.Parallel()
	planned := newActionTestPlan(t,
		plan.NodeSpec{Address: "sandbox.dev", Kind: "sandbox", Config: cty.EmptyObjectVal},
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	actionVal, ok := ctx.Variables["action"]
	require.True(t, ok)
	assert.True(t, actionVal.RawEquals(cty.EmptyObjectVal))
}

func TestActionValueShapeMatchesGoldenValues(t *testing.T) {
	t.Parallel()
	planned := newActionTestPlan(t,
		plan.NodeSpec{Address: "action.tool.list_files", Kind: "action", Config: actionNodeConfig("tool", "list_files")},
		plan.NodeSpec{Address: "action.git_push.push[main]", Kind: "action", Config: actionNodeConfig("git_push", "push")},
		plan.NodeSpec{Address: "action.github_pr.upsert_pr", Kind: "action", Config: actionNodeConfig("github_pr", "upsert_pr")},
	)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	// golden publishes action -> <type> -> <name> -> instance (-> <key> for for_each).
	actionVal := ctx.Variables["action"]
	require.True(t, actionVal.Type().IsObjectType())
	top := actionVal.AsValueMap()
	assert.Len(t, top, 3)

	toolVal := top["tool"]
	require.True(t, toolVal.Type().IsObjectType())
	toolNames := toolVal.AsValueMap()
	require.Len(t, toolNames, 1)
	assert.True(t, toolNames["list_files"].Type().Equals(cty.Object(map[string]cty.Type{
		"address": cty.String,
		"kind":    cty.String,
		"type":    cty.String,
		"name":    cty.String,
		"result":  cty.DynamicPseudoType,
	})))

	gitVal := top["git_push"]
	require.True(t, gitVal.Type().IsObjectType())
	pushVal := gitVal.GetAttr("push")
	require.True(t, pushVal.Type().IsObjectType())
	mainVal := pushVal.GetAttr("main")
	assert.True(t, mainVal.Type().Equals(cty.Object(map[string]cty.Type{
		"address":    cty.String,
		"kind":       cty.String,
		"type":       cty.String,
		"name":       cty.String,
		"url":        cty.String,
		"ref":        cty.String,
		"commit_sha": cty.String,
	})))

	githubVal := top["github_pr"]
	require.True(t, githubVal.Type().IsObjectType())
	assert.True(t, githubVal.GetAttr("upsert_pr").Type().Equals(cty.Object(map[string]cty.Type{
		"address":     cty.String,
		"kind":        cty.String,
		"type":        cty.String,
		"name":        cty.String,
		"pr_number":   cty.Number,
		"pr_url":      cty.String,
		"head_branch": cty.String,
		"base_branch": cty.String,
		"head_sha":    cty.String,
	})))
}

func TestBuildEvalContext_ForEachKeysContainingDots(t *testing.T) {
	t.Parallel()

	planned := newActionTestPlan(t,
		plan.NodeSpec{Address: "worker.build[v1.0]", Kind: "worker", Config: cty.ObjectVal(map[string]cty.Value{"name": cty.StringVal("build")})},
		plan.NodeSpec{Address: "action.git_push.push[v1.0]", Kind: "action", Config: actionNodeConfig("git_push", "push")},
	)

	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.build[v1.0]": {WorkBranch: "sofa/v1.0", CommitSHA: "abc123"},
		},
	})
	require.NoError(t, err)

	workerVal := ctx.Variables["worker"].GetAttr("build").GetAttr("v1.0")
	assert.Equal(t, "sofa/v1.0", workerVal.GetAttr("work_branch").AsString())

	actionVal := ctx.Variables["action"].GetAttr("git_push").GetAttr("push").GetAttr("v1.0")
	assert.Equal(t, "action.git_push.push[v1.0]", actionVal.GetAttr("address").AsString())
}

func serializedWorkerFixture(t *testing.T) (*plan.Plan, *hcl.EvalContext) {
	t.Helper()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "host"
}

harness "copilot" {}

serialized_worker "impl" {
  upstream = source.project
  workers = [
    {
      name          = "slice-0"
      model         = "gpt-5"
      system_prompt = "First."
    },
    {
      name          = "slice-1"
      model         = "gpt-5"
      system_prompt = "Second."
    },
  ]
}

serialized_worker "empty" {
  upstream = source.project
  workers  = []
}
`)

	planned := compileTestPlan(t, rootDir)

	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.project": {
				Address:   "source.project",
				Name:      "project",
				URL:       "https://github.com/example/sofa.git",
				Branch:    "main",
				CommitSHA: "sha-source",
			},
		},
	})
	require.NoError(t, err)
	return planned, ctx
}

func TestBuildEvalContext_SerializedWorkerValue_Shape(t *testing.T) {
	t.Parallel()

	planned, ctx := serializedWorkerFixture(t)

	pending := ctx.Variables["serialized_worker"].GetAttr("impl")
	keys := pending.AsValueMap()
	require.Len(t, keys, 8)
	for _, k := range []string{"address", "kind", "name", "url", "work_branch", "commit_sha", "workers", "work_branches"} {
		require.Contains(t, keys, k)
	}
	assert.Equal(t, "serialized_worker.impl", pending.GetAttr("address").AsString())
	assert.Equal(t, "serialized_worker", pending.GetAttr("kind").AsString())
	assert.Equal(t, "impl", pending.GetAttr("name").AsString())
	assert.Equal(t, "https://github.com/example/sofa.git", pending.GetAttr("url").AsString())
	assert.False(t, pending.GetAttr("work_branch").IsKnown())
	assert.False(t, pending.GetAttr("commit_sha").IsKnown())
	assert.False(t, pending.GetAttr("workers").IsKnown())
	assert.False(t, pending.GetAttr("work_branches").IsKnown())

	doneCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.project": {
				Address:   "source.project",
				Name:      "project",
				URL:       "https://github.com/example/sofa.git",
				Branch:    "main",
				CommitSHA: "sha-source",
			},
		},
		SerializedWorkers: map[string]applyeval.SerializedWorkerRuntimeResult{
			"serialized_worker.impl": {
				Address:      "serialized_worker.impl",
				Name:         "impl",
				URL:          "https://github.com/example/sofa.git",
				InitialURL:   "https://github.com/example/sofa.git",
				WorkBranch:   "sofa/run/impl[slice-1]",
				CommitSHA:    "sha1",
				WorkBranches: []string{"sofa/run/impl[slice-0]", "sofa/run/impl[slice-1]"},
				Workers: map[string]applyeval.WorkerRuntimeResult{
					"slice-0": {Address: "serialized_worker.impl[slice-0]", Name: "slice-0", WorkBranch: "sofa/run/impl[slice-0]", CommitSHA: "sha0"},
					"slice-1": {Address: "serialized_worker.impl[slice-1]", Name: "slice-1", WorkBranch: "sofa/run/impl[slice-1]", CommitSHA: "sha1"},
				},
				Completed: true,
			},
		},
	})
	require.NoError(t, err)

	done := doneCtx.Variables["serialized_worker"].GetAttr("impl")
	assert.Equal(t, "sofa/run/impl[slice-1]", done.GetAttr("work_branch").AsString())
	assert.Equal(t, "sha1", done.GetAttr("commit_sha").AsString())

	workers := done.GetAttr("workers")
	require.Equal(t, 2, workers.LengthInt())
	slice0 := workers.Index(cty.StringVal("slice-0"))
	assert.Equal(t, "serialized_worker.impl[slice-0]", slice0.GetAttr("address").AsString())
	assert.Equal(t, "worker", slice0.GetAttr("kind").AsString())
	assert.Equal(t, "slice-0", slice0.GetAttr("name").AsString())
	assert.Equal(t, "sha0", slice0.GetAttr("commit_sha").AsString())

	branches := done.GetAttr("work_branches")
	require.Equal(t, 2, branches.LengthInt())
	assert.Equal(t, "sofa/run/impl[slice-0]", branches.Index(cty.NumberIntVal(0)).AsString())
	assert.Equal(t, "sofa/run/impl[slice-1]", branches.Index(cty.NumberIntVal(1)).AsString())
}

// TestBuildEvalContext_SerializedWorkerPartialProgress covers QC-007/FR-04: an incomplete rolling
// chain still exposes the branches it already published, and leaves the unpublished positions
// typed unknown instead of hiding all progress behind a wholly unknown list.
func TestBuildEvalContext_SerializedWorkerPartialProgress(t *testing.T) {
	t.Parallel()

	planned, _ := serializedWorkerFixture(t)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.project": {
				Address:   "source.project",
				Name:      "project",
				URL:       "https://github.com/example/sofa.git",
				Branch:    "main",
				CommitSHA: "sha-source",
			},
		},
		SerializedWorkers: map[string]applyeval.SerializedWorkerRuntimeResult{
			"serialized_worker.impl": {
				Address:         "serialized_worker.impl",
				Name:            "impl",
				URL:             "https://github.com/example/sofa.git",
				WorkBranches:    []string{"sofa/run/impl[slice-0]", "sofa/run/impl[slice-1]"},
				WorkBranchKnown: []bool{true, false},
				Workers: map[string]applyeval.WorkerRuntimeResult{
					"slice-0": {Address: "serialized_worker.impl[slice-0]", Name: "slice-0", WorkBranch: "sofa/run/impl[slice-0]", CommitSHA: "sha0"},
				},
				Completed: false,
			},
		},
	})
	require.NoError(t, err)

	partial := ctx.Variables["serialized_worker"].GetAttr("impl")
	branches := partial.GetAttr("work_branches")
	require.Equal(t, 2, branches.LengthInt())
	first := branches.Index(cty.NumberIntVal(0))
	require.True(t, first.IsKnown(), "an already published slice must be exposed")
	assert.Equal(t, "sofa/run/impl[slice-0]", first.AsString())
	assert.False(t, branches.Index(cty.NumberIntVal(1)).IsKnown(),
		"an undispatched slice stays unknown")

	assert.False(t, partial.GetAttr("work_branch").IsKnown(), "the chain pair waits for completion")
	assert.False(t, partial.GetAttr("commit_sha").IsKnown(), "the chain pair waits for completion")
	slice0 := partial.GetAttr("workers").Index(cty.StringVal("slice-0"))
	assert.Equal(t, "sha0", slice0.GetAttr("commit_sha").AsString(),
		"a finished slice exposes its own published pair")
}

func TestEvalSerializedWorker_InitialUpstreamAndOrderedItems(t *testing.T) {
	t.Parallel()

	planned, ctx := serializedWorkerFixture(t)
	node := nodeByAddress(t, planned, "serialized_worker.impl")

	ev, err := applyeval.EvalSerializedWorker(ctx, node, workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.NoError(t, err)
	assert.Equal(t, "serialized_worker.impl", ev.Address)
	assert.Equal(t, "impl", ev.Name)
	assert.Equal(t, "https://github.com/example/sofa.git", ev.URL)
	assert.Equal(t, "main", ev.Ref)
	assert.Equal(t, "sha-source", ev.CommitSHA)

	require.Len(t, ev.Workers, 2)
	assert.Equal(t, []string{"slice-0", "slice-1"}, []string{ev.Workers[0].Name, ev.Workers[1].Name})
	for _, w := range ev.Workers {
		assert.NotEqual(t, cty.NilVal, w.Config.Upstream)
		upstream, _ := w.Config.Upstream.UnmarkDeep()
		require.True(t, upstream.IsWhollyKnown(), "slice %q upstream must be inherited from the parent", w.Name)
		assert.Equal(t, "https://github.com/example/sofa.git", upstream.GetAttr("url").AsString())
	}

	emptyNode := nodeByAddress(t, planned, "serialized_worker.empty")
	emptyEv, err := applyeval.EvalSerializedWorker(ctx, emptyNode, workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.NoError(t, err)
	assert.Empty(t, emptyEv.Workers)
	assert.Equal(t, "sha-source", emptyEv.CommitSHA)
}

func TestEvalSerializedWorker_RejectsElementUpstream(t *testing.T) {
	t.Parallel()

	planned, ctx := serializedWorkerFixture(t)
	node := nodeByAddress(t, planned, "serialized_worker.impl")

	// 054a rejects an element-level upstream at plan time, so a compiled plan can never
	// reach the apply-time decoder with one. Patch the recorded workers expression to
	// prove the apply-time path keeps the same guard.
	attrs := node.Config.AsValueMap()
	attrs["workers_expr"] = cty.StringVal(`[
		{ name = "slice-0", upstream = source.project, model = "gpt-5", system_prompt = "First." },
	]`)
	node.Config = cty.ObjectVal(attrs)

	_, err := applyeval.EvalSerializedWorker(ctx, node, workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "serialized_worker")
	assert.Contains(t, err.Error(), "upstream")
}

func TestEvalSerializedWorker_DeferredWorkersExpr(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "host"
}

harness "copilot" {}

variable "slices" {
  type    = list(object({ name = string }))
  default = []
}

locals {
  slice_specs = length(var.slices) == 0 ? [{ name = "only" }] : var.slices
}

serialized_worker "impl" {
  upstream = source.project
  workers  = [for s in local.slice_specs : {
    name          = s.name
    model         = "gpt-5"
    system_prompt = "Do ${s.name}."
  }]
}

serialized_worker "empty" {
  upstream = source.project
  workers  = [for s in [] : {
    name          = s.name
    model         = "gpt-5"
    system_prompt = "Do ${s.name}."
  }]
}
`)

	planned := compileTestPlan(t, rootDir)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.project": {
				Address:   "source.project",
				Name:      "project",
				URL:       "https://github.com/example/sofa.git",
				Branch:    "main",
				CommitSHA: "sha-source",
			},
		},
	})
	require.NoError(t, err)

	node := nodeByAddress(t, planned, "serialized_worker.impl")
	ev, err := applyeval.EvalSerializedWorker(ctx, node, workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.NoError(t, err)
	require.Len(t, ev.Workers, 1)
	assert.Equal(t, "only", ev.Workers[0].Name)

	emptyNode := nodeByAddress(t, planned, "serialized_worker.empty")
	emptyEv, err := applyeval.EvalSerializedWorker(ctx, emptyNode, workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.NoError(t, err)
	assert.Empty(t, emptyEv.Workers)
}

func TestEvalMergeBaseStrategySelection(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

merge "rebase_merge" {
  upstream = worker.a
  sources  = [worker.a]
  strategy = "rebase"
}

merge "merge_commit" {
  upstream = worker.a
  sources  = [worker.a]
  strategy = "merge"
}

merge "squash_merge" {
  upstream = worker.a
  sources  = [worker.a]
  strategy = "squash"
}

merge "default_merge" {
  upstream = worker.a
  sources  = [worker.a]
}
`)

	planned := compileTestPlan(t, rootDir)
	evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.a": {WorkBranch: "sofa/run-strategy/worker.a", CommitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		},
	})
	require.NoError(t, err)
	for mergeAddr, want := range map[string]string{
		"merge.rebase_merge":  "rebase",
		"merge.merge_commit":  "merge",
		"merge.squash_merge":  "squash",
		"merge.default_merge": "rebase",
	} {
		mat, err := applyeval.EvalMergeBase(evalCtx, nodeByAddress(t, planned, mergeAddr))
		require.NoError(t, err)
		assert.Equal(t, want, mat.Strategy, "EvalMergeBase must expose the configured strategy for %s", mergeAddr)
	}

	// Plans archived before 060f carry no `strategy` attribute at all, so Apply itself has to
	// resolve the documented `rebase` default instead of relying on the exporter.
	legacy := nodeByAddress(t, planned, "merge.default_merge")
	attrs := legacy.Config.AsValueMap()
	require.Contains(t, attrs, "strategy", "sanity check: a fresh export always carries strategy")
	delete(attrs, "strategy")
	legacy.Config = cty.ObjectVal(attrs)
	mat, err := applyeval.EvalMergeBase(evalCtx, legacy)
	require.NoError(t, err)
	assert.Equal(t, "rebase", mat.Strategy, "a legacy plan without strategy must default to rebase during apply")
}

func TestEvalMergeBaseDefaultMaxReworksFromPlannedBranches(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}
worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}
worker "c" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "C"
}
worker "d" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "D"
}
worker "e" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "E"
}

merge "m2" {
  upstream = worker.a
  sources  = [worker.a, worker.b]
}
merge "m3" {
  upstream = worker.a
  sources  = [worker.a, worker.b, worker.c]
}
merge "m5" {
  upstream = worker.a
  sources  = [worker.a, worker.b, worker.c, worker.d, worker.e]
}
merge "m0" {
  upstream    = worker.a
  sources     = [worker.a, worker.b, worker.c]
  max_reworks = 0
}
merge "m1" {
  upstream    = worker.a
  sources     = [worker.a, worker.b, worker.c]
  max_reworks = 1
}
`)

	planned := compileTestPlan(t, rootDir)
	workers := map[string]applyeval.WorkerRuntimeResult{}
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		workers["worker."+name] = applyeval.WorkerRuntimeResult{
			WorkBranch: "sofa/run-defaults/worker." + name,
			CommitSHA:  strings.Repeat(name, 40),
		}
	}
	evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{Workers: workers})
	require.NoError(t, err)

	expectations := []struct {
		addr    string
		want    int
		wantSet bool
	}{
		{"merge.m2", 2, false},
		{"merge.m3", 3, false},
		{"merge.m5", 5, false},
		{"merge.m0", 0, true},
		{"merge.m1", 1, true},
	}
	for _, want := range expectations {
		node := nodeByAddress(t, planned, want.addr)
		// Plan export preserves the omitted marker alongside the plan-time default.
		setAttr := node.Config.GetAttr("max_reworks_set")
		require.True(t, setAttr.IsKnown())
		assert.Equal(t, want.wantSet, setAttr.True())
		exportedMax := node.Config.GetAttr("max_reworks")
		exportedInt, _ := exportedMax.AsBigFloat().Int64()
		assert.Equal(t, want.want, int(exportedInt))

		mat, err := applyeval.EvalMergeBase(evalCtx, node)
		require.NoError(t, err)
		assert.Equal(t, want.want, mat.MaxReworks, want.addr)
		assert.Equal(t, want.wantSet, mat.MaxReworksSet, want.addr)
	}
}

func TestEvalMergeBaseStreamingCardinalityAndLegacyBudgets(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}
worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}
worker "c" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "C"
}

dynamic_worker "fan" {
  parallelism = 3
  workers = [
    { name = "x", upstream = worker.a, model = "gpt-5", system_prompt = "X" },
    { name = "y", upstream = worker.a, model = "gpt-5", system_prompt = "Y" },
    { name = "z", upstream = worker.a, model = "gpt-5", system_prompt = "Z" },
  ]
}

merge "static" {
  upstream = worker.a
  sources  = [worker.a, worker.b, worker.c]
}

merge "dynamic" {
  upstream = worker.a
  sources  = [dynamic_worker.fan]
}

merge "dynamic_values" {
  upstream = worker.a
  sources  = values(dynamic_worker.fan.workers)
}

merge "dynamic_for" {
  upstream = worker.a
  sources  = [for _, instance in dynamic_worker.fan.workers : instance]
}

merge "dynamic_set" {
  upstream = worker.a
  sources  = toset(concat(values(dynamic_worker.fan.workers), [dynamic_worker.fan.workers["x"]]))
}

merge "static_set" {
  upstream = worker.a
  sources  = toset([worker.a, worker.b, worker.c])
}

merge "static_set_overlap" {
  upstream = worker.a
  sources  = toset([worker.a, worker.b, worker.a, worker.c])
}
`)

	planned := compileTestPlan(t, rootDir)
	state := applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.a": {WorkBranch: "sofa/run/worker.a", CommitSHA: strings.Repeat("a", 40)},
		},
		DynamicWorkers: map[string]applyeval.DynamicWorkerRuntimeResult{
			"dynamic_worker.fan": {
				Keys:    []string{"x", "y", "z"},
				Partial: true,
				Instances: map[string]applyeval.WorkerRuntimeResult{
					"x": {WorkBranch: "sofa/run/fan.x", CommitSHA: strings.Repeat("x", 40)},
					"y": {},
					"z": {},
				},
			},
		},
	}
	evalCtx, err := applyeval.BuildEvalContext(planned, state)
	require.NoError(t, err)

	staticMat, err := applyeval.EvalMergeBase(evalCtx, nodeByAddress(t, planned, "merge.static"))
	require.NoError(t, err)
	assert.False(t, staticMat.SourcesKnown)
	assert.True(t, staticMat.BranchCountKnown)
	assert.Equal(t, 3, staticMat.MaxReworks, "streaming static merge honors known planned branch cardinality")
	assert.False(t, staticMat.MaxReworksSet)

	dynamicMat, err := applyeval.EvalMergeBase(evalCtx, nodeByAddress(t, planned, "merge.dynamic"))
	require.NoError(t, err)
	assert.False(t, dynamicMat.SourcesKnown)
	assert.True(t, dynamicMat.BranchCountKnown)
	assert.Equal(t, 3, dynamicMat.MaxReworks, "streaming expanded dynamic_worker merge honors cardinality before all instances publish")
	assert.False(t, dynamicMat.MaxReworksSet)

	for _, addr := range []string{"merge.dynamic_values", "merge.dynamic_for"} {
		mat, err := applyeval.EvalMergeBase(evalCtx, nodeByAddress(t, planned, addr))
		require.NoError(t, err)
		assert.False(t, mat.SourcesKnown, addr)
		assert.True(t, mat.BranchCountKnown, addr)
		assert.Equal(t, 3, mat.MaxReworks, addr+" honors expanded dynamic_worker item cardinality while unknown")
		assert.False(t, mat.MaxReworksSet, addr)
	}

	for _, addr := range []string{"merge.static_set", "merge.static_set_overlap"} {
		mat, err := applyeval.EvalMergeBase(evalCtx, nodeByAddress(t, planned, addr))
		require.NoError(t, err)
		assert.False(t, mat.SourcesKnown, addr)
		assert.True(t, mat.BranchCountKnown, addr)
		assert.Equal(t, 3, mat.MaxReworks, addr+" counts distinct static block identities while streaming")
		assert.False(t, mat.MaxReworksSet, addr)
	}

	setMat, err := applyeval.EvalMergeBase(evalCtx, nodeByAddress(t, planned, "merge.dynamic_set"))
	require.NoError(t, err)
	assert.False(t, setMat.SourcesKnown)
	assert.False(t, setMat.BranchCountKnown, "partially known set cardinality cannot be determined while unknowns may coalesce")
	assert.Equal(t, 2, setMat.MaxReworks, "unresolved set cardinality uses the fallback budget")
	assert.False(t, setMat.MaxReworksSet)

	fullState := state
	fullInstances := maps.Clone(state.DynamicWorkers["dynamic_worker.fan"].Instances)
	for _, key := range []string{"y", "z"} {
		fullInstances[key] = applyeval.WorkerRuntimeResult{
			WorkBranch: "sofa/run/fan." + key,
			CommitSHA:  strings.Repeat(key, 40),
		}
	}
	fullState.DynamicWorkers = maps.Clone(state.DynamicWorkers)
	fullState.DynamicWorkers["dynamic_worker.fan"] = applyeval.DynamicWorkerRuntimeResult{
		Keys:      []string{"x", "y", "z"},
		Instances: fullInstances,
	}
	fullEvalCtx, err := applyeval.BuildEvalContext(planned, fullState)
	require.NoError(t, err)
	resolvedSetMat, err := applyeval.EvalMergeBase(fullEvalCtx, nodeByAddress(t, planned, "merge.dynamic_set"))
	require.NoError(t, err)
	assert.True(t, resolvedSetMat.SourcesKnown)
	assert.True(t, resolvedSetMat.BranchCountKnown)
	assert.Equal(t, 3, resolvedSetMat.MaxReworks, "published overlapping set coalesces duplicates to three branches")
	assert.False(t, resolvedSetMat.MaxReworksSet)

	archived := nodeByAddress(t, planned, "merge.static")
	attrs := archived.Config.AsValueMap()
	delete(attrs, "max_reworks")
	delete(attrs, "max_reworks_set")
	delete(attrs, "sources_expr")
	archived.Config = cty.ObjectVal(attrs)
	archivedMat, err := applyeval.EvalMergeBase(evalCtx, archived)
	require.NoError(t, err)
	assert.Equal(t, 3, archivedMat.MaxReworks, "archived merge with both budget fields absent derives planned branch cardinality while streaming")
	assert.False(t, archivedMat.MaxReworksSet)

	archivedStaticSet := nodeByAddress(t, planned, "merge.static_set")
	attrs = archivedStaticSet.Config.AsValueMap()
	delete(attrs, "max_reworks")
	delete(attrs, "max_reworks_set")
	delete(attrs, "sources_expr")
	archivedStaticSet.Config = cty.ObjectVal(attrs)
	archivedStaticSetMat, err := applyeval.EvalMergeBase(evalCtx, archivedStaticSet)
	require.NoError(t, err)
	assert.Equal(t, 3, archivedStaticSetMat.MaxReworks, "legacy archived static set derives distinct block identities while streaming")
	assert.False(t, archivedStaticSetMat.MaxReworksSet)

	for _, explicit := range []int{0, 1, 2} {
		legacy := nodeByAddress(t, planned, "merge.static")
		attrs := legacy.Config.AsValueMap()
		delete(attrs, "max_reworks_set")
		attrs["max_reworks"] = cty.NumberIntVal(int64(explicit))
		legacy.Config = cty.ObjectVal(attrs)
		mat, err := applyeval.EvalMergeBase(evalCtx, legacy)
		require.NoError(t, err)
		assert.True(t, mat.MaxReworksSet, "legacy serialized max_reworks %d must remain authoritative", explicit)
		assert.Equal(t, explicit, mat.MaxReworks)
	}
}

func TestEvalReadyWorkerTolerationsStaticAndDeferred(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
  tolerations   = ["gpu", "canary", "gpu"]
}

worker "dynamic_taints" {
  upstream      = worker.a
  model         = "gpt-5"
  system_prompt = "B"
  tolerations   = [worker.a.work_branch]
}

worker "rejected_taints" {
  upstream      = worker.a
  model         = "gpt-5"
  system_prompt = "C"
  tolerations   = ["-${worker.a.work_branch}"]
}
`)

	planned := compileTestPlan(t, rootDir)
	evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.a": {WorkBranch: "sofa/run-tolerations/worker.a", CommitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		},
	})
	require.NoError(t, err)

	staticCfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.a"))
	require.NoError(t, err)
	assert.Equal(t, []string{"canary", "gpu"}, staticCfg.Tolerations)

	deferredCfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.dynamic_taints"))
	require.NoError(t, err)
	assert.Equal(t, []string{"sofa/run-tolerations/worker.a"}, deferredCfg.Tolerations,
		"an Apply-time tolerations expression must be resolved before materialization")

	_, err = applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.rejected_taints"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "toleration")
}

func TestEvalMergeTolerations(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

merge "static" {
  upstream    = worker.a
  sources     = [worker.a]
  tolerations = ["merge-node", "gpu", "merge-node"]
}

merge "dynamic" {
  upstream    = worker.a
  sources     = [worker.a]
  tolerations = ["merge-node", worker.a.work_branch]
}
`)

	planned := compileTestPlan(t, rootDir)
	evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.a": {WorkBranch: "sofa/run-tolerations/worker.a", CommitSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		},
	})
	require.NoError(t, err)

	staticMat, err := applyeval.EvalMergeBase(evalCtx, nodeByAddress(t, planned, "merge.static"))
	require.NoError(t, err)
	assert.True(t, staticMat.SourcesKnown)
	assert.Equal(t, []string{"gpu", "merge-node"}, staticMat.Tolerations)

	dynamicMat, err := applyeval.EvalMergeBase(evalCtx, nodeByAddress(t, planned, "merge.dynamic"))
	require.NoError(t, err)
	assert.Equal(t, []string{"merge-node", "sofa/run-tolerations/worker.a"}, dynamicMat.Tolerations)
}

func TestEvalWorkerListTolerations(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

dynamic_worker "slices" {
  workers = [
    {
      name          = "gpu"
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "GPU."
      tolerations   = ["gpu", "canary", "gpu"]
    },
    {
      name          = "plain"
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Plain."
    },
  ]
}

serialized_worker "serial" {
  upstream = source.project
  workers = [
    {
      name          = "only"
      model         = "gpt-5"
      system_prompt = "Only."
      tolerations   = ["canary"]
    },
  ]
}
`)

	planned := compileTestPlan(t, rootDir)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	items, err := applyeval.EvalDynamicWorkerList(ctx, nodeByAddress(t, planned, "dynamic_worker.slices"), workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.NoError(t, err)
	require.Len(t, items, 2)
	assert.Equal(t, []string{"canary", "gpu"}, items[0].Config.Tolerations)
	assert.Empty(t, items[1].Config.Tolerations)

	serialized, err := applyeval.EvalSerializedWorker(ctx, nodeByAddress(t, planned, "serialized_worker.serial"), workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.NoError(t, err)
	require.Len(t, serialized.Workers, 1)
	assert.Equal(t, []string{"canary"}, serialized.Workers[0].Config.Tolerations)
}

func TestContextWindowAndReadQuotaSurvivePlanArchiveLoad(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	archivePath := filepath.Join(t.TempDir(), "context-window.sofaplan")
	extractDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "context" {
  upstream                  = source.project
  model                     = "deepseek-v4.1-flash-1214"
  system_prompt             = "Keep context."
  context_window            = 128000
  auto_compact_token_limit  = 115200
  read_only_call_cap        = 40
  qc {
    criteria                 = { correctness = "ok" }
    model                    = "gpt-6.3-astra"
    context_window           = 400000
    auto_compact_token_limit = 360000
  }
}
`)

	planned := compileTestPlan(t, rootDir)
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{ConfigDir: rootDir}))
	loaded, err := plan.LoadArchive(archivePath, extractDir, plan.LoadArchiveOptions{})
	require.NoError(t, err)

	cfg, err := applyeval.EvalReadyWorker(
		&hcl.EvalContext{},
		nodeByAddress(t, loaded.Plan, "worker.context"),
		applyeval.WithPlan(loaded.Plan),
	)
	require.NoError(t, err)
	require.Equal(t, int64(128000), cfg.ContextWindow)
	require.Equal(t, int64(115200), cfg.AutoCompactTokenLimit)
	require.Equal(t, 40, cfg.ReadOnlyCallCap)
	require.NotNil(t, cfg.QC)
	require.Equal(t, int64(400000), cfg.QC.ContextWindow)
	require.True(t, cfg.QC.ContextWindowSet)
	require.Equal(t, int64(360000), cfg.QC.AutoCompactTokenLimit)
	require.True(t, cfg.QC.AutoCompactTokenLimitSet)
}

func TestDelayedDynamicWorkerContextWindowAndReadQuotaValidation(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

worker "seed" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Seed"
}

dynamic_worker "fanout" {
  workers = [
    for item in jsondecodewithtype(worker.seed.work_branch, list(object({ name = string, window = number, compact = number, cap = number }))) : {
      name                     = item.name
      upstream                 = worker.seed
      model                    = "gpt-5"
      system_prompt            = "Delayed item"
      context_window           = item.window
      auto_compact_token_limit = item.compact
      read_only_call_cap       = item.cap
    }
  ]
}
`)

	planned := compileTestPlan(t, rootDir)
	tests := []struct {
		name        string
		workBranch  string
		wantErrPart string
	}{
		{name: "valid", workBranch: `[{"name":"item-a","window":128000,"compact":115200,"cap":40}]`},
		{name: "zero context window", workBranch: `[{"name":"item-a","window":0,"compact":0,"cap":40}]`, wantErrPart: "context_window must be a positive integer"},
		{name: "negative read cap", workBranch: `[{"name":"item-a","window":128000,"compact":115200,"cap":-1}]`, wantErrPart: "read_only_call_cap must be a positive integer"},
		{name: "fractional read cap", workBranch: `[{"name":"item-a","window":128000,"compact":115200,"cap":1.5}]`, wantErrPart: "read_only_call_cap must be a positive integer"},
		{name: "compact exceeds window", workBranch: `[{"name":"item-a","window":128000,"compact":130000,"cap":40}]`, wantErrPart: "auto_compact_token_limit (130000) must not exceed context_window (128000)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := applyeval.RuntimeState{
				Workers: map[string]applyeval.WorkerRuntimeResult{
					"worker.seed": {
						WorkBranch: tc.workBranch,
						CommitSHA:  "1111111111111111111111111111111111111111",
					},
				},
			}
			ctx, err := applyeval.BuildEvalContext(planned, state)
			require.NoError(t, err)

			items, err := applyeval.EvalDynamicWorkerList(
				ctx,
				nodeByAddress(t, planned, "dynamic_worker.fanout"),
				workerspec.ResolveInheritedWorkerDefaults(ctx),
				applyeval.WithPlan(planned),
			)
			if tc.wantErrPart != "" {
				require.ErrorContains(t, err, tc.wantErrPart)
				return
			}
			require.NoError(t, err)
			require.Len(t, items, 1)
			require.Equal(t, int64(128000), items[0].Config.ContextWindow)
			require.Equal(t, int64(115200), items[0].Config.AutoCompactTokenLimit)
			require.Equal(t, 40, items[0].Config.ReadOnlyCallCap)
		})
	}
}

func TestDeferredWorkerAndQCContextWindowValidation(t *testing.T) {
	t.Parallel()

	makeValue := func(workerAttrs, qcAttrs map[string]cty.Value) cty.Value {
		attrs := map[string]cty.Value{
			"context_window":           cty.NumberIntVal(128000),
			"auto_compact_token_limit": cty.NumberIntVal(115200),
			"read_only_call_cap":       cty.NumberIntVal(40),
		}
		for key, value := range workerAttrs {
			attrs[key] = value
		}
		if qcAttrs != nil {
			attrs["qc"] = cty.ObjectVal(qcAttrs)
		}
		return cty.ObjectVal(attrs)
	}

	planned := workerspec.Config{}
	valid := makeValue(nil, map[string]cty.Value{
		"context_window":           cty.NumberIntVal(400000),
		"auto_compact_token_limit": cty.NumberIntVal(360000),
	})
	cfg, err := applyeval.DecodeWorkerConfigFromDeferredObjectForTest(valid, planned, "dynamic_worker.fanout[item-a]")
	require.NoError(t, err)
	require.Equal(t, int64(128000), cfg.ContextWindow)
	require.Equal(t, int64(115200), cfg.AutoCompactTokenLimit)
	require.Equal(t, 40, cfg.ReadOnlyCallCap)
	require.NotNil(t, cfg.QC)
	require.Equal(t, int64(400000), cfg.QC.ContextWindow)
	require.True(t, cfg.QC.ContextWindowSet)
	require.Equal(t, int64(360000), cfg.QC.AutoCompactTokenLimit)
	require.True(t, cfg.QC.AutoCompactTokenLimitSet)

	tests := []struct {
		name        string
		workerAttrs map[string]cty.Value
		qcAttrs     map[string]cty.Value
		wantErrPart string
	}{
		{
			name:        "zero worker window",
			workerAttrs: map[string]cty.Value{"context_window": cty.NumberIntVal(0)},
			wantErrPart: "context_window must be a positive integer",
		},
		{
			name:        "fractional worker read cap",
			workerAttrs: map[string]cty.Value{"read_only_call_cap": cty.NumberFloatVal(1.5)},
			wantErrPart: "read_only_call_cap must be a positive integer",
		},
		{
			name:        "worker compact exceeds window",
			workerAttrs: map[string]cty.Value{"auto_compact_token_limit": cty.NumberIntVal(130000)},
			wantErrPart: "auto_compact_token_limit (130000) must not exceed context_window (128000)",
		},
		{
			name:        "zero qc window",
			qcAttrs:     map[string]cty.Value{"context_window": cty.NumberIntVal(0)},
			wantErrPart: "context_window must be a positive integer",
		},
		{
			name: "qc compact exceeds window",
			qcAttrs: map[string]cty.Value{
				"context_window":           cty.NumberIntVal(400000),
				"auto_compact_token_limit": cty.NumberIntVal(410000),
			},
			wantErrPart: "auto_compact_token_limit (410000) must not exceed context_window (400000)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			value := makeValue(tc.workerAttrs, tc.qcAttrs)
			_, err := applyeval.DecodeWorkerConfigFromDeferredObjectForTest(value, planned, "dynamic_worker.fanout[item-a]")
			require.ErrorContains(t, err, tc.wantErrPart)
		})
	}
}
