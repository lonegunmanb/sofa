package runner

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/provider"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func runnerProviderRef(name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("model_provider." + name),
		"kind":    cty.StringVal("model_provider"),
		"name":    cty.StringVal(name),
	})
}

func runnerStringPtr(s string) *string { return &s }

func TestQCReviseTriageActiveProviderRefsAndSecrets(t *testing.T) {
	const fastRef = "FAST_PROVIDER_API_KEY"
	worker := workerspec.Config{
		ModelProvider: runnerProviderRef("openai"),
		QC: &workerspec.QCConfig{
			ReviseTriage: &workerspec.QCReviseTriageSpec{
				Enabled:          true,
				ModelProvider:    runnerProviderRef("fast"),
				ModelProviderSet: true,
			},
		},
	}
	addresses := make([]string, 0)
	for _, ref := range activeProviderRefs(worker) {
		addresses = append(addresses, workerspec.BlockAddress(ref))
	}
	require.Contains(t, addresses, "model_provider.fast")
	require.Contains(t, addresses, "model_provider.openai")

	providers := map[string]provider.Config{
		"model_provider.openai": {
			Type: provider.TypeOpenAI, Endpoint: "https://openai.example/v1",
			APIKeyRef: runnerStringPtr("OPENAI_API_KEY"),
		},
		"model_provider.fast": {
			Type: provider.TypeOpenAI, Endpoint: "https://fast.example/v1",
			APIKeyRef: runnerStringPtr(fastRef),
		},
	}
	secrets := collectActiveProviderSecretRefs(worker, providers)
	require.Contains(t, secrets, fastRef)
	require.Contains(t, secrets, "OPENAI_API_KEY")

	worker.QC.ReviseTriage.Enabled = false
	disabledSecrets := collectActiveProviderSecretRefs(worker, providers)
	require.NotContains(t, disabledSecrets, fastRef)
	require.Contains(t, disabledSecrets, "OPENAI_API_KEY")
}
