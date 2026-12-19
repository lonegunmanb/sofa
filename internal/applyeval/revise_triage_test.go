package applyeval

import (
	"testing"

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

	absent, err := decodeQCFromPlanVal(cty.ObjectVal(base), nil, "worker.w")
	require.NoError(t, err)
	require.Nil(t, absent.ReviseTriage)

	withNull := map[string]cty.Value{
		"criteria":      criteria,
		"revise_triage": cty.NullVal(cty.EmptyObject),
	}
	nullQC, err := decodeQCFromPlanVal(cty.ObjectVal(withNull), nil, "worker.w")
	require.NoError(t, err)
	require.Nil(t, nullQC.ReviseTriage)

	withRT := map[string]cty.Value{
		"criteria": criteria,
		"revise_triage": cty.ObjectVal(map[string]cty.Value{
			"enabled":            cty.BoolVal(true),
			"model_provider":     applyevalProviderRef("fast"),
			"model_provider_set": cty.BoolVal(true),
			"model":              cty.StringVal("fast-model"),
			"reasoning_effort":   cty.StringVal("low"),
			"timeout":            cty.StringVal("45s"),
			"max_output_tokens":  cty.NumberIntVal(1024),
		}),
	}
	decoded, err := decodeQCFromPlanVal(cty.ObjectVal(withRT), nil, "worker.w")
	require.NoError(t, err)
	require.NotNil(t, decoded.ReviseTriage)
	require.True(t, decoded.ReviseTriage.Enabled)
	require.True(t, decoded.ReviseTriage.ModelProviderSet)
	require.Equal(t, "model_provider.fast", workerspec.BlockAddress(decoded.ReviseTriage.ModelProvider))
	require.Equal(t, "fast-model", decoded.ReviseTriage.Model)
	require.Equal(t, "low", decoded.ReviseTriage.ReasoningEffort)
	require.Equal(t, "45s", decoded.ReviseTriage.Timeout)
	require.Equal(t, 1024, decoded.ReviseTriage.MaxOutputTokens)
}

func TestValidateWorkerQCReviseTriageMatrix(t *testing.T) {
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})
	baseWorker := func(qc *workerspec.QCConfig) workerspec.Config {
		return workerspec.Config{ModelProvider: applyevalProviderRef("openai"), QC: qc}
	}
	t.Run("inherits worker provider", func(t *testing.T) {
		cfg := baseWorker(&workerspec.QCConfig{
			Criteria:     criteria,
			ReviseTriage: &workerspec.QCReviseTriageSpec{Enabled: true, Timeout: "60s", MaxOutputTokens: 2048},
		})
		require.NoError(t, validateWorkerQC(&cfg, "worker.w"))
	})
	t.Run("qc explicit null rejects enabled triage", func(t *testing.T) {
		cfg := baseWorker(&workerspec.QCConfig{
			Criteria:         criteria,
			ModelProvider:    cty.NullVal(cty.EmptyObject),
			ModelProviderSet: true,
			ReviseTriage:     &workerspec.QCReviseTriageSpec{Enabled: true, Timeout: "60s", MaxOutputTokens: 2048},
		})
		err := validateWorkerQC(&cfg, "worker.w")
		require.Error(t, err)
		require.ErrorContains(t, err, "model_provider")
	})
	t.Run("disabled bypasses provider check", func(t *testing.T) {
		cfg := baseWorker(&workerspec.QCConfig{
			Criteria:         criteria,
			ModelProvider:    cty.NullVal(cty.EmptyObject),
			ModelProviderSet: true,
			ReviseTriage:     &workerspec.QCReviseTriageSpec{Enabled: false, Timeout: "60s", MaxOutputTokens: 2048},
		})
		require.NoError(t, validateWorkerQC(&cfg, "worker.w"))
	})
	t.Run("own provider wins over qc null", func(t *testing.T) {
		cfg := baseWorker(&workerspec.QCConfig{
			Criteria:         criteria,
			ModelProvider:    cty.NullVal(cty.EmptyObject),
			ModelProviderSet: true,
			ReviseTriage: &workerspec.QCReviseTriageSpec{
				Enabled: true, ModelProvider: applyevalProviderRef("fast"), ModelProviderSet: true,
				Timeout: "60s", MaxOutputTokens: 2048,
			},
		})
		require.NoError(t, validateWorkerQC(&cfg, "worker.w"))
	})
	t.Run("bounds rejected", func(t *testing.T) {
		for name, rt := range map[string]*workerspec.QCReviseTriageSpec{
			"timeout": {Enabled: true, Timeout: "4s", MaxOutputTokens: 2048},
			"tokens":  {Enabled: true, Timeout: "60s", MaxOutputTokens: 255},
		} {
			cfg := baseWorker(&workerspec.QCConfig{Criteria: criteria, ReviseTriage: rt})
			err := validateWorkerQC(&cfg, "worker.w")
			require.Error(t, err, name)
		}
	})
}
