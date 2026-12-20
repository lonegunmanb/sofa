package applyeval

import (
	"testing"

	"github.com/lonegunmanb/golden"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func applyevalProviderRef(name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("model_provider." + name),
		"kind":    cty.StringVal("model_provider"),
		"name":    cty.StringVal(name),
	})
}

func TestDecodeQCFromPlanValReviseTriage(t *testing.T) {
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})
	base := map[string]cty.Value{"criteria": criteria}

	absent, err := decodeQCFromPlanValMode(cty.ObjectVal(base), nil, "worker.w", false)
	require.NoError(t, err)
	require.Nil(t, absent.ReviseTriage)

	withNull := map[string]cty.Value{
		"criteria":      criteria,
		"revise_triage": cty.NullVal(cty.EmptyObject),
	}
	nullQC, err := decodeQCFromPlanValMode(cty.ObjectVal(withNull), nil, "worker.w", false)
	require.NoError(t, err)
	require.Nil(t, nullQC.ReviseTriage)

	withRT := map[string]cty.Value{
		"criteria": criteria,
		"revise_triage": cty.ObjectVal(map[string]cty.Value{
			"model_provider":     applyevalProviderRef("fast"),
			"model_provider_set": cty.BoolVal(true),
			"model":              cty.StringVal("fast-model"),
			"reasoning_effort":   cty.StringVal("low"),
			"timeout":            cty.StringVal("45s"),
			"max_output_tokens":  cty.NumberIntVal(1024),
		}),
	}
	decoded, err := decodeQCFromPlanValMode(cty.ObjectVal(withRT), nil, "worker.w", false)
	require.NoError(t, err)
	require.NotNil(t, decoded.ReviseTriage)
	require.True(t, decoded.ReviseTriage.ModelProviderSet)
	require.Equal(t, "model_provider.fast", workerspec.BlockAddress(decoded.ReviseTriage.ModelProvider))
	require.Equal(t, "fast-model", decoded.ReviseTriage.Model)
	require.Equal(t, "low", decoded.ReviseTriage.ReasoningEffort)
	require.Equal(t, "45s", decoded.ReviseTriage.Timeout)
	require.Equal(t, 1024, decoded.ReviseTriage.MaxOutputTokens)
}

func TestIssue136_DecodeQCFromPlanValReviseTriageMaxConsecutivePedanticRounds(t *testing.T) {
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})
	object := func(attrs map[string]cty.Value) cty.Value {
		rt := map[string]cty.Value{
			"model_provider":     applyevalProviderRef("fast"),
			"model_provider_set": cty.BoolVal(true),
			"model":              cty.StringVal("fast-model"),
			"reasoning_effort":   cty.StringVal("low"),
			"timeout":            cty.StringVal("45s"),
			"max_output_tokens":  cty.NumberIntVal(1024),
		}
		for k, v := range attrs {
			rt[k] = v
		}
		return cty.ObjectVal(map[string]cty.Value{
			"criteria":      criteria,
			"revise_triage": cty.ObjectVal(rt),
		})
	}

	t.Run("legacy missing key defaults effective to 2", func(t *testing.T) {
		decoded, err := decodeQCFromPlanValMode(object(nil), nil, "worker.w", false)
		require.NoError(t, err)
		require.NotNil(t, decoded.ReviseTriage)
		require.False(t, decoded.ReviseTriage.MaxConsecutivePedanticRoundsSet)
		require.Equal(t, 2, decoded.ReviseTriage.EffectiveMaxConsecutivePedanticRounds())
	})

	t.Run("explicit zero preserved", func(t *testing.T) {
		decoded, err := decodeQCFromPlanValMode(object(map[string]cty.Value{
			"max_consecutive_pedantic_rounds": cty.NumberIntVal(0),
		}), nil, "worker.w", false)
		require.NoError(t, err)
		require.NotNil(t, decoded.ReviseTriage)
		require.True(t, decoded.ReviseTriage.MaxConsecutivePedanticRoundsSet)
		require.Equal(t, 0, decoded.ReviseTriage.MaxConsecutivePedanticRounds)
		require.Equal(t, 0, decoded.ReviseTriage.EffectiveMaxConsecutivePedanticRounds())
	})

	t.Run("custom threshold preserved", func(t *testing.T) {
		decoded, err := decodeQCFromPlanValMode(object(map[string]cty.Value{
			"max_consecutive_pedantic_rounds": cty.NumberIntVal(3),
		}), nil, "worker.w", false)
		require.NoError(t, err)
		require.NotNil(t, decoded.ReviseTriage)
		require.True(t, decoded.ReviseTriage.MaxConsecutivePedanticRoundsSet)
		require.Equal(t, 3, decoded.ReviseTriage.EffectiveMaxConsecutivePedanticRounds())
	})

	t.Run("negative value rejected", func(t *testing.T) {
		decoded, err := decodeQCFromPlanValMode(object(map[string]cty.Value{
			"max_consecutive_pedantic_rounds": cty.NumberIntVal(-1),
		}), nil, "worker.w", false)
		if err == nil {
			cfg := workerspec.Config{
				ModelProvider: applyevalProviderRef("openai"),
				QC:            decoded,
			}
			err = validateWorkerQC(&cfg, "worker.w")
		}
		require.Error(t, err)
	})

	t.Run("fractional value rejected", func(t *testing.T) {
		_, err := decodeQCFromPlanValMode(object(map[string]cty.Value{
			"max_consecutive_pedantic_rounds": cty.NumberFloatVal(1.5),
		}), nil, "worker.w", false)
		require.Error(t, err)
	})
}

