package config_test

import (
	"context"
	"path/filepath"
	"testing"

	configactor "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExtractNodeEnvRefsCollectsBothArbitratorExperts locks the zero-trust credential
// contract: both heterogeneous experts (and the arbitrator node itself) must surface their
// own harness env_refs and model_provider api_key_ref, while unrelated secrets stay hidden.
func TestExtractNodeEnvRefsCollectsBothArbitratorExperts(t *testing.T) {
	rootDir := t.TempDir()
	writeHCL(t, filepath.Join(rootDir, "main.sofa.hcl"), `
source "primary" {
  url       = "https://github.com/example/repo.git"
  branch    = "main"
  token_ref = "HOST_PRIMARY_GIT_TOKEN"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "work_h" {
  env_refs = {
    WORK_KEY = "HOST_WORK_HARNESS_KEY"
  }
}

harness "expert_h1" {
  env_refs = {
    EXPERT1_KEY = "HOST_EXPERT1_HARNESS_KEY"
  }
}

harness "expert_h2" {
  env_refs = {
    EXPERT2_KEY = "HOST_EXPERT2_HARNESS_KEY"
  }
}

harness "unused_h" {
  env_refs = {
    UNUSED_KEY = "HOST_UNUSED_KEY"
  }
}

model_provider "work_mp" {
  type        = "openai"
  endpoint    = "https://api.openai.com/v1"
  api_key_ref = "HOST_WORK_MP_KEY"
}

model_provider "expert_mp1" {
  type        = "anthropic"
  endpoint    = "https://api.anthropic.com"
  api_key_ref = "HOST_EXPERT1_MP_KEY"
}

model_provider "expert_mp2" {
  type        = "openai"
  endpoint    = "https://api.openai.com/v1"
  api_key_ref = "HOST_EXPERT2_MP_KEY"
}

arbitrator "duo_review" "default" {
  trigger_after_round = 2

  expert1 {
    harness        = harness.expert_h1
    model_provider = model_provider.expert_mp1
    model          = "claude-opus-4-6"
  }

  expert2 {
    harness        = harness.expert_h2
    model_provider = model_provider.expert_mp2
    model          = "gpt-5.3-codex"
  }
}

worker "w" {
  upstream       = source.primary
  sandbox        = sandbox.go_env
  harness        = harness.work_h
  model_provider = model_provider.work_mp
  model          = "gpt-5"
  system_prompt  = "sys"

  qc {
    criteria   = { correctness = "ok" }
    arbitrator = arbitrator.duo_review.default
  }
}
`)

	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:    context.Background(),
		Directory:  rootDir,
		BundlePath: "main",
	})
	require.NoError(t, cfg.Init(loaded.Blocks))
	require.NoError(t, cfg.RunPlan())

	planned, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	workerRefs, err := configactor.ExtractNodeEnvRefs(planned, "worker.w")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"HOST_EXPERT1_HARNESS_KEY",
		"HOST_EXPERT1_MP_KEY",
		"HOST_EXPERT2_HARNESS_KEY",
		"HOST_EXPERT2_MP_KEY",
		"HOST_PRIMARY_GIT_TOKEN",
		"HOST_WORK_HARNESS_KEY",
		"HOST_WORK_MP_KEY",
	}, workerRefs)
	assert.NotContains(t, workerRefs, "HOST_UNUSED_KEY")

	arbitratorRefs, err := configactor.ExtractNodeEnvRefs(planned, "arbitrator.duo_review.default")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"HOST_EXPERT1_HARNESS_KEY",
		"HOST_EXPERT1_MP_KEY",
		"HOST_EXPERT2_HARNESS_KEY",
		"HOST_EXPERT2_MP_KEY",
	}, arbitratorRefs)
}
