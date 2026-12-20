package spec

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/lonegunmanb/golden"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func reviseTriageProviderVariables() map[string]cty.Value {
	provider := func(name string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("model_provider." + name),
			"kind":    cty.StringVal("model_provider"),
			"name":    cty.StringVal(name),
		})
	}
	return map[string]cty.Value{
		"model_provider": cty.ObjectVal(map[string]cty.Value{
			"openai": provider("openai"),
			"fast":   provider("fast"),
		}),
	}
}

func TestQCReviseTriageDecodeDefaultsAndExplicit(t *testing.T) {
	w, err := decodeQCWorker(t, `    criteria = { correctness = "ok" }
    revise_triage {}`, reviseTriageProviderVariables())
	require.NoError(t, err)
	rt := w.planned.QC.ReviseTriage
	require.NotNil(t, rt)
	require.Equal(t, "60s", rt.Timeout)
	dur, err := rt.TimeoutDuration()
	require.NoError(t, err)
	require.Equal(t, 60*time.Second, dur)
	require.Equal(t, DefaultReviseTriageMaxOutputTokens, rt.MaxOutputTokens)
	require.False(t, rt.ModelProviderSet)

	w, err = decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    revise_triage {
      model_provider   = model_provider.fast
      model            = "fast-model"
      reasoning_effort = "low"
      timeout          = "45s"
      max_output_tokens = 1024
    }
  }
}`, reviseTriageProviderVariables())
	require.NoError(t, err)
	rt = w.planned.QC.ReviseTriage
	require.NotNil(t, rt)
	require.True(t, rt.ModelProviderSet)
	require.Equal(t, "model_provider.fast", BlockAddress(rt.ModelProvider))
	require.Equal(t, "fast-model", rt.Model)
	require.Equal(t, "low", rt.ReasoningEffort)
	dur, err = rt.TimeoutDuration()
	require.NoError(t, err)
	require.Equal(t, 45*time.Second, dur)
	require.Equal(t, 1024, rt.MaxOutputTokens)
}

func TestQCReviseTriageRejectsInvalidBoundsAndSchema(t *testing.T) {
	cases := map[string]string{
		"timeout too small":  `revise_triage { timeout = "4s" }`,
		"timeout too large":  `revise_triage { timeout = "6m" }`,
		"timeout invalid":    `revise_triage { timeout = "soon" }`,
		"tokens too small":   `revise_triage { max_output_tokens = 255 }`,
		"tokens too large":   `revise_triage { max_output_tokens = 16385 }`,
		"fractional tokens":  `revise_triage { max_output_tokens = 300.5 }`,
		"unknown attr":       `revise_triage { bogus = true }`,
		"bad provider kind":  `revise_triage { model_provider = harness.local }`,
		"duplicate block":    "revise_triage {}\n    revise_triage {}",
		"non-string timeout": `revise_triage { timeout = 60 }`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := decodeQCWorker(t, "    criteria = { correctness = \"ok\" }\n    "+body, reviseTriageProviderVariables())
			require.Error(t, err)
		})
	}
}

func TestQCReviseTriageRejectsEnabledAttribute(t *testing.T) {
	for name, body := range map[string]string{
		"enabled true":  `revise_triage { enabled = true }`,
		"enabled false": `revise_triage { enabled = false }`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeQCWorker(t, "    criteria = { correctness = \"ok\" }\n    "+body, reviseTriageProviderVariables())
			require.Error(t, err)
			require.ErrorContains(t, err, `unsupported argument "enabled"`)
		})
	}
}

func TestQCReviseTriageDynamicBlockExpansion(t *testing.T) {
	t.Run("zero elements disables triage", func(t *testing.T) {
		w, err := decodeQCWorker(t, `    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = []
      content {}
    }`, reviseTriageProviderVariables())
		require.NoError(t, err)
		require.Nil(t, w.planned.QC.ReviseTriage)
		require.NoError(t, w.validatePlannedReviseTriage())
		settings, err := EffectiveReviseTriageSettings(w.planned)
		require.NoError(t, err)
		require.False(t, settings.Enabled)
		require.False(t, settings.Configured)
	})

	t.Run("one element enables triage", func(t *testing.T) {
		w, err := decodeQCWorker(t, `    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = [1]
      content {
        model_provider = model_provider.fast
        timeout        = "30s"
      }
    }`, reviseTriageProviderVariables())
		require.NoError(t, err)
		require.NotNil(t, w.planned.QC.ReviseTriage)
		require.Equal(t, "model_provider.fast", BlockAddress(w.planned.QC.ReviseTriage.ModelProvider))
		require.Equal(t, "30s", w.planned.QC.ReviseTriage.Timeout)
		require.NoError(t, w.validatePlannedReviseTriage())
		settings, err := EffectiveReviseTriageSettings(w.planned)
		require.NoError(t, err)
		require.True(t, settings.Enabled)
		require.True(t, settings.Configured)
	})

	t.Run("multiple elements rejected", func(t *testing.T) {
		_, err := decodeQCWorker(t, `    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = [1, 2]
      content {}
    }`, reviseTriageProviderVariables())
		require.Error(t, err)
		require.ErrorContains(t, err, "qc supports at most one revise_triage block")
	})
}

func TestQCReviseTriageEffectiveSettingsInheritanceAndValidation(t *testing.T) {
	t.Run("inherits worker provider and model", func(t *testing.T) {
		w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  reasoning_effort = "medium"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    revise_triage {}
  }
}`, reviseTriageProviderVariables())
		require.NoError(t, err)
		require.NoError(t, w.validatePlannedReviseTriage())
		settings, err := EffectiveReviseTriageSettings(w.planned)
		require.NoError(t, err)
		require.True(t, settings.Configured)
		require.True(t, settings.Enabled)
		require.Equal(t, "model_provider.openai", settings.ModelProvider)
		require.Equal(t, "gpt-5", settings.Model)
		require.Equal(t, "medium", settings.ReasoningEffort)
		require.Equal(t, 60*time.Second, settings.Timeout)
		require.Equal(t, DefaultReviseTriageMaxOutputTokens, settings.MaxOutputTokens)
	})

	t.Run("inherits qc provider before worker", func(t *testing.T) {
		w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    model_provider = model_provider.fast
    model = "qc-model"
    revise_triage {
      model = "triage-model"
    }
  }
}`, reviseTriageProviderVariables())
		require.NoError(t, err)
		require.NoError(t, w.validatePlannedReviseTriage())
		settings, err := EffectiveReviseTriageSettings(w.planned)
		require.NoError(t, err)
		require.Equal(t, "model_provider.fast", settings.ModelProvider)
		require.Equal(t, "triage-model", settings.Model)
	})

	t.Run("qc explicit null provider fails when enabled", func(t *testing.T) {
		w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    model_provider = null
    revise_triage {}
  }
}`, reviseTriageProviderVariables())
		require.NoError(t, err)
		err = w.validatePlannedReviseTriage()
		require.Error(t, err)
		require.ErrorContains(t, err, "model_provider")
	})

	t.Run("qc explicit null provider allowed when disabled", func(t *testing.T) {
		w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    model_provider = null
  }
}`, reviseTriageProviderVariables())
		require.NoError(t, err)
		require.Nil(t, w.planned.QC.ReviseTriage)
		require.NoError(t, w.validatePlannedReviseTriage())
		settings, err := EffectiveReviseTriageSettings(w.planned)
		require.NoError(t, err)
		require.False(t, settings.Enabled)
		require.False(t, settings.Configured)
		require.Empty(t, settings.ModelProvider)
		require.True(t, settings.ModelProviderScoped)
	})

	t.Run("explicit null provider fails when enabled", func(t *testing.T) {
		w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    model_provider = null
    revise_triage { model_provider = model_provider.fast }
  }
}`, reviseTriageProviderVariables())
		require.NoError(t, err)
		require.NoError(t, w.validatePlannedReviseTriage())
		settings, err := EffectiveReviseTriageSettings(w.planned)
		require.NoError(t, err)
		require.Equal(t, "model_provider.fast", settings.ModelProvider)
		require.True(t, settings.ModelProviderScoped)
	})

	t.Run("revise triage explicit null provider fails with worker provider", func(t *testing.T) {
		w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    revise_triage { model_provider = null }
  }
}`, reviseTriageProviderVariables())
		require.NoError(t, err)
		err = w.validatePlannedReviseTriage()
		require.Error(t, err)
		require.ErrorContains(t, err, "model_provider")
	})

	t.Run("does not inherit arbitrator expert provider", func(t *testing.T) {
		vars := testArbitratorVariables(2, "claude", "claude-opus", "codex", "gpt-5-codex")
		w, err := decodeQCWorker(t, `    criteria = { correctness = "ok" }
    arbitrator = arbitrator.duo_review.default
    revise_triage {}`, vars)
		require.NoError(t, err)
		err = w.validatePlannedReviseTriage()
		require.Error(t, err)
		require.ErrorContains(t, err, "model_provider")
	})
}

func TestDeferredQCReviseTriageUnknownProvider(t *testing.T) {
	withBlock, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = module.front.out
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    revise_triage {
      model_provider = module.front.out
      timeout = "30s"
    }
  }
}`, deferredArbitratorVariables())
	require.NoError(t, err)
	expr := withBlock.WorkerConfig().DeferredExpression
	require.Contains(t, expr, "revise_triage = {")
	require.Contains(t, expr, "model_provider = module.front.out")
	require.Contains(t, expr, `timeout = "30s"`)
	require.Contains(t, expr, "max_output_tokens = 2048")
	require.NotContains(t, expr, "enabled")
	require.NoError(t, withBlock.validatePlannedReviseTriage())

	withoutBlock, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = module.front.out
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
  }
}`, deferredArbitratorVariables())
	require.NoError(t, err)
	require.NotContains(t, withoutBlock.WorkerConfig().DeferredExpression, "revise_triage")
}

func TestDeferredQCReviseTriageDynamicBlock(t *testing.T) {
	t.Run("zero elements omits revise_triage from deferred expression", func(t *testing.T) {
		w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = module.front.out
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = []
      content {}
    }
  }
}`, deferredArbitratorVariables())
		require.NoError(t, err)
		require.NotContains(t, w.WorkerConfig().DeferredExpression, "revise_triage")
		require.NoError(t, w.validatePlannedReviseTriage())
	})

	t.Run("one element writes revise_triage without enabled", func(t *testing.T) {
		w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = module.front.out
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = [1]
      content {
        model_provider = module.front.out
        timeout        = "30s"
      }
    }
  }
}`, deferredArbitratorVariables())
		require.NoError(t, err)
		expr := w.WorkerConfig().DeferredExpression
		require.Contains(t, expr, "revise_triage = {")
		require.Contains(t, expr, `timeout = "30s"`)
		require.NotContains(t, expr, "enabled")
		require.NoError(t, w.validatePlannedReviseTriage())
	})

	t.Run("multiple elements rejected", func(t *testing.T) {
		_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = module.front.out
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    dynamic "revise_triage" {
      for_each = [1, 2]
      content {}
    }
  }
}`, deferredArbitratorVariables())
		require.Error(t, err)
		require.ErrorContains(t, err, "qc supports at most one revise_triage block")
	})
}

