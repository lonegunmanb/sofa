package runner

import (
	"strings"
	"testing"

	arbitratorspec "github.com/lonegunmanb/sofa/internal/arbitrator/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestRehydrateVerifiedProviderCredentialsActiveOnlyAndRefPrecedence(t *testing.T) {
	t.Parallel()

	const (
		inlineKey     = "sk-inline-api-key-0123456789"
		inlineBearer  = "inline-bearer-token-0123456789"
		inlineHeader  = "inline-header-secret-0123456789"
		inactiveKey   = "sk-inactive-provider-key-0123456789"
		refOnlyKey    = "sk-refonly-inline-key-0123456789"
		refOnlyBearer = "inline-refonly-bearer-0123456789"
		apiKeyRefName = "OPENAI_API_KEY"
		bearerRefName = "ANTHROPIC_TOKEN"
	)
	verified, err := plan.New(plan.Args{
		Directory:  "config",
		BundlePath: "config",
		Nodes: []plan.NodeSpec{
			{
				Address:          "model_provider.openai",
				CanonicalAddress: "model_provider.openai",
				Kind:             "model_provider",
				Config: planProviderTestConfig(inlineKey, "", "", "", cty.MapVal(map[string]cty.Value{
					"X-API-Key": cty.StringVal(inlineHeader),
					"X-Trace":   cty.StringVal("trace-123"),
				})),
			},
			{
				Address:          "model_provider.anthropic",
				CanonicalAddress: "model_provider.anthropic",
				Kind:             "model_provider",
				Config:           planProviderTestConfig("", inlineBearer, "", "", cty.NilVal),
			},
			{
				Address:          "model_provider.unused",
				CanonicalAddress: "model_provider.unused",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(inactiveKey, "", "", "", cty.NilVal),
			},
			{
				Address:          "model_provider.refonly",
				CanonicalAddress: "model_provider.refonly",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(refOnlyKey, refOnlyBearer, apiKeyRefName, bearerRefName, cty.NilVal),
			},
		},
	})
	require.NoError(t, err)

	payload := SofaWorkerTaskPayload{
		ModelProviders: map[string]provider.Config{
			"model_provider.openai": {
				Type:     provider.TypeOpenAI,
				Endpoint: "https://api.openai.com/v1",
			},
			"model_provider.anthropic": {
				Type:     provider.TypeAnthropic,
				Endpoint: "https://api.anthropic.com",
			},
			"model_provider.unused": {
				Type:     provider.TypeOpenAI,
				Endpoint: "https://api.openai.com/v1",
			},
			"model_provider.refonly": {
				Type:           provider.TypeOpenAI,
				Endpoint:       "https://api.openai.com/v1",
				APIKeyRef:      planTestStringPtr(apiKeyRefName),
				BearerTokenRef: planTestStringPtr(bearerRefName),
			},
		},
		Worker: workerspec.Config{
			ModelProvider: planProviderRefForTest("openai"),
			QC: &workerspec.QCConfig{
				ModelProviderSet: true,
				ModelProvider:    planProviderRefForTest("anthropic"),
				ArbitratorConfig: duoReviewArbitratorForTest(planProviderRefForTest("refonly")),
			},
		},
	}

	rehydrated, secrets := rehydrateVerifiedProviderCredentials(verified, payload)
	assert.Empty(t, payload.ModelProviders["model_provider.openai"].APIKey, "payload must not be mutated")

	openAICfg := rehydrated["model_provider.openai"]
	require.NotNil(t, openAICfg.APIKey)
	assert.Equal(t, inlineKey, *openAICfg.APIKey)
	unmarkedHeaders, _ := openAICfg.Headers.UnmarkDeep()
	assert.Equal(t, inlineHeader, unmarkedHeaders.Index(cty.StringVal("X-API-Key")).AsString())
	assert.Equal(t, "trace-123", unmarkedHeaders.Index(cty.StringVal("X-Trace")).AsString())

	anthropicCfg := rehydrated["model_provider.anthropic"]
	assert.Nil(t, anthropicCfg.APIKey)
	require.NotNil(t, anthropicCfg.BearerToken)
	assert.Equal(t, inlineBearer, *anthropicCfg.BearerToken)

	unusedCfg := rehydrated["model_provider.unused"]
	assert.Nil(t, unusedCfg.APIKey, "inactive providers must never receive inline credentials")
	assert.Nil(t, unusedCfg.BearerToken)
	assert.Equal(t, cty.NilVal, unusedCfg.Headers)

	refOnlyCfg := rehydrated["model_provider.refonly"]
	assert.Nil(t, refOnlyCfg.APIKey, "explicit api_key_ref must take precedence over inline api_key")
	require.NotNil(t, refOnlyCfg.APIKeyRef)
	assert.Equal(t, apiKeyRefName, *refOnlyCfg.APIKeyRef)
	assert.Nil(t, refOnlyCfg.BearerToken, "explicit bearer_token_ref must take precedence over inline bearer_token")
	require.NotNil(t, refOnlyCfg.BearerTokenRef)
	assert.Equal(t, bearerRefName, *refOnlyCfg.BearerTokenRef)

	assert.Contains(t, secrets, inlineKey)
	assert.Contains(t, secrets, inlineBearer)
	assert.Contains(t, secrets, inlineHeader)
	assert.NotContains(t, secrets, inactiveKey)
	assert.NotContains(t, secrets, refOnlyKey)
	assert.NotContains(t, secrets, refOnlyBearer)
}

