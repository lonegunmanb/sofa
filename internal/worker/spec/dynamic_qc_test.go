package spec

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func unknownUpstreamBranchVariables() map[string]cty.Value {
	return map[string]cty.Value{
		"worker": cty.ObjectVal(map[string]cty.Value{
			"plan": cty.ObjectVal(map[string]cty.Value{
				"work_branch": cty.UnknownVal(cty.String),
				"commit_sha":  cty.UnknownVal(cty.String),
			}),
		}),
	}
}

func TestDynamicReviseTriageUnknownForEachDeferredWithoutPanic(t *testing.T) {
	cases := []struct {
		name           string
		forEach        string
		content        string
		wantExprSubstr []string
	}{
		{
			name:    "unknown upstream conditional list with mixed iterator leaf",
			forEach: `worker.plan.work_branch == "some-branch" ? tolist(["30s"]) : tolist([])`,
			content: `timeout = worker.plan.work_branch == "some-branch" ? revise_triage.value : "60s"`,
			wantExprSubstr: []string{
				"[for revise_triage in",
				"__sofa_qc_key, __sofa_qc_value",
				"revise_triage.value",
				`worker.plan.work_branch == "some-branch"`,
			},
		},
		{
			name:    "unknown upstream conditional set",
			forEach: `worker.plan.work_branch == "some-branch" ? toset(["30s"]) : toset([])`,
			content: `timeout = revise_triage.value`,
			wantExprSubstr: []string{
				"[for revise_triage in",
				"[for __sofa_qc_value in",
				"timeout = revise_triage.value",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := `worker "w" {
  upstream      = worker.plan
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = ` + tc.forEach + `
      content {
        ` + tc.content + `
      }
    }
  }
}`
			w, err := decodeWorkerHCL(t, source, unknownUpstreamBranchVariables())
			require.NoError(t, err)
			expr := w.WorkerConfig().DeferredExpression
			require.NotEmpty(t, expr)
			require.NotContains(t, expr, "enabled")
			for _, want := range tc.wantExprSubstr {
				require.Contains(t, expr, want)
			}
			require.NoError(t, w.validatePlannedReviseTriage())
		})
	}
}

func TestDynamicKnownCollectionUnknownChildFieldExpands(t *testing.T) {
	cases := []struct {
		name        string
		forEach     string
		wantCommand []string
	}{
		{
			name:        "known map with unknown record field",
			forEach:     `{ unit = { command = ["go", "test", "./..."], branch = worker.plan.work_branch } }`,
			wantCommand: []string{"go", "test", "./..."},
		},
		{
			name:        "known tuple with unknown record field",
			forEach:     `[{ command = ["go", "vet", "./..."], branch = worker.plan.work_branch }]`,
			wantCommand: []string{"go", "vet", "./..."},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := `worker "w" {
  upstream      = worker.plan
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    dynamic "gatekeeper" {
      for_each = ` + tc.forEach + `
      content "unit" {
        command = gatekeeper.value.command
      }
    }
  }
}`
			w, err := decodeWorkerHCL(t, source, unknownUpstreamBranchVariables())
			require.NoError(t, err)
			require.Len(t, w.WorkerConfig().QC.Gatekeepers, 1)
			require.Equal(t, tc.wantCommand, w.WorkerConfig().QC.Gatekeepers[0].Command)
		})
	}
}

func TestDynamicReviseTriageKnownCollectionUnknownChildDeferred(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = worker.plan
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = [{ timeout = worker.plan.work_branch }]
      content {
        timeout = revise_triage.value.timeout
      }
    }
  }
}`, unknownUpstreamBranchVariables())
	require.NoError(t, err)
	expr := w.WorkerConfig().DeferredExpression
	require.NotEmpty(t, expr)
	require.Contains(t, expr, "[for revise_triage in")
	require.NoError(t, w.validatePlannedReviseTriage())
}

func TestDynamicReviseTriagePartialSetDeferred(t *testing.T) {
	w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = worker.plan
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = toset(["some-branch", worker.plan.work_branch])
      content {
        timeout = "30s"
      }
    }
  }
}`, unknownUpstreamBranchVariables())
	require.NoError(t, err)
	expr := w.WorkerConfig().DeferredExpression
	require.NotEmpty(t, expr)
	require.Contains(t, expr, "[for revise_triage in")
	require.Contains(t, expr, "[for __sofa_qc_value in")
	require.Contains(t, expr, `toset(["some-branch", worker.plan.work_branch])`)
	require.NoError(t, w.validatePlannedReviseTriage())
}