func TestQCReviseTriageJSONAndCloneRoundTrip(t *testing.T) {
	spec := &QCReviseTriageSpec{
		ModelProvider:    cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("model_provider.fast"), "kind": cty.StringVal("model_provider"), "name": cty.StringVal("fast")}),
		ModelProviderSet: true,
		Model:            "fast-model",
		ReasoningEffort:  "high",
		Timeout:          "45s",
		MaxOutputTokens:  1024,
	}
	qc := &QCConfig{Criteria: cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")}), ReviseTriage: spec}
	data, err := json.Marshal(qc)
	require.NoError(t, err)
	var decoded QCConfig
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.NotNil(t, decoded.ReviseTriage)
	require.Equal(t, spec.ModelProviderSet, decoded.ReviseTriage.ModelProviderSet)
	require.Equal(t, "model_provider.fast", BlockAddress(decoded.ReviseTriage.ModelProvider))
	require.Equal(t, spec.Model, decoded.ReviseTriage.Model)
	require.Equal(t, spec.Timeout, decoded.ReviseTriage.Timeout)
	require.Equal(t, spec.MaxOutputTokens, decoded.ReviseTriage.MaxOutputTokens)

	clone := qc.Clone()
	require.NotNil(t, clone.ReviseTriage)
	require.NotSame(t, qc.ReviseTriage, clone.ReviseTriage)
	clone.ReviseTriage.Model = "changed"
	require.Equal(t, "fast-model", qc.ReviseTriage.Model)

	legacyData, err := json.Marshal(&QCConfig{Criteria: qc.Criteria})
	require.NoError(t, err)
	var legacy QCConfig
	require.NoError(t, json.Unmarshal(legacyData, &legacy))
	require.Nil(t, legacy.ReviseTriage)
}