func TestValidateWorkerQCReviseTriageMatrix(t *testing.T) {
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})
	baseWorker := func(qc *workerspec.QCConfig) workerspec.Config {
		return workerspec.Config{ModelProvider: applyevalProviderRef("openai"), QC: qc}
	}
	t.Run("inherits worker provider", func(t *testing.T) {
		cfg := baseWorker(&workerspec.QCConfig{
			Criteria:     criteria,
			ReviseTriage: &workerspec.QCReviseTriageSpec{Timeout: "60s", MaxOutputTokens: 2048},
		})
		require.NoError(t, validateWorkerQC(&cfg, "worker.w"))
	})
	t.Run("qc explicit null rejects enabled triage", func(t *testing.T) {
		cfg := baseWorker(&workerspec.QCConfig{
			Criteria:         criteria,
			ModelProvider:    cty.NullVal(cty.EmptyObject),
			ModelProviderSet: true,
			ReviseTriage:     &workerspec.QCReviseTriageSpec{Timeout: "60s", MaxOutputTokens: 2048},
		})
		err := validateWorkerQC(&cfg, "worker.w")
		require.Error(t, err)
		require.ErrorContains(t, err, "model_provider")
	})
	t.Run("absent block bypasses provider check", func(t *testing.T) {
		cfg := baseWorker(&workerspec.QCConfig{
			Criteria:         criteria,
			ModelProvider:    cty.NullVal(cty.EmptyObject),
			ModelProviderSet: true,
		})
		require.NoError(t, validateWorkerQC(&cfg, "worker.w"))
	})
	t.Run("own provider wins over qc null", func(t *testing.T) {
		cfg := baseWorker(&workerspec.QCConfig{
			Criteria:         criteria,
			ModelProvider:    cty.NullVal(cty.EmptyObject),
			ModelProviderSet: true,
			ReviseTriage: &workerspec.QCReviseTriageSpec{
				ModelProvider: applyevalProviderRef("fast"), ModelProviderSet: true,
				Timeout: "60s", MaxOutputTokens: 2048,
			},
		})
		require.NoError(t, validateWorkerQC(&cfg, "worker.w"))
	})
	t.Run("bounds rejected", func(t *testing.T) {
		for name, rt := range map[string]*workerspec.QCReviseTriageSpec{
			"timeout": {Timeout: "4s", MaxOutputTokens: 2048},
			"tokens":  {Timeout: "60s", MaxOutputTokens: 255},
		} {
			cfg := baseWorker(&workerspec.QCConfig{Criteria: criteria, ReviseTriage: rt})
			err := validateWorkerQC(&cfg, "worker.w")
			require.Error(t, err, name)
		}
	})
}

