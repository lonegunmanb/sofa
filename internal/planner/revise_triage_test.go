package planner

import (
	"testing"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func plannerProviderRef(name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("model_provider." + name),
		"kind":    cty.StringVal("model_provider"),
		"name":    cty.StringVal(name),
	})
}

func TestEncodeWorkerQCReviseTriagePlanShape(t *testing.T) {
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})
	absent := encodeWorkerQC(&workerspec.QCConfig{Criteria: criteria})
	require.True(t, absent.GetAttr("revise_triage").IsNull())

	encoded := encodeWorkerQC(&workerspec.QCConfig{
		Criteria: criteria,
		ReviseTriage: &workerspec.QCReviseTriageSpec{
			Enabled:          true,
			ModelProvider:    plannerProviderRef("fast"),
			ModelProviderSet: true,
			Model:            "fast-model",
			ReasoningEffort:  "low",
			Timeout:          "45s",
			MaxOutputTokens:  1024,
		},
	})
	rt := encoded.GetAttr("revise_triage")
	require.False(t, rt.IsNull())
	require.True(t, rt.GetAttr("enabled").True())
	require.True(t, rt.GetAttr("model_provider_set").True())
	require.Equal(t, "model_provider.fast", rt.GetAttr("model_provider").GetAttr("address").AsString())
	require.Equal(t, "fast-model", rt.GetAttr("model").AsString())
	require.Equal(t, "low", rt.GetAttr("reasoning_effort").AsString())
	require.Equal(t, "45s", rt.GetAttr("timeout").AsString())
	n, _ := rt.GetAttr("max_output_tokens").AsBigFloat().Int64()
	require.Equal(t, int64(1024), n)

	defaults := encoded.GetAttr("revise_triage")
	require.Equal(t, "45s", defaults.GetAttr("timeout").AsString())
	require.True(t, encoded.Type().IsObjectType())
	require.True(t, encodeWorkerQC(nil).IsNull())
}
