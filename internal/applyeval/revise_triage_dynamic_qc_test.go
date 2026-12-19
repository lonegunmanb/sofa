package applyeval_test

import (
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const dynamicTriageRootHCL = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

model_provider "main" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}

model_provider "fast" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}

worker "a" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.main
  model         = "gpt-5"
  system_prompt = "A"
}

worker "toggle" {
  upstream      = worker.a
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.main
  model         = "gpt-5"
  system_prompt = "toggle"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.main
    dynamic "revise_triage" {
      for_each = worker.a.work_branch == "some-branch" ? tolist([1]) : tolist([])
      content {
        timeout = worker.a.work_branch == "some-branch" ? "30s" : "45s"
      }
    }
  }
}

worker "cardinality" {
  upstream      = worker.a
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.main
  model         = "gpt-5"
  system_prompt = "cardinality"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.main
    dynamic "revise_triage" {
      for_each = worker.a.work_branch == "some-branch" ? [1, 2] : []
      content {}
    }
  }
}

worker "iterator_mix" {
  upstream      = worker.a
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.main
  model         = "gpt-5"
  system_prompt = "iterator"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.main
    dynamic "revise_triage" {
      for_each = ["30s"]
      content {
        timeout = worker.a.work_branch == "some-branch" ? revise_triage.value : "60s"
      }
    }
  }
}

worker "partial_set" {
  upstream       = worker.a
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.main
  model          = "gpt-5"
  system_prompt  = "partial-set"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.main
    dynamic "revise_triage" {
      for_each = toset(["some-branch", worker.a.work_branch])
      content {
        timeout = "30s"
      }
    }
  }
}

worker "known_map_gatekeeper" {
  upstream       = worker.a
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.main
  model          = "gpt-5"
  system_prompt  = "gatekeeper"
  qc {
    criteria = { ok = "yes" }
    dynamic "gatekeeper" {
      for_each = {
        unit = { command = ["go", "test", "./..."], branch = worker.a.work_branch }
      }
      content "unit" {
        command = gatekeeper.value.command
      }
    }
  }
}

worker "provider_select" {
  upstream      = worker.a
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.main
  model         = "gpt-5"
  system_prompt = "provider"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.main
    dynamic "revise_triage" {
      for_each = [1]
      content {
        timeout        = "30s"
        model_provider = worker.a.work_branch == "some-branch" ? model_provider.fast : model_provider.main
      }
    }
  }
}

worker "partial_set_bad_timeout" {
  upstream       = worker.a
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.main
  model          = "gpt-5"
  system_prompt  = "partial-set-bad-timeout"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.main
    dynamic "revise_triage" {
      for_each = toset(["some-branch", worker.a.work_branch])
      content {
        timeout = 30
      }
    }
  }
}

worker "partial_set_bad_tokens" {
  upstream       = worker.a
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.main
  model          = "gpt-5"
  system_prompt  = "partial-set-bad-tokens"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.main
    dynamic "revise_triage" {
      for_each = toset(["some-branch", worker.a.work_branch])
      content {
        max_output_tokens = 16384.5
      }
    }
  }
}

worker "partial_set_out_of_range_tokens" {
  upstream       = worker.a
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.main
  model          = "gpt-5"
  system_prompt  = "partial-set-out-of-range-tokens"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.main
    dynamic "revise_triage" {
      for_each = toset(["some-branch", worker.a.work_branch])
      content {
        max_output_tokens = 20000
      }
    }
  }
}
`

func TestEvalReadyWorkerDeferredDynamicReviseTriageRuntimeCardinality(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), dynamicTriageRootHCL)
	planned := compileTestPlan(t, rootDir)

	t.Run("enabled on matching branch", func(t *testing.T) {
		evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
			Workers: map[string]applyeval.WorkerRuntimeResult{
				"worker.a": {WorkBranch: "some-branch", CommitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			},
		})
		require.NoError(t, err)

		cfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.toggle"))
		require.NoError(t, err)
		require.NotNil(t, cfg.QC)
		require.NotNil(t, cfg.QC.ReviseTriage)
		require.Equal(t, "30s", cfg.QC.ReviseTriage.Timeout)

		iterCfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.iterator_mix"))
		require.NoError(t, err)
		require.NotNil(t, iterCfg.QC)
		require.NotNil(t, iterCfg.QC.ReviseTriage)
		require.Equal(t, "30s", iterCfg.QC.ReviseTriage.Timeout)

		providerCfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.provider_select"))
		require.NoError(t, err)
		require.NotNil(t, providerCfg.QC)
		require.NotNil(t, providerCfg.QC.ReviseTriage)
		require.Equal(t, "model_provider.fast", workerProviderAddress(providerCfg.QC.ReviseTriage.ModelProvider))

		setCfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.partial_set"))
		require.NoError(t, err)
		require.NotNil(t, setCfg.QC)
		require.NotNil(t, setCfg.QC.ReviseTriage)
		require.Equal(t, "30s", setCfg.QC.ReviseTriage.Timeout)

		gatekeeperCfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.known_map_gatekeeper"))
		require.NoError(t, err)
		require.NotNil(t, gatekeeperCfg.QC)
		require.Len(t, gatekeeperCfg.QC.Gatekeepers, 1)
		require.Equal(t, []string{"go", "test", "./..."}, gatekeeperCfg.QC.Gatekeepers[0].Command)

		_, err = applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.cardinality"))
		require.Error(t, err)
		require.ErrorContains(t, err, "qc supports at most one revise_triage block")

		_, err = applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.partial_set_bad_timeout"))
		require.Error(t, err)
		require.ErrorContains(t, err, "qc revise_triage timeout must be a string")

		_, err = applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.partial_set_bad_tokens"))
		require.Error(t, err)
		require.ErrorContains(t, err, "max_output_tokens must be a finite whole integer")

		_, err = applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.partial_set_out_of_range_tokens"))
		require.Error(t, err)
		require.ErrorContains(t, err, "qc revise_triage max_output_tokens must be between 256 and 16384")
	})

	t.Run("disabled on other branch", func(t *testing.T) {
		evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
			Workers: map[string]applyeval.WorkerRuntimeResult{
				"worker.a": {WorkBranch: "other-branch", CommitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			},
		})
		require.NoError(t, err)

		cfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.toggle"))
		require.NoError(t, err)
		require.NotNil(t, cfg.QC)
		require.Nil(t, cfg.QC.ReviseTriage)

		iterCfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.iterator_mix"))
		require.NoError(t, err)
		require.NotNil(t, iterCfg.QC)
		require.NotNil(t, iterCfg.QC.ReviseTriage)
		require.Equal(t, "60s", iterCfg.QC.ReviseTriage.Timeout)

		providerCfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.provider_select"))
		require.NoError(t, err)
		require.NotNil(t, providerCfg.QC)
		require.NotNil(t, providerCfg.QC.ReviseTriage)
		require.Equal(t, "model_provider.main", workerProviderAddress(providerCfg.QC.ReviseTriage.ModelProvider))

		_, err = applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.partial_set"))
		require.Error(t, err)
		require.ErrorContains(t, err, "qc supports at most one revise_triage block")

		cardCfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, "worker.cardinality"))
		require.NoError(t, err)
		require.NotNil(t, cardCfg.QC)
		require.Nil(t, cardCfg.QC.ReviseTriage)
	})
}

const sensitiveTriageRootHCL = `
variable "review_profile" {
  type      = string
  sensitive = true
  default   = "internal-review-profile"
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

model_provider "main" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}

