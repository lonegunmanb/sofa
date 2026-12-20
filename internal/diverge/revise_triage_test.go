package diverge

import (
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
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

func TestIssue136_DivergeReviseTriageMaxConsecutivePedanticRounds(t *testing.T) {
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})
	t.Run("self value defaults to 2 and preserves explicit zero", func(t *testing.T) {
		defaulted := qcSelfValue(&workerspec.QCConfig{
			Criteria:     criteria,
			ReviseTriage: workerspec.DefaultQCReviseTriageSpec(),
		}).GetAttr("revise_triage")
		n, _ := defaulted.GetAttr("max_consecutive_pedantic_rounds").AsBigFloat().Int64()
		require.Equal(t, int64(2), n)

		disabled := workerspec.DefaultQCReviseTriageSpec()
		disabled.MaxConsecutivePedanticRounds = 0
		disabled.MaxConsecutivePedanticRoundsSet = true
		zero := qcSelfValue(&workerspec.QCConfig{
			Criteria:     criteria,
			ReviseTriage: disabled,
		}).GetAttr("revise_triage")
		z, _ := zero.GetAttr("max_consecutive_pedantic_rounds").AsBigFloat().Int64()
		require.Equal(t, int64(0), z)

		legacy := qcSelfValue(&workerspec.QCConfig{
			Criteria:     criteria,
			ReviseTriage: &workerspec.QCReviseTriageSpec{},
		}).GetAttr("revise_triage")
		l, _ := legacy.GetAttr("max_consecutive_pedantic_rounds").AsBigFloat().Int64()
		require.Equal(t, int64(2), l)
	})

	t.Run("export includes attribute and round-trips", func(t *testing.T) {
		ctx := testEvalContext(t)
		rtSpec := workerspec.DefaultQCReviseTriageSpec()
		rtSpec.ModelProvider = divergeProviderObject("openai")
		rtSpec.ModelProviderSet = true
		rtSpec.Model = "fast-model"
		rtSpec.MaxConsecutivePedanticRounds = 4
		rtSpec.MaxConsecutivePedanticRoundsSet = true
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
					"revise_triage": reviseTriageSelfValue(rtSpec),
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
		require.Contains(t, res.HCL, "max_consecutive_pedantic_rounds = 4")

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
		require.True(t, back.Worker.QC.ReviseTriage.MaxConsecutivePedanticRoundsSet)
		require.Equal(t, 4, back.Worker.QC.ReviseTriage.EffectiveMaxConsecutivePedanticRounds())
	})

	t.Run("negative override rejected", func(t *testing.T) {
		source := func(body string) string {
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
` + body + `
  }
}
`
		}
		res := ApplyHCLOverride(ApplyHCLOverrideRequest{
			NodeAddr:    "worker.implement",
			Kind:        "worker",
			ShortName:   "implement",
			OriginalHCL: source(""),
			Override:    source(`    revise_triage { max_consecutive_pedantic_rounds = -1 }`),
			Mode:        OverrideModeReplace,
			EvalCtx:     testEvalContext(t),
		})
		require.NotEmpty(t, res.Diagnostics)
		combined := res.Diagnostics[0].Summary + res.Diagnostics[0].Detail
		require.Contains(t, combined, "max_consecutive_pedantic_rounds")
	})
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
		Guidance:         "gate only production runtime changes",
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
	require.Contains(t, res.HCL, "max_output_tokens")
	require.Contains(t, res.HCL, "1024")
	require.Contains(t, res.HCL, `guidance`)
	require.Contains(t, res.HCL, `gate only production runtime changes`)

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
	require.Equal(t, "gate only production runtime changes", back.Worker.QC.ReviseTriage.Guidance)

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

func TestDivergeReviseTriageGuidanceLiteralAndSensitiveRoundTrip(t *testing.T) {
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})
	newItem := func(ctx *hcl.EvalContext, rt *workerspec.QCReviseTriageSpec) workerspec.NamedWorkerItem {
		qc := &workerspec.QCConfig{Criteria: criteria, ReviseTriage: rt}
		return workerspec.NamedWorkerItem{
			Name: "shard",
			Config: workerspec.Config{
				Sandbox:      sandboxObject("go_env", "container"),
				Harness:      harnessObject("local"),
				Model:        "gpt-5",
				SystemPrompt: cty.StringVal("sys"),
				Prompt:       cty.StringVal("body"),
				QC:           qc,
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
					"revise_triage": reviseTriageSelfValue(rt),
				}),
			}),
		}
	}

	t.Run("literal template markers round-trip", func(t *testing.T) {
		const literal = "Keep ${HOME} literal %{if true}yes%{endif}"
		rt := &workerspec.QCReviseTriageSpec{
			ModelProvider: divergeProviderObject("openai"), ModelProviderSet: true,
			Model: "fast-model", ReasoningEffort: "low", Timeout: "45s", MaxOutputTokens: 1024,
			Guidance: literal,
		}
		ctx := testEvalContext(t)
		item := newItem(ctx, rt)
		res := ExportNodeHCL(ExportNodeHCLRequest{
			NodeAddr: `dynamic_worker.dynamic["shard"]`, Kind: "dynamic_worker", ShortName: "shard", DynamicItem: &item,
		})
		require.Empty(t, res.Diagnostics)
		require.Contains(t, res.HCL, `$${HOME}`)
		require.Contains(t, res.HCL, `%%{if true}yes%%{endif}`)

		back := ApplyHCLOverride(ApplyHCLOverrideRequest{
			NodeAddr: "worker.shard", Kind: "worker", ShortName: "shard",
			OriginalHCL: res.HCL, Override: res.HCL, Mode: OverrideModeReplace,
			EvalCtx: ctx, Self: item.Value,
		})
		require.Empty(t, back.Diagnostics, "%#v", back.Diagnostics)
		require.NotNil(t, back.Worker)
		require.NotNil(t, back.Worker.QC)
		require.NotNil(t, back.Worker.QC.ReviseTriage)
		require.Equal(t, literal, back.Worker.QC.ReviseTriage.Guidance)
		require.False(t, back.Worker.QC.ReviseTriage.GuidanceSensitive)
	})

	t.Run("sensitive guidance never exported literally", func(t *testing.T) {
		const secret = "SYNTH_GUIDANCE_SECRET_XYZ"
		rt := &workerspec.QCReviseTriageSpec{
			ModelProvider: divergeProviderObject("openai"), ModelProviderSet: true,
			Model: "fast-model", ReasoningEffort: "low", Timeout: "45s", MaxOutputTokens: 1024,
			Guidance: secret, GuidanceSensitive: true,
		}
		ctx := testEvalContext(t)
		item := newItem(ctx, rt)
		res := ExportNodeHCL(ExportNodeHCLRequest{
			NodeAddr: `dynamic_worker.dynamic["shard"]`, Kind: "dynamic_worker", ShortName: "shard", DynamicItem: &item,
		})
		require.Empty(t, res.Diagnostics)
		require.NotContains(t, res.HCL, secret)
		require.Contains(t, res.HCL, "self.qc.revise_triage.guidance")
		require.Contains(t, res.HCL, "# sensitive")

		back := ApplyHCLOverride(ApplyHCLOverrideRequest{
			NodeAddr: "worker.shard", Kind: "worker", ShortName: "shard",
			OriginalHCL: res.HCL, Override: res.HCL, Mode: OverrideModeReplace,
			EvalCtx: ctx, Self: item.Value,
		})
		require.Empty(t, back.Diagnostics, "%#v", back.Diagnostics)
		require.NotNil(t, back.Worker)
		require.NotNil(t, back.Worker.QC)
		require.NotNil(t, back.Worker.QC.ReviseTriage)
		require.Equal(t, secret, back.Worker.QC.ReviseTriage.Guidance)
		require.True(t, back.Worker.QC.ReviseTriage.GuidanceSensitive)
	})
}

func TestDivergeReviseTriageGuidanceOmittedAndSet(t *testing.T) {
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})
	withoutGuidance := &workerspec.QCReviseTriageSpec{
		ModelProvider: divergeProviderObject("openai"), ModelProviderSet: true,
		Timeout: "60s", MaxOutputTokens: 2048,
	}
	withGuidance := withoutGuidance.Clone()
	withGuidance.Guidance = "focus on production runtime code"

	for name, tc := range map[string]struct {
		spec     *workerspec.QCReviseTriageSpec
		wantSelf string
		wantHCL  string
	}{
		"omitted": {spec: withoutGuidance, wantSelf: "", wantHCL: ""},
		"set":     {spec: withGuidance, wantSelf: withGuidance.Guidance, wantHCL: `guidance = "focus on production runtime code"`},
	} {
		t.Run(name, func(t *testing.T) {
			self := qcSelfValue(&workerspec.QCConfig{Criteria: criteria, ReviseTriage: tc.spec})
			require.Equal(t, tc.wantSelf, self.GetAttr("revise_triage").GetAttr("guidance").AsString())

			var body strings.Builder
			writeShardReviseTriage(&body, tc.spec)
			if tc.wantHCL == "" {
				require.NotContains(t, body.String(), "guidance")
			} else {
				require.Contains(t, body.String(), tc.wantHCL)
			}
		})
	}
}
