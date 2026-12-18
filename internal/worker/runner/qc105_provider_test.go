package runner

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestQC105MissingModuleQualifiedProviderLookupFailsClosed(t *testing.T) {
	t.Parallel()

	const childKey = "sk-child-provider-0123456789"
	childPlan, err := plan.New(plan.Args{
		Directory:  "config/child",
		BundlePath: "config/child",
		Nodes: []plan.NodeSpec{{
			Address:          "model_provider.shared",
			CanonicalAddress: "module.child.model_provider.shared",
			Kind:             "model_provider",
			Config:           planProviderTestConfig(childKey, "", "", "", cty.NilVal),
		}},
	})
	require.NoError(t, err)
	verified, err := plan.New(plan.Args{
		Directory:  "config",
		BundlePath: "config",
		Nodes: []plan.NodeSpec{{
			Address:          "module.child",
			CanonicalAddress: "module.child",
			Kind:             "module",
			Module:           &plan.ModuleSpec{CanonicalAddress: "module.child", Plan: childPlan},
		}},
	})
	require.NoError(t, err)

	payload := SofaWorkerTaskPayload{
		NodeAddr: "module.child.worker.w1",
		ModelProviders: map[string]provider.Config{
			"module.parent.model_provider.shared": {
				Type: provider.TypeOpenAI, Endpoint: "https://parent.example/v1",
			},
			"module.child.model_provider.shared": {
				Type: provider.TypeOpenAI, Endpoint: "https://child.example/v1",
			},
			"model_provider.shared": {
				Type: provider.TypeOpenAI, Endpoint: "https://child.example/v1",
			},
		},
		Worker: workerspec.Config{ModelProvider: cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("module.parent.model_provider.shared"),
			"kind":    cty.StringVal("model_provider"),
			"name":    cty.StringVal("shared"),
		})},
	}

	rehydrated, secretValues := rehydrateVerifiedProviderCredentials(verified, payload)
	assert.Nil(t, rehydrated["module.parent.model_provider.shared"].APIKey,
		"missing qualified parent provider must not borrow child credentials")
	assert.Nil(t, rehydrated["module.child.model_provider.shared"].APIKey,
		"child provider must not be activated for a missing qualified parent reference")
	assert.Nil(t, rehydrated["model_provider.shared"].APIKey)
	assert.Empty(t, secretValues)
}
