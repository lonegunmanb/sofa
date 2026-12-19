package diverge

import (
	"testing"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func divergeProviderObject(name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("model_provider." + name),
		"kind":    cty.StringVal("model_provider"),
		"name":    cty.StringVal(name),
	})
}

func TestDivergeQCSelfValueReviseTriage(t *testing.T) {
	absent := qcSelfValue(&workerspec.QCConfig{Criteria: cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})})
	require.True(t, absent.GetAttr("revise_triage").IsNull())

	withRT := qcSelfValue(&workerspec.QCConfig{
		Criteria: cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")}),
		ReviseTriage: &workerspec.QCReviseTriageSpec{
			ModelProvider: divergeProviderObject("openai"), ModelProviderSet: true,
			Model: "fast-model", ReasoningEffort: "low", Timeout: "45s", MaxOutputTokens: 1024,
		},
	})
	rt := withRT.GetAttr("revise_triage")
	require.False(t, rt.IsNull())
	require.False(t, rt.Type().HasAttribute("enabled"))
	require.Equal(t, "model_provider.openai", rt.GetAttr("model_provider").GetAttr("address").AsString())
	require.Equal(t, "fast-model", rt.GetAttr("model").AsString())
	require.Equal(t, "low", rt.GetAttr("reasoning_effort").AsString())
	require.Equal(t, "45s", rt.GetAttr("timeout").AsString())
	n, _ := rt.GetAttr("max_output_tokens").AsBigFloat().Int64()
	require.Equal(t, int64(1024), n)
}

func TestApplyHCLOverrideValidatesReviseTriage(t *testing.T) {
	source := func(reviseTriageBody string) string {
		return `
worker "implement" {
  upstream       = source.repo
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.openai
  model          = "gpt-5"
  system_prompt  = "sys"
  qc {
    criteria       = { correctness = "must pass" }
    model_provider = null
` + reviseTriageBody + `
  }
}
`
	}
	enabled := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: source("    revise_triage {}"),
		Override:    source("    revise_triage {}"),
		Mode:        OverrideModeReplace,
		EvalCtx:     testEvalContext(t),
	})
	require.NotEmpty(t, enabled.Diagnostics)
	require.Contains(t, enabled.Diagnostics[0].Summary, "revise_triage")

	disabled := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: source(""),
		Override:    source(""),
		Mode:        OverrideModeReplace,
		EvalCtx:     testEvalContext(t),
	})
	require.Empty(t, disabled.Diagnostics, "%#v", disabled.Diagnostics)
	require.NotNil(t, disabled.Worker)
	require.NotNil(t, disabled.Worker.QC)
	require.Nil(t, disabled.Worker.QC.ReviseTriage)

	enabledAttr := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.implement",
		Kind:        "worker",
		ShortName:   "implement",
		OriginalHCL: source(""),
		Override:    source(`    revise_triage { enabled = true }`),
		Mode:        OverrideModeReplace,
		EvalCtx:     testEvalContext(t),
	})
	require.NotEmpty(t, enabledAttr.Diagnostics)
	combined := enabledAttr.Diagnostics[0].Summary + enabledAttr.Diagnostics[0].Detail
	require.Contains(t, combined, `unsupported argument "enabled"`)
}

func TestApplyHCLOverrideDynamicReviseTriage(t *testing.T) {
	source := func(reviseTriageBody string) string {
		return `
worker "implement" {
  upstream       = source.repo
  sandbox        = sandbox.go_env
  harness        = harness.local
  model_provider = model_provider.openai
  model          = "gpt-5"
  system_prompt  = "sys"
  qc {
    criteria = { correctness = "must pass" }
` + reviseTriageBody + `
  }
}
`
	}
	t.Run("zero elements disables", func(t *testing.T) {
		block := `    dynamic "revise_triage" {
      for_each = []
      content {}
    }`
		res := ApplyHCLOverride(ApplyHCLOverrideRequest{
			NodeAddr:    "worker.implement",
			Kind:        "worker",
			ShortName:   "implement",
			OriginalHCL: source(block),
			Override:    source(block),
			Mode:        OverrideModeReplace,
			EvalCtx:     testEvalContext(t),
		})
		require.Empty(t, res.Diagnostics, "%#v", res.Diagnostics)
		require.NotNil(t, res.Worker)
		require.NotNil(t, res.Worker.QC)
		require.Nil(t, res.Worker.QC.ReviseTriage)
	})
	t.Run("one element enables", func(t *testing.T) {
		block := `    dynamic "revise_triage" {
      for_each = [1]
      content {}
    }`
		res := ApplyHCLOverride(ApplyHCLOverrideRequest{
			NodeAddr:    "worker.implement",
			Kind:        "worker",
			ShortName:   "implement",
			OriginalHCL: source(block),
			Override:    source(block),
			Mode:        OverrideModeReplace,
			EvalCtx:     testEvalContext(t),
		})
		require.Empty(t, res.Diagnostics, "%#v", res.Diagnostics)
		require.NotNil(t, res.Worker)
		require.NotNil(t, res.Worker.QC)
		require.NotNil(t, res.Worker.QC.ReviseTriage)
	})
	t.Run("multiple elements rejected", func(t *testing.T) {
		block := `    dynamic "revise_triage" {
      for_each = [1, 2]
      content {}
    }`
		res := ApplyHCLOverride(ApplyHCLOverrideRequest{
			NodeAddr:    "worker.implement",
			Kind:        "worker",
			ShortName:   "implement",
			OriginalHCL: source(block),
			Override:    source(block),
			Mode:        OverrideModeReplace,
			EvalCtx:     testEvalContext(t),
		})
		require.NotEmpty(t, res.Diagnostics)
		combined := res.Diagnostics[0].Summary + res.Diagnostics[0].Detail
		require.Contains(t, combined, "qc supports at most one revise_triage block")
	})
}

