package run

import (
	"encoding/json"
	"testing"

	arbitratorspec "github.com/lonegunmanb/sofa/internal/arbitrator/spec"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/provider"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestNibSecretRefsMapRequiredEnvKeysToHarnessEnvScope(t *testing.T) {
	t.Parallel()

	tokenRef := "GH_PAT"
	refs, err := nibSecretRefs(NibTaskRequest{
		TokenRef:        &tokenRef,
		ProviderRefs:    []string{"OPENAI_KEY"},
		RequiredEnvKeys: []string{"SOFA_PROXY_URL", "SOFA_NO_PROXY", "GH_PAT", "OPENAI_KEY"},
		HarnessEnvKeys:  []string{"SOFA_PROXY_URL", "SOFA_NO_PROXY"},
	})
	require.NoError(t, err)

	byName := make(map[string]model.SecretRef, len(refs))
	for _, ref := range refs {
		require.NoError(t, ref.Validate())
		byName[ref.Name] = ref
	}
	assert.Equal(t, model.SecretScopeHarnessEnv, byName["SOFA_PROXY_URL"].Scope)
	assert.Equal(t, model.SecretScopeHarnessEnv, byName["SOFA_NO_PROXY"].Scope)
	assert.Equal(t, model.SecretScopeGitCredHelper, byName["GH_PAT"].Scope,
		"credential refs must never be downgraded to harness_env")
	assert.Equal(t, model.SecretScopeLLMProxy, byName["OPENAI_KEY"].Scope,
		"provider refs must never be downgraded to harness_env")
}

func TestNibSecretRefsUndeclaredRequiredEnvKeysStayRedactOnly(t *testing.T) {
	t.Parallel()

	refs, err := nibSecretRefs(NibTaskRequest{
		RequiredEnvKeys: []string{"SOFA_PROXY_URL", "SANDBOX_NESTING_ENV"},
	})
	require.NoError(t, err)
	require.Len(t, refs, 2)
	for _, ref := range refs {
		assert.Equal(t, model.SecretScopeRedactOnly, ref.Scope,
			"a combined required env key must not gain harness_env without an explicit selected-harness declaration")
	}
}

func TestNibSecretRefsRejectsConflictingCredentialScopes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		req  NibTaskRequest
	}{
		{
			name: "git before llm",
			req: NibTaskRequest{
				TokenRef:     stringPtrForTest("SHARED_SECRET"),
				ProviderRefs: []string{"SHARED_SECRET"},
			},
		},
		{
			name: "llm before git",
			req: NibTaskRequest{
				ProviderRefs: []string{"SHARED_SECRET"},
				TokenRef:     stringPtrForTest("SHARED_SECRET"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := nibSecretRefs(tc.req)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "conflicting secret ref")
		})
	}

	tokenRef := "SHARED_AUTH"
	refs, err := nibSecretRefs(NibTaskRequest{
		TokenRef:        &tokenRef,
		RequiredEnvKeys: []string{"SHARED_AUTH"},
		HarnessEnvKeys:  []string{"SHARED_AUTH"},
	})
	require.NoError(t, err)
	require.Len(t, refs, 1)
	assert.Equal(t, model.SecretScopeGitCredHelper, refs[0].Scope,
		"a weaker harness_env duplicate must not downgrade a credential scope")
}

func stringPtrForTest(value string) *string {
	return &value
}

