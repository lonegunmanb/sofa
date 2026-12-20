package diverge

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/config"
	coreplan "github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
)

func compileDivergePlanForTest(t *testing.T, hcl string) *coreplan.Plan {
	t.Helper()
	rootDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(rootDir, "main.sofa.hcl"), []byte(hcl), 0o600))
	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: context.Background(), Directory: rootDir})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())
	exported, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	return exported
}

func findDivergePlanNode(t *testing.T, p *coreplan.Plan, address string) coreplan.NodeSpec {
	t.Helper()
	for _, node := range p.Nodes() {
		if node.Address == address {
			return node
		}
	}
	t.Fatalf("node %q missing from plan", address)
	return coreplan.NodeSpec{}
}

func TestDivergeDynamicShardSensitiveGuidancePlanRoundTrip(t *testing.T) {
	t.Parallel()
	const secret = "SYNTH_DYNAMIC_GUIDANCE_SECRET"

	planned := compileDivergePlanForTest(t, `
variable "triage_policy" {
  type      = string
  default   = "`+secret+`"
  sensitive = true
}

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

dynamic_worker "dyn" {
  workers = [{
    name           = "shard"
    upstream       = source.project
    sandbox        = sandbox.go_env
    harness        = harness.local
    model_provider = model_provider.openai
    model          = "gpt-5"
    system_prompt  = "sys"
    prompt         = "body"
    qc = {
      criteria = { ok = "yes" }
      revise_triage = {
        model_provider    = model_provider.openai
        model             = "fast-model"
        reasoning_effort  = "low"
        timeout           = "45s"
        max_output_tokens = 1024
        guidance          = var.triage_policy
      }
    }
  }]
}
`)

	evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)
	node := findDivergePlanNode(t, planned, "dynamic_worker.dyn")
	items, err := applyeval.EvalDynamicWorkerList(evalCtx, node, workerspec.ResolveInheritedWorkerDefaults(evalCtx))
	require.NoError(t, err)
	require.Len(t, items, 1)
	rt := items[0].Config.QC.ReviseTriage
	require.NotNil(t, rt)
	require.Equal(t, secret, rt.Guidance)
	require.True(t, rt.GuidanceSensitive)

	exported := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:    `dynamic_worker.dyn["shard"]`,
		Kind:        "dynamic_worker",
		ShortName:   "shard",
		DynamicItem: &items[0],
	})
	require.Empty(t, exported.Diagnostics)
	require.NotContains(t, exported.HCL, secret)
	require.Contains(t, exported.HCL, "self.qc.revise_triage.guidance")
	require.Contains(t, exported.HCL, "# sensitive")

	reapplied := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.shard",
		Kind:        "worker",
		ShortName:   "shard",
		OriginalHCL: exported.HCL,
		Override:    exported.HCL,
		Mode:        OverrideModeReplace,
		EvalCtx:     evalCtx,
		Self:        items[0].Value,
	})
	require.Empty(t, reapplied.Diagnostics, "%#v", reapplied.Diagnostics)
	require.NotNil(t, reapplied.Worker)
	require.NotNil(t, reapplied.Worker.QC)
	require.NotNil(t, reapplied.Worker.QC.ReviseTriage)
	require.Equal(t, secret, reapplied.Worker.QC.ReviseTriage.Guidance)
	require.True(t, reapplied.Worker.QC.ReviseTriage.GuidanceSensitive)
}