func TestDecodeQCFromPlanValReviseTriageGuidanceRoundTrip(t *testing.T) {
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})
	object := func(guidance *string, badGuidance bool) cty.Value {
		attrs := map[string]cty.Value{
			"model_provider":     applyevalProviderRef("fast"),
			"model_provider_set": cty.BoolVal(true),
			"model":              cty.StringVal("fast-model"),
			"reasoning_effort":   cty.StringVal("low"),
			"timeout":            cty.StringVal("45s"),
			"max_output_tokens":  cty.NumberIntVal(1024),
		}
		if guidance != nil {
			attrs["guidance"] = cty.StringVal(*guidance)
		}
		if badGuidance {
			attrs["guidance"] = cty.NumberIntVal(7)
		}
		return cty.ObjectVal(map[string]cty.Value{
			"criteria":      criteria,
			"revise_triage": cty.ObjectVal(attrs),
		})
	}

	set := "focus on production runtime code"
	decoded, err := decodeQCFromPlanValMode(object(&set, false), nil, "worker.w", false)
	require.NoError(t, err)
	require.NotNil(t, decoded.ReviseTriage)
	require.Equal(t, set, decoded.ReviseTriage.Guidance)

	legacy, err := decodeQCFromPlanValMode(object(nil, false), nil, "worker.w", false)
	require.NoError(t, err)
	require.NotNil(t, legacy.ReviseTriage)
	require.Empty(t, legacy.ReviseTriage.Guidance)

	_, err = decodeQCFromPlanValMode(object(nil, true), nil, "worker.w", false)
	require.Error(t, err)
	require.ErrorContains(t, err, "guidance must be a string")
}

func TestDecodeQCFromPlanValReviseTriageGuidanceSensitivity(t *testing.T) {
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})
	object := func(guidance cty.Value) cty.Value {
		rtAttrs := map[string]cty.Value{
			"model_provider":     applyevalProviderRef("fast"),
			"model_provider_set": cty.BoolVal(true),
			"model":              cty.StringVal("fast-model"),
			"reasoning_effort":   cty.StringVal("low"),
			"timeout":            cty.StringVal("45s"),
			"max_output_tokens":  cty.NumberIntVal(1024),
		}
		if guidance != cty.NilVal {
			rtAttrs["guidance"] = guidance
		}
		return cty.ObjectVal(map[string]cty.Value{
			"criteria":      criteria,
			"revise_triage": cty.ObjectVal(rtAttrs),
		})
	}

	const secret = "SYNTH_GUIDANCE_SECRET"
	marked, err := decodeQCFromPlanValMode(object(cty.StringVal(secret).Mark(golden.SensitiveMark)), nil, "worker.w", false)
	require.NoError(t, err)
	require.NotNil(t, marked.ReviseTriage)
	require.Equal(t, secret, marked.ReviseTriage.Guidance)
	require.True(t, marked.ReviseTriage.GuidanceSensitive)

	plain, err := decodeQCFromPlanValMode(object(cty.StringVal(secret)), nil, "worker.w", false)
	require.NoError(t, err)
	require.Equal(t, secret, plain.ReviseTriage.Guidance)
	require.False(t, plain.ReviseTriage.GuidanceSensitive)

	legacy, err := decodeQCFromPlanValMode(object(cty.NilVal), nil, "worker.w", false)
	require.NoError(t, err)
	require.NotNil(t, legacy.ReviseTriage)
	require.Empty(t, legacy.ReviseTriage.Guidance)
	require.False(t, legacy.ReviseTriage.GuidanceSensitive)
}