func TestIssue136_QCReviseTriageMaxConsecutivePedanticRounds(t *testing.T) {
	t.Run("omitted defaults to 2", func(t *testing.T) {
		w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    revise_triage {}
  }
}`, reviseTriageProviderVariables())
		require.NoError(t, err)
		require.NoError(t, w.validatePlannedReviseTriage())
		rt := w.planned.QC.ReviseTriage
		require.NotNil(t, rt)
		require.Equal(t, DefaultMaxConsecutivePedanticRounds, rt.EffectiveMaxConsecutivePedanticRounds())
		require.Equal(t, 2, rt.EffectiveMaxConsecutivePedanticRounds())
		require.False(t, rt.MaxConsecutivePedanticRoundsSet)
		settings, err := EffectiveReviseTriageSettings(w.planned)
		require.NoError(t, err)
		require.Equal(t, 2, settings.MaxConsecutivePedanticRounds)
	})

	t.Run("explicit zero disables", func(t *testing.T) {
		w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    revise_triage { max_consecutive_pedantic_rounds = 0 }
  }
}`, reviseTriageProviderVariables())
		require.NoError(t, err)
		require.NoError(t, w.validatePlannedReviseTriage())
		rt := w.planned.QC.ReviseTriage
		require.NotNil(t, rt)
		require.True(t, rt.MaxConsecutivePedanticRoundsSet)
		require.Equal(t, 0, rt.MaxConsecutivePedanticRounds)
		require.Equal(t, 0, rt.EffectiveMaxConsecutivePedanticRounds())
		settings, err := EffectiveReviseTriageSettings(w.planned)
		require.NoError(t, err)
		require.Equal(t, 0, settings.MaxConsecutivePedanticRounds)
	})

	t.Run("custom threshold", func(t *testing.T) {
		w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = source.repo
  sandbox       = sandbox.go_env
  harness       = harness.local
  model_provider = model_provider.openai
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    revise_triage { max_consecutive_pedantic_rounds = 3 }
  }
}`, reviseTriageProviderVariables())
		require.NoError(t, err)
		require.NoError(t, w.validatePlannedReviseTriage())
		rt := w.planned.QC.ReviseTriage
		require.NotNil(t, rt)
		require.True(t, rt.MaxConsecutivePedanticRoundsSet)
		require.Equal(t, 3, rt.MaxConsecutivePedanticRounds)
		require.Equal(t, 3, rt.EffectiveMaxConsecutivePedanticRounds())
	})

	t.Run("negative rejected", func(t *testing.T) {
		_, err := decodeQCWorker(t, `    criteria = { correctness = "ok" }
    revise_triage { max_consecutive_pedantic_rounds = -1 }`, reviseTriageProviderVariables())
		require.Error(t, err)
		require.ErrorContains(t, err, "max_consecutive_pedantic_rounds")
	})

	t.Run("known negative rejected despite deferred sibling", func(t *testing.T) {
		_, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = module.front.out
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    revise_triage {
      guidance                        = module.front.out
      max_consecutive_pedantic_rounds = -1
    }
  }
}`, deferredArbitratorVariables())
		require.Error(t, err)
		require.ErrorContains(t, err, "max_consecutive_pedantic_rounds")
		require.ErrorContains(t, err, "non-negative")
	})

	t.Run("unknown threshold remains deferred", func(t *testing.T) {
		w, err := decodeWorkerHCL(t, `worker "w" {
  upstream      = module.front.out
  sandbox       = sandbox.go_env
  harness       = harness.local
  model         = "gpt-5"
  system_prompt = "sys"
  qc {
    criteria = { correctness = "ok" }
    revise_triage {
      max_consecutive_pedantic_rounds = module.front.out
    }
  }
}`, deferredArbitratorVariables())
		require.NoError(t, err)
		require.Contains(t, w.WorkerConfig().DeferredExpression, "max_consecutive_pedantic_rounds")
		require.NoError(t, w.validatePlannedReviseTriage())
	})

	t.Run("fractional rejected", func(t *testing.T) {
		_, err := decodeQCWorker(t, `    criteria = { correctness = "ok" }
    revise_triage { max_consecutive_pedantic_rounds = 1.5 }`, reviseTriageProviderVariables())
		require.Error(t, err)
	})

	t.Run("json preserves explicit zero and legacy defaults to 2", func(t *testing.T) {
		spec := &QCReviseTriageSpec{
			ModelProvider: cty.ObjectVal(map[string]cty.Value{
				"address": cty.StringVal("model_provider.fast"),
				"kind":    cty.StringVal("model_provider"),
				"name":    cty.StringVal("fast"),
			}),
			ModelProviderSet:                true,
			Model:                           "fast-model",
			ReasoningEffort:                 "high",
			Timeout:                         "45s",
			MaxOutputTokens:                 1024,
			MaxConsecutivePedanticRounds:    0,
			MaxConsecutivePedanticRoundsSet: true,
		}
		data, err := json.Marshal(spec)
		require.NoError(t, err)
		var decoded QCReviseTriageSpec
		require.NoError(t, json.Unmarshal(data, &decoded))
		require.True(t, decoded.MaxConsecutivePedanticRoundsSet)
		require.Equal(t, 0, decoded.EffectiveMaxConsecutivePedanticRounds())

		var legacy QCReviseTriageSpec
		require.NoError(t, json.Unmarshal([]byte(`{"Model":"m","Timeout":"60s","MaxOutputTokens":2048}`), &legacy))
		require.False(t, legacy.MaxConsecutivePedanticRoundsSet)
		require.Equal(t, DefaultMaxConsecutivePedanticRounds, legacy.EffectiveMaxConsecutivePedanticRounds())
	})
}