func TestRehydrateVerifiedProviderCredentialsKeepsModuleCanonicalIdentity(t *testing.T) {
	t.Parallel()

	const (
		rootKey       = "sk-root-provider-key-0123456789"
		childKey      = "sk-child-provider-key-0123456789"
		rootUnusedKey = "sk-root-unused-key-0123456789"
	)
	childPlan, err := plan.New(plan.Args{
		Directory:  "config/child",
		BundlePath: "config/child",
		Nodes: []plan.NodeSpec{
			{
				Address:          "model_provider.openai",
				CanonicalAddress: "module.child.model_provider.openai",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(childKey, "", "", "", cty.NilVal),
			},
		},
	})
	require.NoError(t, err)
	verified, err := plan.New(plan.Args{
		Directory:  "config",
		BundlePath: "config",
		Nodes: []plan.NodeSpec{
			{
				Address:          "model_provider.openai",
				CanonicalAddress: "model_provider.openai",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(rootKey, "", "", "", cty.NilVal),
			},
			{
				Address:          "model_provider.unused",
				CanonicalAddress: "model_provider.unused",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(rootUnusedKey, "", "", "", cty.NilVal),
			},
			{
				Address:          "module.child",
				CanonicalAddress: "module.child",
				Kind:             "module",
				Module: &plan.ModuleSpec{
					CanonicalAddress: "module.child",
					Plan:             childPlan,
				},
			},
		},
	})
	require.NoError(t, err)

	t.Run("root worker retains root credential", func(t *testing.T) {
		payload := SofaWorkerTaskPayload{
			NodeAddr: "worker.w1",
			ModelProviders: map[string]provider.Config{
				"model_provider.openai": {Type: provider.TypeOpenAI, Endpoint: "https://root.example/v1"},
				"model_provider.unused": {Type: provider.TypeOpenAI, Endpoint: "https://root.example/v1"},
			},
			Worker: workerspec.Config{ModelProvider: planProviderRefForTest("openai")},
		}

		rehydrated, secrets := rehydrateVerifiedProviderCredentials(verified, payload)
		require.NotNil(t, rehydrated["model_provider.openai"].APIKey)
		assert.Equal(t, rootKey, *rehydrated["model_provider.openai"].APIKey)
		assert.Contains(t, secrets, rootKey)
		assert.NotContains(t, secrets, childKey)
		assert.NotContains(t, secrets, rootUnusedKey)
		assert.Nil(t, rehydrated["model_provider.unused"].APIKey)
	})

	t.Run("child worker retains child credential and local alias", func(t *testing.T) {
		payload := SofaWorkerTaskPayload{
			NodeAddr: "module.child.worker.w1",
			ModelProviders: map[string]provider.Config{
				"module.child.model_provider.openai": {
					Type: provider.TypeOpenAI, Endpoint: "https://child.example/v1",
				},
				"model_provider.openai": {
					Type: provider.TypeOpenAI, Endpoint: "https://child.example/v1",
				},
			},
			Worker: workerspec.Config{
				ModelProvider: cty.ObjectVal(map[string]cty.Value{
					"address": cty.StringVal("model_provider.openai"),
					"kind":    cty.StringVal("model_provider"),
					"name":    cty.StringVal("openai"),
				}),
			},
		}

		rehydrated, secrets := rehydrateVerifiedProviderCredentials(verified, payload)
		require.NotNil(t, rehydrated["model_provider.openai"].APIKey)
		assert.Equal(t, childKey, *rehydrated["model_provider.openai"].APIKey)
		assert.Contains(t, secrets, childKey)
		assert.NotContains(t, secrets, rootKey)
	})
}

