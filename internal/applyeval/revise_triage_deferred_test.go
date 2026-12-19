package applyeval_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/stretchr/testify/require"
)

func TestEvalReadyWorkerDeferredDynamicReviseTriage(t *testing.T) {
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

model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}

worker "a" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "A"
}

worker "disabled" {
  upstream      = worker.a
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "B"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.openai
    dynamic "revise_triage" {
      for_each = []
      content {}
    }
  }
}

worker "enabled" {
  upstream      = worker.a
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "C"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.openai
    dynamic "revise_triage" {
      for_each = [1]
      content {
        timeout = "30s"
      }
    }
  }
}
`)

	planned := compileTestPlan(t, rootDir)
	evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Workers: map[string]applyeval.WorkerRuntimeResult{
			"worker.a": {WorkBranch: "sofa/run-triage/worker.a", CommitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		},
	})
	require.NoError(t, err)

	disabledCfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.disabled"))
	require.NoError(t, err)
	require.NotNil(t, disabledCfg.QC)
	require.Nil(t, disabledCfg.QC.ReviseTriage,
		"an empty dynamically expanded revise_triage block must disable revise triage")

	enabledCfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.enabled"))
	require.NoError(t, err)
	require.NotNil(t, enabledCfg.QC)
	require.NotNil(t, enabledCfg.QC.ReviseTriage,
		"a single dynamically expanded revise_triage block must enable revise triage")
	require.Equal(t, "30s", enabledCfg.QC.ReviseTriage.Timeout)
}

func TestDeferredDynamicReviseTriageRejectsMultipleElements(t *testing.T) {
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

model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}

worker "a" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "A"
}

worker "duplicate" {
  upstream      = worker.a
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "B"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.openai
    dynamic "revise_triage" {
      for_each = [1, 2]
      content {}
    }
  }
}
`)

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:    context.Background(),
		Directory:  rootDir,
		BundlePath: "config",
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	err = cfg.RunPlan()
	require.Error(t, err)
	require.ErrorContains(t, err, "qc supports at most one revise_triage block")
}