func TestDynamicWorkerQCReviseTriageRoundTrip(t *testing.T) {
	d, err := decodeDynamicWorkerHCL(t, `
dynamic_worker "verify" {
  workers = [{
    name          = "one"
    upstream      = source.repo
    sandbox       = sandbox.go_env
    harness       = harness.local
    model_provider = model_provider.fast
    model         = "gpt-5"
    system_prompt = "sys"
    qc = {
      criteria = { ok = "yes" }
      revise_triage = {
        model_provider   = model_provider.fast
        model            = "fast-model"
        reasoning_effort = "low"
        timeout          = "30s"
        max_output_tokens = 1024
      }
    }
  }]
}
`, reviseTriageProviderVariables())
	require.NoError(t, err)
	cfg := d.DynamicWorkerConfig()
	require.Len(t, cfg.Items, 1)
	rt := cfg.Items[0].Config.QC.ReviseTriage
	require.NotNil(t, rt)
	require.Equal(t, "model_provider.fast", BlockAddress(rt.ModelProvider))
	require.Equal(t, "fast-model", rt.Model)
	dur, err := rt.TimeoutDuration()
	require.NoError(t, err)
	require.Equal(t, 30*time.Second, dur)
	require.Equal(t, 1024, rt.MaxOutputTokens)
	require.NotNil(t, d.planned.Items[0].block)
	require.NoError(t, d.planned.Items[0].block.validatePlannedReviseTriage())
}