func TestRehydrateVerifiedProviderCredentialsDisambiguatesDuplicateModuleAliases(t *testing.T) {
	t.Parallel()

	const (
		rootKey       = "sk-root-duplicate-provider-0123456789"
		alphaKey      = "sk-alpha-duplicate-provider-0123456789"
		betaKey       = "sk-beta-duplicate-provider-0123456789"
		rootUnusedKey = "sk-root-unused-provider-0123456789"
		alphaUnused   = "sk-alpha-unused-provider-0123456789"
		betaUnused    = "sk-beta-unused-provider-0123456789"
	)
	childPlan := func(t *testing.T, module, providerKey, unusedKey string) *plan.Plan {
		t.Helper()
		child, err := plan.New(plan.Args{
			Directory:  "config/" + module,
			BundlePath: "config/" + module,
			Nodes: []plan.NodeSpec{
				{
					Address:          "model_provider.openai",
					CanonicalAddress: "module." + module + ".model_provider.openai",
					Kind:             "model_provider",
					Config:           planProviderTestConfig(providerKey, "", "", "", cty.NilVal),
				},
				{
					Address:          "model_provider.unused",
					CanonicalAddress: "module." + module + ".model_provider.unused",
					Kind:             "model_provider",
					Config:           planProviderTestConfig(unusedKey, "", "", "", cty.NilVal),
				},
			},
		})
		require.NoError(t, err)
		return child
	}
	verified, err := plan.New(plan.Args{
		Directory:  "config",
		BundlePath: "config",
		Nodes: []plan.NodeSpec{
			{
				Address:          "model_provider.openai",
				CanonicalAddress: "model_provider.openai",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(rootKey, "", "", "", cty.NilVal),
			},
			{
				Address:          "model_provider.unused",
				CanonicalAddress: "model_provider.unused",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(rootUnusedKey, "", "", "", cty.NilVal),
			},
			{
				Address:          "module.alpha",
				CanonicalAddress: "module.alpha",
				Kind:             "module",
				Module: &plan.ModuleSpec{
					CanonicalAddress: "module.alpha",
					Plan:             childPlan(t, "alpha", alphaKey, alphaUnused),
				},
			},
			{
				Address:          "module.beta",
				CanonicalAddress: "module.beta",
				Kind:             "module",
				Module: &plan.ModuleSpec{
					CanonicalAddress: "module.beta",
					Plan:             childPlan(t, "beta", betaKey, betaUnused),
				},
			},
		},
	})
	require.NoError(t, err)

	alphaProviders := map[string]provider.Config{
		"module.alpha.model_provider.openai": {Type: provider.TypeOpenAI, Endpoint: "https://alpha.example/v1"},
		"model_provider.openai":              {Type: provider.TypeOpenAI, Endpoint: "https://alpha.example/v1"},
		"openai":                             {Type: provider.TypeOpenAI, Endpoint: "https://alpha.example/v1"},
		"module.alpha.model_provider.unused": {Type: provider.TypeOpenAI, Endpoint: "https://alpha.example/v1"},
	}
	betaProviders := map[string]provider.Config{
		"module.beta.model_provider.openai": {Type: provider.TypeOpenAI, Endpoint: "https://beta.example/v1"},
		"module.beta.model_provider.unused": {Type: provider.TypeOpenAI, Endpoint: "https://beta.example/v1"},
	}
	alphaCanonicalRef := cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("module.alpha.model_provider.openai"),
		"kind":    cty.StringVal("model_provider"),
		"name":    cty.StringVal("openai"),
	})
	betaCanonicalRef := cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("module.beta.model_provider.openai"),
		"kind":    cty.StringVal("model_provider"),
		"name":    cty.StringVal("openai"),
	})

	for _, tc := range []struct {
		name          string
		nodeAddr      string
		providers     map[string]provider.Config
		ref           cty.Value
		wantPayload   string
		wantKey       string
		forbiddenKeys []string
	}{
		{
			name:     "root canonical provider",
			nodeAddr: "worker.w1",
			providers: map[string]provider.Config{
				"model_provider.openai": {Type: provider.TypeOpenAI, Endpoint: "https://root.example/v1"},
				"model_provider.unused": {Type: provider.TypeOpenAI, Endpoint: "https://root.example/v1"},
			},
			ref:           planProviderRefForTest("openai"),
			wantPayload:   "model_provider.openai",
			wantKey:       rootKey,
			forbiddenKeys: []string{alphaKey, betaKey, rootUnusedKey, alphaUnused, betaUnused},
		},
		{
			name:          "alpha local alias",
			nodeAddr:      "module.alpha.worker.w1",
			providers:     alphaProviders,
			ref:           planProviderRefForTest("openai"),
			wantPayload:   "model_provider.openai",
			wantKey:       alphaKey,
			forbiddenKeys: []string{rootKey, betaKey, rootUnusedKey, alphaUnused, betaUnused},
		},
		{
			name:          "alpha canonical address",
			nodeAddr:      "module.alpha.worker.w1",
			providers:     alphaProviders,
			ref:           alphaCanonicalRef,
			wantPayload:   "module.alpha.model_provider.openai",
			wantKey:       alphaKey,
			forbiddenKeys: []string{rootKey, betaKey, rootUnusedKey, alphaUnused, betaUnused},
		},
		{
			name:          "beta canonical address",
			nodeAddr:      "module.beta.worker.w1",
			providers:     betaProviders,
			ref:           betaCanonicalRef,
			wantPayload:   "module.beta.model_provider.openai",
			wantKey:       betaKey,
			forbiddenKeys: []string{rootKey, alphaKey, rootUnusedKey, alphaUnused, betaUnused},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := SofaWorkerTaskPayload{
				NodeAddr:       tc.nodeAddr,
				ModelProviders: tc.providers,
				Worker:         workerspec.Config{ModelProvider: tc.ref},
			}

			rehydrated, secrets := rehydrateVerifiedProviderCredentials(verified, payload)
			cfg := rehydrated[tc.wantPayload]
			require.NotNil(t, cfg.APIKey, "selected provider must retain its own inline credential")
			assert.Equal(t, tc.wantKey, *cfg.APIKey)
			assert.Contains(t, secrets, tc.wantKey)
			for _, forbidden := range tc.forbiddenKeys {
				assert.NotContains(t, secrets, forbidden)
			}
			for key, providerCfg := range rehydrated {
				if strings.Contains(key, "unused") {
					assert.Nil(t, providerCfg.APIKey, "inactive provider %s must remain credential-free", key)
				}
			}
		})
	}
}

