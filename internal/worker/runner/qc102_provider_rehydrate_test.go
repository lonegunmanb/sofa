package runner

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestQC102ExactModuleQualifiedProviderReferenceWinsOverChildAlias(t *testing.T) {
	t.Parallel()

	const (
		parentKey = "sk-parent-provider-0123456789"
		childKey  = "sk-child-provider-0123456789"
	)
	parentPlan, err := plan.New(plan.Args{
		Directory:  "config/parent",
		BundlePath: "config/parent",
		Nodes: []plan.NodeSpec{{
			Address:          "model_provider.shared",
			CanonicalAddress: "module.parent.model_provider.shared",
			Kind:             "model_provider",
			Config:           planProviderTestConfig(parentKey, "", "", "", cty.NilVal),
		}},
	})
	require.NoError(t, err)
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
		Nodes: []plan.NodeSpec{
			{
				Address:          "module.parent",
				CanonicalAddress: "module.parent",
				Kind:             "module",
				Module:           &plan.ModuleSpec{CanonicalAddress: "module.parent", Plan: parentPlan},
			},
			{
				Address:          "module.child",
				CanonicalAddress: "module.child",
				Kind:             "module",
				Module:           &plan.ModuleSpec{CanonicalAddress: "module.child", Plan: childPlan},
			},
		},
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

	rehydrated, secrets := rehydrateVerifiedProviderCredentials(verified, payload)
	parentCfg := rehydrated["module.parent.model_provider.shared"]
	require.NotNil(t, parentCfg.APIKey)
	assert.Equal(t, parentKey, *parentCfg.APIKey)
	assert.Equal(t, "https://parent.example/v1", parentCfg.Endpoint)
	assert.Nil(t, rehydrated["module.child.model_provider.shared"].APIKey,
		"child provider must not receive credentials for an explicit parent reference")
	assert.Nil(t, rehydrated["model_provider.shared"].APIKey,
		"child local alias must not receive credentials for an explicit parent reference")
	assert.Contains(t, secrets, parentKey)
	assert.NotContains(t, secrets, childKey)
}

func TestQC102ReferencedProviderRestoresIndependentSensitiveHeader(t *testing.T) {
	t.Parallel()

	const (
		apiKeyRef    = "OPENAI_API_KEY"
		headerSecret = "independent-sensitive-header-0123456789"
	)
	verified, err := plan.New(plan.Args{
		Directory:  "config",
		BundlePath: "config",
		Nodes: []plan.NodeSpec{{
			Address:          "model_provider.openai",
			CanonicalAddress: "model_provider.openai",
			Kind:             "model_provider",
			Config: planProviderTestConfig("", "", apiKeyRef, "", cty.MapVal(map[string]cty.Value{
				"X-Custom-Secret": corespec.MarkSensitive(cty.StringVal(headerSecret)),
				"X-Trace":         cty.StringVal("trace-123"),
			})),
		}},
	})
	require.NoError(t, err)

	payload := SofaWorkerTaskPayload{
		NodeAddr: "worker.openai",
		ModelProviders: map[string]provider.Config{
			"model_provider.openai": {
				Type:      provider.TypeOpenAI,
				Endpoint:  "https://api.openai.com/v1",
				APIKeyRef: planTestStringPtr(apiKeyRef),
			},
		},
		Worker: workerspec.Config{ModelProvider: planProviderRefForTest("openai")},
	}

	rehydrated, secrets := rehydrateVerifiedProviderCredentials(verified, payload)
	cfg := rehydrated["model_provider.openai"]
	assert.Nil(t, cfg.APIKey, "referenced primary auth must not be replaced by an inline key")
	require.NotNil(t, cfg.APIKeyRef)
	assert.Equal(t, apiKeyRef, *cfg.APIKeyRef)
	unmarkedHeaders, _ := cfg.Headers.UnmarkDeep()
	require.False(t, unmarkedHeaders.IsNull())
	assert.Equal(t, headerSecret, unmarkedHeaders.Index(cty.StringVal("X-Custom-Secret")).AsString())
	assert.Equal(t, "trace-123", unmarkedHeaders.Index(cty.StringVal("X-Trace")).AsString())
	assert.Contains(t, secrets, headerSecret)

	refs := collectActiveProviderSecretRefs(payload.Worker, payload.ModelProviders)
	assert.Contains(t, refs, apiKeyRef)
	normalized := normalizeProviderRefAuth(rehydrated)
	assert.Empty(t, normalized)
	assert.Equal(t, apiKeyRef, *rehydrated["model_provider.openai"].APIKeyRef,
		"ref normalization must preserve the requested reference")
}
