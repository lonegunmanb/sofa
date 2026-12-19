package run

import (
	"testing"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func runProviderRef(name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("model_provider." + name),
		"kind":    cty.StringVal("model_provider"),
		"name":    cty.StringVal(name),
	})
}

func TestEffectiveNibProviderAddressesIncludesEnabledReviseTriage(t *testing.T) {
	worker := workerspec.Config{
		ModelProvider: runProviderRef("openai"),
		QC: &workerspec.QCConfig{
			ReviseTriage: &workerspec.QCReviseTriageSpec{
				Enabled:          true,
				ModelProvider:    runProviderRef("fast"),
				ModelProviderSet: true,
			},
		},
	}
	addresses := effectiveNibProviderAddresses(worker)
	require.Contains(t, addresses, "model_provider.openai")
	require.Contains(t, addresses, "model_provider.fast")

	disabled := worker
	disabled.QC = &workerspec.QCConfig{
		ReviseTriage: &workerspec.QCReviseTriageSpec{
			Enabled:          false,
			ModelProvider:    runProviderRef("fast"),
			ModelProviderSet: true,
		},
	}
	require.NotContains(t, effectiveNibProviderAddresses(disabled), "model_provider.fast")

	unset := worker
	unset.QC = &workerspec.QCConfig{
		ReviseTriage: &workerspec.QCReviseTriageSpec{
			Enabled:       true,
			ModelProvider: runProviderRef("fast"),
		},
	}
	require.NotContains(t, effectiveNibProviderAddresses(unset), "model_provider.fast")
}