func TestDynamicWorkerReviseTriagePlanRejectsNullProvider(t *testing.T) {
	d, err := decodeDynamicWorkerHCL(t, `
dynamic_worker "verify" {
  workers = [{
    name           = "one"
    upstream       = source.repo
    sandbox        = sandbox.go_env
    harness        = harness.local
    model_provider = model_provider.fast
    model          = "gpt-5"
    system_prompt  = "sys"
    qc = {
      criteria       = { ok = "yes" }
      model_provider = null
      revise_triage  = {}
    }
  }]
}
`, reviseTriageProviderVariables())
	require.NoError(t, err)
	require.NotNil(t, d.planned.Items[0].block)
	err = d.planned.Items[0].block.validatePlannedReviseTriage()
	require.Error(t, err)
	require.ErrorContains(t, err, "model_provider")
}

func TestSerializedWorkerQCReviseTriageRoundTrip(t *testing.T) {
	src := fmt.Sprintf(`
serialized_worker "implement" {
  upstream = source.repo
  workers = [
    %s,
  ]
}
`, serializedWorkerElement("one", `model_provider = model_provider.fast
    qc = {
      criteria = { ok = "yes" }
      revise_triage = {
        model_provider = model_provider.fast
        model          = "fast-model"
      }
    }`))
	d, err := decodeSerializedWorkerHCL(t, src, reviseTriageProviderVariables())
	require.NoError(t, err)
	cfg := d.SerializedWorkerConfig()
	require.Len(t, cfg.Items, 1)
	rt := cfg.Items[0].Config.QC.ReviseTriage
	require.NotNil(t, rt)
	require.Equal(t, "model_provider.fast", BlockAddress(rt.ModelProvider))
	require.Equal(t, "fast-model", rt.Model)
	require.NotNil(t, d.planned.Items[0].block)
	require.NoError(t, d.planned.Items[0].block.validatePlannedReviseTriage())
}