func TestBuildWorkerTaskSpecScopesSelectedHarnessEnvRefsOnly(t *testing.T) {
	t.Parallel()

	ref := func(address string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal(address),
			"name":    cty.StringVal(address),
		})
	}
	workerRaw, err := json.Marshal(workerspec.Config{
		Harness:       ref("harness.work"),
		ModelProvider: ref("model_provider.default"),
		QC: &workerspec.QCConfig{
			Harness: ref("harness.qc"),
			ArbitratorConfig: &arbitratorspec.ArbitratorConfig{
				Type: "duo_review",
				DuoReview: &arbitratorspec.DuoReviewConfig{
					Expert1: arbitratorspec.ExpertConfig{Harness: ref("harness.expert1")},
					Expert2: arbitratorspec.ExpertConfig{HarnessName: "expert2"},
				},
			},
		},
	})
	require.NoError(t, err)

	gitRef := "GH_PAT"
	llmRef := "LLM_KEY"
	req := &node.StartOrResumeReq{
		RunID:    "run-mixed-harness-scope",
		NodeAddr: "worker.w1",
		Worker:   workerRaw,
		Harnesses: map[string]harnessspec.HarnessConfig{
			"harness.work":    {EnvRefs: map[string]string{"WORK": "WORK_HOST_ENV"}},
			"harness.qc":      {EnvRefs: map[string]string{"QC": "QC_HOST_ENV"}},
			"harness.expert1": {EnvRefs: map[string]string{"E1": "E1_HOST_ENV"}},
			"expert2":         {EnvRefs: map[string]string{"E2": "E2_HOST_ENV"}},
			"harness.unused":  {EnvRefs: map[string]string{"UNUSED": "UNUSED_HARNESS_ENV"}},
		},
		ModelProviders: map[string]provider.Config{
			"model_provider.default": {APIKeyRef: &llmRef},
		},
		TokenRef: &gitRef,
		RequiredEnvKeys: []string{
			"WORK_HOST_ENV", "QC_HOST_ENV", "E1_HOST_ENV", "E2_HOST_ENV",
			"UNUSED_HARNESS_ENV", "SANDBOX_NESTING_ENV", "MCP_ENV", "EXTERNAL_TOOL_ENV",
			"GH_PAT", "LLM_KEY",
		},
	}
	spec, err := NewNibTaskBridge(nil, nil).BuildWorkerTaskSpec(1, 1, req)
	require.NoError(t, err)

	scopes := make(map[string]string, len(spec.SecretRefs))
	for _, secretRef := range spec.SecretRefs {
		scopes[secretRef.Name] = secretRef.Scope
	}
	for _, key := range []string{"WORK_HOST_ENV", "QC_HOST_ENV", "E1_HOST_ENV", "E2_HOST_ENV"} {
		assert.Equal(t, model.SecretScopeHarnessEnv, scopes[key], key)
	}
	for _, key := range []string{"UNUSED_HARNESS_ENV", "SANDBOX_NESTING_ENV", "MCP_ENV", "EXTERNAL_TOOL_ENV"} {
		assert.Equal(t, model.SecretScopeRedactOnly, scopes[key], key)
	}
	assert.Equal(t, model.SecretScopeGitCredHelper, scopes["GH_PAT"])
	assert.Equal(t, model.SecretScopeLLMProxy, scopes["LLM_KEY"])
}

func TestBuildWorkerTaskSpecRejectsGitAndLLMSecretScopeCollision(t *testing.T) {
	t.Parallel()

	ref := func(address string) cty.Value {
		return cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal(address),
			"name":    cty.StringVal(address),
		})
	}
	workerRaw, err := json.Marshal(workerspec.Config{
		Harness:       ref("harness.work"),
		ModelProvider: ref("model_provider.default"),
	})
	require.NoError(t, err)

	const sharedSecret = "SHARED_GIT_AND_LLM_SECRET"
	_, err = NewNibTaskBridge(nil, nil).BuildWorkerTaskSpec(1, 1, &node.StartOrResumeReq{
		RunID:    "run-git-llm-scope-collision",
		NodeAddr: "worker.w1",
		Worker:   workerRaw,
		ModelProviders: map[string]provider.Config{
			"model_provider.default": {APIKeyRef: stringPtrForTest(sharedSecret)},
		},
		TokenRef: stringPtrForTest(sharedSecret),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "conflicting secret ref")
}