func TestDynamicReviseTriageKnownCardinalitySingletonValidatesFields(t *testing.T) {
	t.Run("valid singleton with unknown member plans eagerly", func(t *testing.T) {
		w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = worker.plan
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = toset([worker.plan.work_branch])
      content {
        timeout = "30s"
      }
    }
  }
}`, unknownUpstreamBranchVariables())
		require.NoError(t, err)
		require.NotNil(t, w.WorkerConfig().QC.ReviseTriage)
		require.Equal(t, "30s", w.WorkerConfig().QC.ReviseTriage.Timeout)
		require.NotContains(t, w.WorkerConfig().DeferredExpression, "[for revise_triage")
	})

	t.Run("numeric timeout rejected at plan", func(t *testing.T) {
		_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = worker.plan
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = toset([worker.plan.work_branch])
      content {
        timeout = 30
      }
    }
  }
}`, unknownUpstreamBranchVariables())
		require.Error(t, err)
		require.ErrorContains(t, err, "qc revise_triage timeout must be a string")
	})

	t.Run("fractional max_output_tokens rejected at plan", func(t *testing.T) {
		_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = worker.plan
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = toset([worker.plan.work_branch])
      content {
        max_output_tokens = 16384.5
      }
    }
  }
}`, unknownUpstreamBranchVariables())
		require.Error(t, err)
		require.ErrorContains(t, err, "max_output_tokens must be a finite whole integer")
	})

	t.Run("out of range max_output_tokens rejected at plan", func(t *testing.T) {
		_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = worker.plan
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = toset([worker.plan.work_branch])
      content {
        max_output_tokens = 20000
      }
    }
  }
}`, unknownUpstreamBranchVariables())
		require.Error(t, err)
		require.ErrorContains(t, err, "qc revise_triage max_output_tokens must be between 256 and 16384")
	})
}

func TestDynamicReviseTriageSensitiveSetDeferredPreservesMarks(t *testing.T) {
	variables := unknownUpstreamBranchVariables()
	variables["var"] = cty.ObjectVal(map[string]cty.Value{
		"review_profile": cty.StringVal("internal-review-profile").Mark("sensitive"),
	})
	cases := []struct {
		name        string
		forEach     string
		content     string
		wantForEach string
	}{
		{
			name:        "sensitive partial singleton with iterator reference",
			forEach:     `toset([{ branch = worker.plan.work_branch, profile = var.review_profile }])`,
			content:     `timeout = revise_triage.value.branch == worker.plan.work_branch ? "30s" : "60s"`,
			wantForEach: `toset([{ branch = worker.plan.work_branch, profile = var.review_profile }])`,
		},
		{
			name:        "sensitive partial singleton with constant content",
			forEach:     `toset([{ branch = worker.plan.work_branch, profile = var.review_profile }])`,
			content:     `timeout = "30s"`,
			wantForEach: `toset([{ branch = worker.plan.work_branch, profile = var.review_profile }])`,
		},
		{
			name:        "sensitive known singleton",
			forEach:     `toset([{ branch = "some-branch", profile = var.review_profile }])`,
			content:     `timeout = "30s"`,
			wantForEach: `toset([{ branch = "some-branch", profile = var.review_profile }])`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := `worker "w" {
  upstream      = worker.plan
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = ` + tc.forEach + `
      content {
        ` + tc.content + `
      }
    }
  }
}`
			w, err := decodeWorkerHCL(t, source, variables)
			require.NoError(t, err)
			expr := w.WorkerConfig().DeferredExpression
			require.NotEmpty(t, expr)
			require.Contains(t, expr, "[for revise_triage in")
			require.Contains(t, expr, "[for __sofa_qc_value in")
			require.Contains(t, expr, tc.wantForEach)
			require.Contains(t, expr, "var.review_profile")
			require.NotContains(t, expr, "internal-review-profile")
			require.NoError(t, w.validatePlannedReviseTriage())
		})
	}
}

func TestDynamicNonTriageUnknownForEachRejectedWithoutPanic(t *testing.T) {
	_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = worker.plan
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    dynamic "gatekeeper" {
      for_each = worker.plan.work_branch == "some-branch" ? ["unit"] : []
      content "unit" {
        command = ["go", "test", gatekeeper.value, "./..."]
      }
    }
  }
}`, unknownUpstreamBranchVariables())
	require.Error(t, err)
	require.ErrorContains(t, err, "dynamic \"gatekeeper\" block for_each must be known during planning")
}