func TestRehydrateVerifiedProviderCredentialsRootProviderRetainsOwnCredential(t *testing.T) {
	t.Parallel()

	const (
		rootKey        = "sk-root-retained-provider-0123456789"
		childKey       = "sk-child-collision-provider-0123456789"
		childUnusedKey = "sk-child-unused-provider-0123456789"
		rootUnusedKey  = "sk-root-unused-provider-0123456789"
	)
	childPlan, err := plan.New(plan.Args{
		Directory:  "config/child",
		BundlePath: "config/child",
		Nodes: []plan.NodeSpec{
			{
				Address:          "model_provider.openai",
				CanonicalAddress: "module.child.model_provider.openai",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(childKey, "", "", "", cty.NilVal),
			},
			{
				Address:          "model_provider.unused",
				CanonicalAddress: "module.child.model_provider.unused",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(childUnusedKey, "", "", "", cty.NilVal),
			},
		},
	})
	require.NoError(t, err)
	verified, err := plan.New(plan.Args{
		Directory:  "config",
		BundlePath: "config",
		Nodes: []plan.NodeSpec{
			{
				Address:          "model_provider.openai",
				CanonicalAddress: "model_provider.openai",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(rootKey, "", "", "", cty.NilVal),
			},
			{
				Address:          "model_provider.unused",
				CanonicalAddress: "model_provider.unused",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(rootUnusedKey, "", "", "", cty.NilVal),
			},
			{
				Address:          "module.child",
				CanonicalAddress: "module.child",
				Kind:             "module",
				Module: &plan.ModuleSpec{
					CanonicalAddress: "module.child",
					Plan:             childPlan,
				},
			},
		},
	})
	require.NoError(t, err)

	rootPayload := SofaWorkerTaskPayload{
		NodeAddr: "worker.root",
		ModelProviders: map[string]provider.Config{
			"model_provider.openai":              {Type: provider.TypeOpenAI, Endpoint: "https://root.example/v1"},
			"openai":                             {Type: provider.TypeOpenAI, Endpoint: "https://root.example/v1"},
			"model_provider.unused":              {Type: provider.TypeOpenAI, Endpoint: "https://root.example/v1"},
			"module.child.model_provider.openai": {Type: provider.TypeOpenAI, Endpoint: "https://child.example/v1"},
		},
		Worker: workerspec.Config{ModelProvider: planProviderRefForTest("openai")},
	}

	rehydrated, secrets := rehydrateVerifiedProviderCredentials(verified, rootPayload)
	rootCfg := rehydrated["model_provider.openai"]
	require.NotNil(t, rootCfg.APIKey, "root provider must retain the root credential")
	assert.Equal(t, rootKey, *rootCfg.APIKey)
	assert.Equal(t, "https://root.example/v1", rootCfg.Endpoint)
	assert.Nil(t, rehydrated["openai"].APIKey, "compatibility alias must not be rewritten from another module")
	assert.Nil(t, rehydrated["module.child.model_provider.openai"].APIKey,
		"inactive child provider must never receive inline credentials")
	assert.Nil(t, rehydrated["model_provider.unused"].APIKey)
	assert.Contains(t, secrets, rootKey)
	assert.NotContains(t, secrets, childKey)
	assert.NotContains(t, secrets, childUnusedKey)
	assert.NotContains(t, secrets, rootUnusedKey)

	childPayload := SofaWorkerTaskPayload{
		NodeAddr: "module.child.worker.child",
		ModelProviders: map[string]provider.Config{
			"model_provider.openai":              {Type: provider.TypeOpenAI, Endpoint: "https://child.example/v1"},
			"module.child.model_provider.openai": {Type: provider.TypeOpenAI, Endpoint: "https://child.example/v1"},
		},
		Worker: workerspec.Config{ModelProvider: planProviderRefForTest("openai")},
	}
	childRehydrated, childSecrets := rehydrateVerifiedProviderCredentials(verified, childPayload)
	childCfg := childRehydrated["model_provider.openai"]
	require.NotNil(t, childCfg.APIKey)
	assert.Equal(t, childKey, *childCfg.APIKey)
	assert.Equal(t, "https://child.example/v1", childCfg.Endpoint)
	assert.Contains(t, childSecrets, childKey)
	assert.NotContains(t, childSecrets, rootKey)
}

