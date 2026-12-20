package planner

import (
	"testing"

	"github.com/lonegunmanb/golden"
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
	require.False(t, rt.Type().HasAttribute("enabled"))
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

func TestIssue136_EncodeWorkerQCReviseTriageMaxConsecutivePedanticRounds(t *testing.T) {
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})
	cases := []struct {
		name string
		spec *workerspec.QCReviseTriageSpec
		want int64
	}{
		{name: "default", spec: workerspec.DefaultQCReviseTriageSpec(), want: 2},
		{name: "explicit zero", spec: func() *workerspec.QCReviseTriageSpec {
			s := workerspec.DefaultQCReviseTriageSpec()
			s.MaxConsecutivePedanticRounds = 0
			s.MaxConsecutivePedanticRoundsSet = true
			return s
		}(), want: 0},
		{name: "custom threshold", spec: func() *workerspec.QCReviseTriageSpec {
			s := workerspec.DefaultQCReviseTriageSpec()
			s.MaxConsecutivePedanticRounds = 3
			s.MaxConsecutivePedanticRoundsSet = true
			return s
		}(), want: 3},
		{name: "legacy zero value", spec: &workerspec.QCReviseTriageSpec{}, want: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			encoded := encodeWorkerQC(&workerspec.QCConfig{Criteria: criteria, ReviseTriage: tc.spec})
			rt := encoded.GetAttr("revise_triage")
			require.True(t, rt.Type().HasAttribute("max_consecutive_pedantic_rounds"))
			n, _ := rt.GetAttr("max_consecutive_pedantic_rounds").AsBigFloat().Int64()
			require.Equal(t, tc.want, n)
		})
	}
}

func TestEncodeWorkerQCReviseTriageGuidanceRoundTrip(t *testing.T) {
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})
	for name, guidance := range map[string]string{
		"omitted": "",
		"set":     "gate only production runtime changes",
	} {
		t.Run(name, func(t *testing.T) {
			spec := workerspec.DefaultQCReviseTriageSpec()
			spec.Guidance = guidance
			encoded := encodeWorkerQC(&workerspec.QCConfig{Criteria: criteria, ReviseTriage: spec})
			rt := encoded.GetAttr("revise_triage")
			require.True(t, rt.Type().HasAttribute("guidance"))
			require.Equal(t, guidance, rt.GetAttr("guidance").AsString())
		})
	}
}

func TestEncodeWorkerQCReviseTriageGuidanceSensitive(t *testing.T) {
	criteria := cty.MapVal(map[string]cty.Value{"ok": cty.StringVal("yes")})

	sensitive := workerspec.DefaultQCReviseTriageSpec()
	sensitive.Guidance = "SYNTH_GUIDANCE_SECRET"
	sensitive.GuidanceSensitive = true
	marked := encodeWorkerQC(&workerspec.QCConfig{Criteria: criteria, ReviseTriage: sensitive}).
		GetAttr("revise_triage").GetAttr("guidance")
	require.True(t, marked.HasMarkDeep(golden.SensitiveMark))
	unmarked, _ := marked.UnmarkDeep()
	require.Equal(t, "SYNTH_GUIDANCE_SECRET", unmarked.AsString())

	plain := workerspec.DefaultQCReviseTriageSpec()
	plain.Guidance = "SYNTH_GUIDANCE_SECRET"
	plainValue := encodeWorkerQC(&workerspec.QCConfig{Criteria: criteria, ReviseTriage: plain}).
		GetAttr("revise_triage").GetAttr("guidance")
	require.False(t, plainValue.HasMarkDeep(golden.SensitiveMark))

	omittedSpec := workerspec.DefaultQCReviseTriageSpec()
	omitted := encodeWorkerQC(&workerspec.QCConfig{Criteria: criteria, ReviseTriage: omittedSpec}).
		GetAttr("revise_triage").GetAttr("guidance")
	require.False(t, omitted.HasMarkDeep(golden.SensitiveMark))
	require.Equal(t, "", omitted.AsString())
}