func TestQCReviseTriageGuidanceSchemaSettingsAndLegacyCompat(t *testing.T) {
	omitted, err := decodeQCWorker(t, `    criteria = { correctness = "ok" }
    revise_triage {}`, reviseTriageProviderVariables())
	require.NoError(t, err)
	require.NotNil(t, omitted.planned.QC.ReviseTriage)
	require.Empty(t, omitted.planned.QC.ReviseTriage.Guidance)

	explicit, err := decodeQCWorker(t, `    criteria = { correctness = "ok" }
    revise_triage {
      guidance = "focus on production runtime code"
    }`, reviseTriageProviderVariables())
	require.NoError(t, err)
	require.Equal(t, "focus on production runtime code", explicit.planned.QC.ReviseTriage.Guidance)

	_, err = decodeQCWorker(t, `    criteria = { correctness = "ok" }
    revise_triage {
      guidance = 42
    }`, reviseTriageProviderVariables())
	require.Error(t, err)

	spec := DefaultQCReviseTriageSpec()
	spec.Guidance = "  runtime only  "
	cfg := Config{
		ModelProvider: reviseTriageProviderVariables()["model_provider"].GetAttr("fast"),
		QC:            &QCConfig{Criteria: cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")}), ReviseTriage: spec},
	}
	settings, err := EffectiveReviseTriageSettings(cfg)
	require.NoError(t, err)
	require.Equal(t, "runtime only", settings.Guidance)

	data, err := json.Marshal(spec)
	require.NoError(t, err)
	var roundTripped QCReviseTriageSpec
	require.NoError(t, json.Unmarshal(data, &roundTripped))
	require.Equal(t, "  runtime only  ", roundTripped.Guidance)

	var legacy QCReviseTriageSpec
	require.NoError(t, json.Unmarshal([]byte(`{"Model":"legacy-model","Timeout":"45s","MaxOutputTokens":1024}`), &legacy))
	require.Equal(t, "legacy-model", legacy.Model)
	require.Empty(t, legacy.Guidance)
	require.False(t, legacy.GuidanceSensitive)
}

func TestQCReviseTriageGuidanceSensitivityDecodedFromMarkedValue(t *testing.T) {
	const secret = "SYNTH_GUIDANCE_SECRET"
	variables := reviseTriageProviderVariables()
	variables["triage_policy"] = cty.StringVal(secret).Mark(golden.SensitiveMark)
	sensitive, err := decodeQCWorker(t, `    criteria = { correctness = "ok" }
    revise_triage {
      guidance = triage_policy
    }`, variables)
	require.NoError(t, err)
	rt := sensitive.planned.QC.ReviseTriage
	require.NotNil(t, rt)
	require.Equal(t, secret, rt.Guidance)
	require.True(t, rt.GuidanceSensitive)

	plainVars := reviseTriageProviderVariables()
	plainVars["triage_policy"] = cty.StringVal(secret)
	plain, err := decodeQCWorker(t, `    criteria = { correctness = "ok" }
    revise_triage {
      guidance = triage_policy
    }`, plainVars)
	require.NoError(t, err)
	require.Equal(t, secret, plain.planned.QC.ReviseTriage.Guidance)
	require.False(t, plain.planned.QC.ReviseTriage.GuidanceSensitive)

	omitted, err := decodeQCWorker(t, `    criteria = { correctness = "ok" }
    revise_triage {}`, reviseTriageProviderVariables())
	require.NoError(t, err)
	require.False(t, omitted.planned.QC.ReviseTriage.GuidanceSensitive)

	dynVars := reviseTriageProviderVariables()
	dynVars["triage_policy"] = cty.StringVal(secret).Mark(golden.SensitiveMark)
	dynamic, err := decodeDynamicWorkerHCL(t, `
dynamic_worker "verify" {
  workers = [{
    name           = "sensitive"
    upstream       = source.repo
    sandbox        = sandbox.go_env
    harness        = harness.local
    model_provider = model_provider.fast
    model          = "gpt-5"
    system_prompt  = "sys"
    qc = {
      criteria = { ok = "yes" }
      revise_triage = {
        model_provider = model_provider.fast
        guidance       = triage_policy
      }
    }
  }]
}
`, dynVars)
	require.NoError(t, err)
	dynCfg := dynamic.DynamicWorkerConfig()
	require.Len(t, dynCfg.Items, 1)
	dynRT := dynCfg.Items[0].Config.QC.ReviseTriage
	require.NotNil(t, dynRT)
	require.Equal(t, secret, dynRT.Guidance)
	require.True(t, dynRT.GuidanceSensitive)
}