func TestIssue102RootProviderCredentialSurvivesModuleVisitedFirst(t *testing.T) {
	t.Parallel()

	const (
		rootKey  = "sk-root-first-visited-module-0123456789"
		childKey = "sk-child-visited-first-0123456789"
	)
	childPlan, err := plan.New(plan.Args{
		Directory:  "config/child",
		BundlePath: "config/child",
		Nodes: []plan.NodeSpec{{
			Address:          "model_provider.openai",
			CanonicalAddress: "module.child.model_provider.openai",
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
				Address:          "module.child",
				CanonicalAddress: "module.child",
				Kind:             "module",
				Module: &plan.ModuleSpec{
					CanonicalAddress: "module.child",
					Plan:             childPlan,
				},
			},
			{
				Address:          "model_provider.openai",
				CanonicalAddress: "model_provider.openai",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(rootKey, "", "", "", cty.NilVal),
			},
		},
	})
	require.NoError(t, err)

	rootPayload := SofaWorkerTaskPayload{
		NodeAddr: "worker.root",
		ModelProviders: map[string]provider.Config{
			"model_provider.openai":              {Type: provider.TypeOpenAI, Endpoint: "https://root.example/v1"},
			"openai":                             {Type: provider.TypeOpenAI, Endpoint: "https://root.example/v1"},
			"module.child.model_provider.openai": {Type: provider.TypeOpenAI, Endpoint: "https://child.example/v1"},
		},
		Worker: workerspec.Config{ModelProvider: planProviderRefForTest("openai")},
	}
	rootRehydrated, rootSecrets := rehydrateVerifiedProviderCredentials(verified, rootPayload)
	rootCfg := rootRehydrated["model_provider.openai"]
	require.NotNil(t, rootCfg.APIKey, "root provider visited after a module must retain the root credential")
	assert.Equal(t, rootKey, *rootCfg.APIKey)
	assert.Equal(t, "https://root.example/v1", rootCfg.Endpoint)
	assert.Contains(t, rootSecrets, rootKey)
	assert.NotContains(t, rootSecrets, childKey)

	childPayload := SofaWorkerTaskPayload{
		NodeAddr: "module.child.worker.child",
		ModelProviders: map[string]provider.Config{
			"model_provider.openai":              {Type: provider.TypeOpenAI, Endpoint: "https://child.example/v1"},
			"module.child.model_provider.openai": {Type: provider.TypeOpenAI, Endpoint: "https://child.example/v1"},
		},
		Worker: workerspec.Config{ModelProvider: planProviderRefForTest("openai")},
	}
	childRehydrated, childSecrets := rehydrateVerifiedProviderCredentials(verified, childPayload)
	childCfg := childRehydrated["model_provider.openai"]
	require.NotNil(t, childCfg.APIKey)
	assert.Equal(t, childKey, *childCfg.APIKey)
	assert.Equal(t, "https://child.example/v1", childCfg.Endpoint)
	assert.Contains(t, childSecrets, childKey)
	assert.NotContains(t, childSecrets, rootKey)
}