worker "a" {
  upstream       = source.project
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.main
  model          = "gpt-5"
  system_prompt  = "A"
}

worker "sensitive_partial_singleton" {
  upstream       = worker.a
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.main
  model          = "gpt-5"
  system_prompt  = "sensitive-partial-singleton"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.main
    dynamic "revise_triage" {
      for_each = toset([{ branch = worker.a.work_branch, profile = var.review_profile }])
      content {
        timeout = revise_triage.value.branch == worker.a.work_branch && worker.a.work_branch == "some-branch" ? "33s" : "34s"
      }
    }
  }
}

worker "sensitive_partial_constant" {
  upstream       = worker.a
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.main
  model          = "gpt-5"
  system_prompt  = "sensitive-partial-constant"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.main
    dynamic "revise_triage" {
      for_each = toset([{ branch = worker.a.work_branch, profile = var.review_profile }])
      content {
        timeout = "31s"
      }
    }
  }
}

worker "sensitive_known_singleton" {
  upstream       = worker.a
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.main
  model          = "gpt-5"
  system_prompt  = "sensitive-known-singleton"
  qc {
    criteria       = { ok = "yes" }
    model_provider = model_provider.main
    dynamic "revise_triage" {
      for_each = toset([{ branch = "some-branch", profile = var.review_profile }])
      content {
        timeout = "32s"
      }
    }
  }
}
`

func TestEvalReadyWorkerSensitiveDynamicTriageSetPreservesMarks(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	writeHCLFile(t, filepath.Join(rootDir, "main.sofa.hcl"), sensitiveTriageRootHCL)
	planned := compileTestPlan(t, rootDir)
	for _, address := range []string{
		"worker.sensitive_partial_singleton",
		"worker.sensitive_partial_constant",
		"worker.sensitive_known_singleton",
	} {
		node := nodeByAddress(t, planned, address)
		expr := node.Config.GetAttr("deferred_expression").AsString()
		require.Contains(t, expr, "var.review_profile")
		require.NotContains(t, expr, "internal-review-profile")
	}

	cases := []struct {
		name     string
		branch   string
		timeouts map[string]string
	}{
		{
			name:   "matching branch",
			branch: "some-branch",
			timeouts: map[string]string{
				"worker.sensitive_partial_singleton": "33s",
				"worker.sensitive_partial_constant":  "31s",
				"worker.sensitive_known_singleton":   "32s",
			},
		},
		{
			name:   "other branch",
			branch: "other-branch",
			timeouts: map[string]string{
				"worker.sensitive_partial_singleton": "34s",
				"worker.sensitive_partial_constant":  "31s",
				"worker.sensitive_known_singleton":   "32s",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
				Workers: map[string]applyeval.WorkerRuntimeResult{
					"worker.a": {WorkBranch: tc.branch, CommitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
				},
			})
			require.NoError(t, err)
			require.True(t, evalCtx.Variables["var"].GetAttr("review_profile").IsMarked())
			for address, timeout := range tc.timeouts {
				cfg, err := applyeval.EvalReadyWorker(evalCtx, nodeByAddress(t, planned, address))
				require.NoError(t, err)
				require.NotNil(t, cfg.QC)
				require.NotNil(t, cfg.QC.ReviseTriage)
				require.Equal(t, timeout, cfg.QC.ReviseTriage.Timeout)
			}
		})
	}
}

func workerProviderAddress(v cty.Value) string {
	unmarked, _ := v.UnmarkDeep()
	if unmarked == cty.NilVal || unmarked.IsNull() || !unmarked.IsKnown() {
		return ""
	}
	return unmarked.GetAttr("address").AsString()
}
