package applyeval_test

import (
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/applyeval"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
)

func TestEvalDynamicWorkerListPreservesSensitiveReviseTriageGuidance(t *testing.T) {
	t.Parallel()
	const secret = "SYNTH_DYNAMIC_GUIDANCE_SECRET"

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), `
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
        model_provider   = model_provider.openai
        model            = "fast-model"
        reasoning_effort = "low"
        timeout          = "45s"
        max_output_tokens = 1024
        guidance         = var.triage_policy
      }
    }
  }]
}
`)

	planned := compileTestPlan(t, rootDir)
	ctx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{})
	require.NoError(t, err)

	items, err := applyeval.EvalDynamicWorkerList(ctx, nodeByAddress(t, planned, "dynamic_worker.dyn"), workerspec.ResolveInheritedWorkerDefaults(ctx))
	require.NoError(t, err)
	require.Len(t, items, 1)
	rt := items[0].Config.QC.ReviseTriage
	require.NotNil(t, rt)
	require.Equal(t, secret, rt.Guidance)
	require.True(t, rt.GuidanceSensitive)
}