func TestIssue102ChildProviderCannotClaimRootCanonicalAddress(t *testing.T) {
	t.Parallel()

	const (
		rootKey  = "sk-root-protected-canonical-0123456789"
		childKey = "sk-child-unscoped-canonical-0123456789"
	)
	childPlan, err := plan.New(plan.Args{
		Directory:  "config/child",
		BundlePath: "config/child",
		Nodes: []plan.NodeSpec{{
			Address:          "model_provider.openai",
			CanonicalAddress: "model_provider.openai",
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
				Address:          "module.child",
				CanonicalAddress: "module.child",
				Kind:             "module",
				Module: &plan.ModuleSpec{
					CanonicalAddress: "module.child",
					Plan:             childPlan,
				},
			},
			{
				Address:          "model_provider.openai",
				CanonicalAddress: "model_provider.openai",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(rootKey, "", "", "", cty.NilVal),
			},
		},
	})
	require.NoError(t, err)

	rootPayload := SofaWorkerTaskPayload{
		NodeAddr: "worker.root",
		ModelProviders: map[string]provider.Config{
			"model_provider.openai": {Type: provider.TypeOpenAI, Endpoint: "https://root.example/v1"},
		},
		Worker: workerspec.Config{ModelProvider: planProviderRefForTest("openai")},
	}
	rootRehydrated, rootSecrets := rehydrateVerifiedProviderCredentials(verified, rootPayload)
	rootCfg := rootRehydrated["model_provider.openai"]
	require.NotNil(t, rootCfg.APIKey)
	assert.Equal(t, rootKey, *rootCfg.APIKey)
	assert.Equal(t, "https://root.example/v1", rootCfg.Endpoint)
	assert.Contains(t, rootSecrets, rootKey)
	assert.NotContains(t, rootSecrets, childKey)

	childPayload := SofaWorkerTaskPayload{
		NodeAddr: "module.child.worker.child",
		ModelProviders: map[string]provider.Config{
			"model_provider.openai": {Type: provider.TypeOpenAI, Endpoint: "https://child.example/v1"},
		},
		Worker: workerspec.Config{ModelProvider: planProviderRefForTest("openai")},
	}
	childRehydrated, childSecrets := rehydrateVerifiedProviderCredentials(verified, childPayload)
	childCfg := childRehydrated["model_provider.openai"]
	require.NotNil(t, childCfg.APIKey)
	assert.Equal(t, childKey, *childCfg.APIKey)
	assert.Equal(t, "https://child.example/v1", childCfg.Endpoint)
	assert.Contains(t, childSecrets, childKey)
	assert.NotContains(t, childSecrets, rootKey)
}