func TestExportDynamicShardReviseTriageRoundTrip(t *testing.T) {
	ctx := testEvalContext(t)
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})
	rtSpec := &workerspec.QCReviseTriageSpec{
		ModelProvider:    divergeProviderObject("openai"),
		ModelProviderSet: true,
		Model:            "fast-model",
		ReasoningEffort:  "low",
		Timeout:          "45s",
		MaxOutputTokens:  1024,
	}
	item := workerspec.NamedWorkerItem{
		Name: "shard",
		Config: workerspec.Config{
			Sandbox:      sandboxObject("go_env", "container"),
			Harness:      harnessObject("local"),
			Model:        "gpt-5",
			SystemPrompt: cty.StringVal("sys"),
			Prompt:       cty.StringVal("body"),
			QC: &workerspec.QCConfig{
				Criteria:     criteria,
				ReviseTriage: rtSpec,
			},
		},
		Value: cty.ObjectVal(map[string]cty.Value{
			"upstream":      ctx.Variables["source"].GetAttr("repo"),
			"sandbox":       sandboxObject("go_env", "container"),
			"harness":       harnessObject("local"),
			"model":         cty.StringVal("gpt-5"),
			"system_prompt": cty.StringVal("sys"),
			"prompt":        cty.StringVal("body"),
			"qc": cty.ObjectVal(map[string]cty.Value{
				"criteria":      criteria,
				"revise_triage": cty.EmptyObjectVal,
			}),
		}),
	}
	res := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:    `dynamic_worker.dynamic["shard"]`,
		Kind:        "dynamic_worker",
		ShortName:   "shard",
		DynamicItem: &item,
	})
	require.Empty(t, res.Diagnostics)
	require.Contains(t, res.HCL, "revise_triage {")
	require.NotContains(t, res.HCL, "enabled")
	require.Contains(t, res.HCL, "= model_provider.openai")
	require.Contains(t, res.HCL, `"fast-model"`)
	require.Contains(t, res.HCL, `"45s"`)
	require.Contains(t, res.HCL, "max_output_tokens = 1024")

	back := ApplyHCLOverride(ApplyHCLOverrideRequest{
		NodeAddr:    "worker.shard",
		Kind:        "worker",
		ShortName:   "shard",
		OriginalHCL: res.HCL,
		Override:    res.HCL,
		Mode:        OverrideModeReplace,
		EvalCtx:     ctx,
		Self:        item.Value,
	})
	require.Empty(t, back.Diagnostics, "%#v", back.Diagnostics)
	require.NotNil(t, back.Worker)
	require.NotNil(t, back.Worker.QC)
	require.NotNil(t, back.Worker.QC.ReviseTriage)
	require.Equal(t, "model_provider.openai", workerspec.BlockAddress(back.Worker.QC.ReviseTriage.ModelProvider))
	require.Equal(t, "fast-model", back.Worker.QC.ReviseTriage.Model)
	require.Equal(t, 1024, back.Worker.QC.ReviseTriage.MaxOutputTokens)

	absent := item
	absent.Config.QC = nil
	absent.Value = cty.ObjectVal(map[string]cty.Value{
		"upstream":      ctx.Variables["source"].GetAttr("repo"),
		"sandbox":       sandboxObject("go_env", "container"),
		"harness":       harnessObject("local"),
		"model":         cty.StringVal("gpt-5"),
		"system_prompt": cty.StringVal("sys"),
		"prompt":        cty.StringVal("body"),
	})
	absentRes := ExportNodeHCL(ExportNodeHCLRequest{
		NodeAddr:    `dynamic_worker.dynamic["shard"]`,
		Kind:        "dynamic_worker",
		ShortName:   "shard",
		DynamicItem: &absent,
	})
	require.Empty(t, absentRes.Diagnostics)
	require.NotContains(t, absentRes.HCL, "revise_triage")
	require.NotContains(t, absentRes.HCL, "qc {")
}
