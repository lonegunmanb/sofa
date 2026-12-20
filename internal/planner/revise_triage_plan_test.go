package planner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/config"
	coreplan "github.com/lonegunmanb/sofa/internal/plan"
	"github.com/stretchr/testify/require"
)

func runReviseTriagePlanFixture(t *testing.T, hcl string) (*SofaConfig, error) {
	t.Helper()
	rootDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(rootDir, "main.sofa.hcl"), []byte(hcl), 0o600))
	loaded, diags, err := config.LoadDirectoryContext(context.Background(), rootDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	cfg := NewSofaConfig(ConfigArgs{Context: context.Background(), Directory: rootDir})
	if err := cfg.Init(loaded.Blocks); err != nil {
		return cfg, err
	}
	return cfg, cfg.RunPlan()
}

func reviseTriageFixture(modelProvider, workerProvider, qcBody string) string {
	return `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "local" {}

` + modelProvider + `

worker "w" {
  upstream      = source.project
  sandbox       = sandbox.go_env
  harness       = harness.local
  ` + workerProvider + `
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    ` + qcBody + `
  }
}
`
}

func TestPlanRejectsInvalidQCReviseTriage(t *testing.T) {
	t.Parallel()
	provider := `model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}`
	cases := map[string]struct {
		hcl  string
		want string
	}{
		"missing provider": {
			hcl: reviseTriageFixture("", "", `criteria = { ok = "yes" }
    revise_triage {}`),
			want: "model_provider",
		},
		"qc explicit null provider": {
			hcl: reviseTriageFixture(provider, "model_provider = model_provider.openai", `criteria = { ok = "yes" }
    model_provider = null
    revise_triage {}`),
			want: "model_provider",
		},
		"timeout out of range": {
			hcl: reviseTriageFixture(provider, "model_provider = model_provider.openai", `criteria = { ok = "yes" }
    revise_triage { timeout = "4s" }`),
			want: "timeout",
		},
		"max tokens out of range": {
			hcl: reviseTriageFixture(provider, "model_provider = model_provider.openai", `criteria = { ok = "yes" }
    revise_triage { max_output_tokens = 100 }`),
			want: "max_output_tokens",
		},
		"enabled attribute rejected": {
			hcl: reviseTriageFixture(provider, "model_provider = model_provider.openai", `criteria = { ok = "yes" }
    revise_triage { enabled = true }`),
			want: `unsupported argument "enabled"`,
		},
		"dynamic multiple elements rejected": {
			hcl: reviseTriageFixture(provider, "model_provider = model_provider.openai", `criteria = { ok = "yes" }
    dynamic "revise_triage" {
      for_each = [1, 2]
      content {}
    }`),
			want: "qc supports at most one revise_triage block",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := runReviseTriagePlanFixture(t, tc.hcl)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestPlanQCReviseTriageDisabledAndOwnProviderExport(t *testing.T) {
	t.Parallel()
	t.Run("dynamic zero elements disables and bypasses provider requirement", func(t *testing.T) {
		cfg, err := runReviseTriagePlanFixture(t, reviseTriageFixture("", "", `criteria = { ok = "yes" }
    dynamic "revise_triage" {
      for_each = []
      content {}
    }`))
		require.NoError(t, err)
		exported, err := cfg.ExportPlan(ExportOptions{})
		require.NoError(t, err)
		for _, node := range exported.Nodes() {
			if node.Address != "worker.w" {
				continue
			}
			rt := node.Config.GetAttr("qc").GetAttr("revise_triage")
			require.True(t, rt.IsNull())
			return
		}
		t.Fatal("worker.w missing")
	})

	t.Run("dynamic one element enables triage", func(t *testing.T) {
		provider := `model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}`
		cfg, err := runReviseTriagePlanFixture(t, reviseTriageFixture(provider, "", `criteria = { ok = "yes" }
    dynamic "revise_triage" {
      for_each = [1]
      content {
        model_provider = model_provider.openai
        timeout        = "30s"
      }
    }`))
		require.NoError(t, err)
		exported, err := cfg.ExportPlan(ExportOptions{})
		require.NoError(t, err)
		for _, node := range exported.Nodes() {
			if node.Address != "worker.w" {
				continue
			}
			rt := node.Config.GetAttr("qc").GetAttr("revise_triage")
			require.False(t, rt.IsNull())
			require.Equal(t, "30s", rt.GetAttr("timeout").AsString())
			require.False(t, rt.Type().HasAttribute("enabled"))
			return
		}
		t.Fatal("worker.w missing")
	})

	t.Run("own provider accepted and exported", func(t *testing.T) {
		provider := `model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}`
		cfg, err := runReviseTriagePlanFixture(t, reviseTriageFixture(provider, "", `criteria = { ok = "yes" }
    revise_triage {
      model_provider   = model_provider.openai
      model            = "fast-model"
      reasoning_effort = "low"
      timeout          = "45s"
      max_output_tokens = 1024
    }`))
		require.NoError(t, err)
		exported, err := cfg.ExportPlan(ExportOptions{})
		require.NoError(t, err)
		for _, node := range exported.Nodes() {
			if node.Address != "worker.w" {
				continue
			}
			rt := node.Config.GetAttr("qc").GetAttr("revise_triage")
			require.False(t, rt.IsNull())
			require.False(t, rt.Type().HasAttribute("enabled"))
			require.True(t, rt.GetAttr("model_provider_set").True())
			require.Equal(t, "model_provider.openai", rt.GetAttr("model_provider").GetAttr("address").AsString())
			require.Equal(t, "fast-model", rt.GetAttr("model").AsString())
			require.Equal(t, "45s", rt.GetAttr("timeout").AsString())
			n, _ := rt.GetAttr("max_output_tokens").AsBigFloat().Int64()
			require.Equal(t, int64(1024), n)
			return
		}
		t.Fatal("worker.w missing")
	})

	t.Run("absent revise_triage stays null", func(t *testing.T) {
		cfg, err := runReviseTriagePlanFixture(t, reviseTriageFixture("", "", `criteria = { ok = "yes" }`))
		require.NoError(t, err)
		exported, err := cfg.ExportPlan(ExportOptions{})
		require.NoError(t, err)
		for _, node := range exported.Nodes() {
			if node.Address != "worker.w" {
				continue
			}
			rt := node.Config.GetAttr("qc").GetAttr("revise_triage")
			require.True(t, rt.IsNull())
			return
		}
		t.Fatal("worker.w missing")
	})
}

func TestPlanQCReviseTriageSensitiveGuidanceRedactedInDisplay(t *testing.T) {
	t.Parallel()
	const secret = "SYNTH_GUIDANCE_SECRET_XYZ"
	provider := `model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}`
	hcl := `variable "triage_policy" {
  type      = string
  default   = "` + secret + `"
  sensitive = true
}
` + reviseTriageFixture(provider, "", `criteria = { ok = "yes" }
    revise_triage {
      model_provider = model_provider.openai
      guidance       = var.triage_policy
    }`)
	cfg, err := runReviseTriagePlanFixture(t, hcl)
	require.NoError(t, err)
	exported, err := cfg.ExportPlan(ExportOptions{})
	require.NoError(t, err)

	found := false
	for _, node := range exported.Nodes() {
		if node.Address != "worker.w" {
			continue
		}
		found = true
		guidance := node.Config.GetAttr("qc").GetAttr("revise_triage").GetAttr("guidance")
		require.True(t, guidance.HasMarkDeep(golden.SensitiveMark))
		unmarked, _ := guidance.UnmarkDeep()
		require.Equal(t, secret, unmarked.AsString())
	}
	require.True(t, found, "worker.w missing")

	display, err := coreplan.Display(exported)
	require.NoError(t, err)
	require.NotContains(t, display, secret)
	require.Contains(t, display, "<sensitive>")
}