func TestRehydrateVerifiedProviderCredentialsResolvesModuleScopedCompatibilityAlias(t *testing.T) {
	t.Parallel()

	const childKey = "sk-child-compat-alias-0123456789"
	childPlan, err := plan.New(plan.Args{
		Directory:  "config/child",
		BundlePath: "config/child",
		Nodes: []plan.NodeSpec{
			{
				Address:          "model_provider.openai",
				CanonicalAddress: "module.child.model_provider.openai",
				Kind:             "model_provider",
				Config:           planProviderTestConfig(childKey, "", "", "", cty.NilVal),
			},
		},
	})
	require.NoError(t, err)
	verified, err := plan.New(plan.Args{
		Directory:  "config",
		BundlePath: "config",
		Nodes: []plan.NodeSpec{
			{
				Address:          "model_provider.openai",
				CanonicalAddress: "model_provider.openai",
				Kind:             "model_provider",
				Config:           planProviderTestConfig("sk-root-compat-alias-0123456789", "", "", "", cty.NilVal),
			},
			{
				Address:          "module.child",
				CanonicalAddress: "module.child",
				Kind:             "module",
				Module: &plan.ModuleSpec{
					CanonicalAddress: "module.child",
					Plan:             childPlan,
				},
			},
		},
	})
	require.NoError(t, err)

	payload := SofaWorkerTaskPayload{
		NodeAddr: "module.child.worker.child",
		ModelProviders: map[string]provider.Config{
			"openai": {Type: provider.TypeOpenAI, Endpoint: "https://child.example/v1"},
		},
		Worker: workerspec.Config{ModelProvider: cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("openai"),
			"kind":    cty.StringVal("model_provider"),
			"name":    cty.StringVal("openai"),
		})},
	}

	rehydrated, secrets := rehydrateVerifiedProviderCredentials(verified, payload)
	require.NotNil(t, rehydrated["openai"].APIKey)
	assert.Equal(t, childKey, *rehydrated["openai"].APIKey)
	assert.Contains(t, secrets, childKey)
}

func planTestStringPtr(value string) *string {
	return &value
}

func planProviderRefForTest(name string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal("model_provider." + name),
		"kind":    cty.StringVal("model_provider"),
		"name":    cty.StringVal(name),
	})
}

func duoReviewArbitratorForTest(ref cty.Value) *arbitratorspec.ArbitratorConfig {
	return &arbitratorspec.ArbitratorConfig{
		Type: "duo_review",
		DuoReview: &arbitratorspec.DuoReviewConfig{
			Expert1: arbitratorspec.ExpertConfig{
				ModelProvider:    ref,
				ModelProviderSet: true,
			},
		},
	}
}

func planProviderTestConfig(apiKey, bearer, apiKeyRef, bearerRef string, headers cty.Value) cty.Value {
	optionalString := func(value string, sensitive bool) cty.Value {
		if value == "" {
			return cty.NullVal(cty.String)
		}
		if sensitive {
			return corespec.MarkSensitive(cty.StringVal(value))
		}
		return cty.StringVal(value)
	}
	if headers == cty.NilVal {
		headers = cty.NullVal(cty.Map(cty.String))
	}
	return cty.ObjectVal(map[string]cty.Value{
		"type":             cty.StringVal("openai"),
		"endpoint":         cty.StringVal("https://api.openai.com/v1"),
		"headers":          headers,
		"api_key":          optionalString(apiKey, true),
		"api_key_ref":      optionalString(apiKeyRef, false),
		"bearer_token":     optionalString(bearer, true),
		"bearer_token_ref": optionalString(bearerRef, false),
	})
}
