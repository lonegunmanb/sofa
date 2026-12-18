package runner

import (
	"context"
	"testing"

	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecutorSecretLookupResolvesHarnessEnvWithoutExposingRedactOnly(t *testing.T) {
	t.Parallel()

	const (
		proxyURL    = "http://user:proxy-secret-value@127.0.0.1:8080"
		noProxy     = "no-proxy-secret-value"
		auditSecret = "audit-redacted-secret-value"
		virtualTok  = "virtual-proxy-token"
	)
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"}
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			switch key {
			case "SOFA_PROXY_URL":
				return proxyURL, true
			case "SOFA_NO_PROXY":
				return noProxy, true
			case "SOFA_AUDIT_TRACE":
				return auditSecret, true
			default:
				return "", false
			}
		},
	}).Resolve(context.Background(), owner, []model.SecretRef{
		{Name: "SOFA_PROXY_URL", Source: "SOFA_PROXY_URL", Scope: model.SecretScopeHarnessEnv},
		{Name: "SOFA_NO_PROXY", Source: "SOFA_NO_PROXY", Scope: model.SecretScopeHarnessEnv},
		{Name: "AUDIT", Source: "SOFA_AUDIT_TRACE", Scope: model.SecretScopeRedactOnly},
	})
	require.NoError(t, err)

	lookup := &executorSecretLookup{
		secrets:      resolved,
		virtualToken: virtualTok,
		providerRefs: map[string]struct{}{"OPENAI_KEY": {}},
	}
	proxyValue, ok := lookup.runtimeLookup("SOFA_PROXY_URL")
	require.True(t, ok)
	assert.Equal(t, proxyURL, proxyValue)
	noProxyValue, ok := lookup.runtimeLookup("SOFA_NO_PROXY")
	require.True(t, ok)
	assert.Equal(t, noProxy, noProxyValue)
	_, ok = lookup.runtimeLookup("AUDIT")
	assert.False(t, ok, "redact_only values must never be exposed to runtime lookup")
	providerValue, ok := lookup.runtimeLookup("OPENAI_KEY")
	require.True(t, ok)
	assert.Equal(t, virtualTok, providerValue, "provider refs must keep virtual-token precedence")

	harnessEnv, err := harnessruntime.MaterializeHarnessEnv(map[string]string{
		"SOFA_PROXY_URL": "SOFA_PROXY_URL",
		"SOFA_NO_PROXY":  "SOFA_NO_PROXY",
	}, lookup.runtimeLookup)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"SOFA_PROXY_URL": proxyURL,
		"SOFA_NO_PROXY":  noProxy,
	}, harnessEnv)

	values := collectSecretValues(resolved, nil)
	runnerCtx := withExecutorRedactor(context.Background(), resolved, nil)
	runnerRedactor := SecretRedactorFromContext(runnerCtx)
	require.NotNil(t, runnerRedactor)
	for _, raw := range []string{proxyURL, noProxy, auditSecret} {
		assert.Contains(t, values, raw)
		assert.NotContains(t, runnerRedactor.Scrub("x="+raw), raw)
	}
	assert.NotNil(t, lookup.secrets.ValuesForScope(nibworker.SecretScopeHarnessEnv))
}

func TestIssue102DeferredHarnessEnvLookupWorksWithNilOverride(t *testing.T) {
	t.Parallel()

	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			switch key {
			case "SOFA_DEFERRED_HARNESS_ENV":
				return "deferred-harness-value", true
			case "SOFA_UNRELATED_HARNESS_ENV":
				return "unrelated-redact-only-value", true
			default:
				return "", false
			}
		},
	}).Resolve(context.Background(), model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "issue102-deferred"}, []model.SecretRef{
		{Name: "SOFA_DEFERRED_HARNESS_ENV", Source: "SOFA_DEFERRED_HARNESS_ENV", Scope: model.SecretScopeHarnessEnv},
		{Name: "SOFA_UNRELATED_HARNESS_ENV", Source: "SOFA_UNRELATED_HARNESS_ENV", Scope: model.SecretScopeRedactOnly},
	})
	require.NoError(t, err)

	lookup := &executorSecretLookup{secrets: resolved}
	require.Nil(t, lookup.override, "this regression exercises nil LookupEnv/override fallback")
	value, ok := lookup.runtimeLookup("SOFA_DEFERRED_HARNESS_ENV")
	require.True(t, ok)
	assert.Equal(t, "deferred-harness-value", value)
	_, ok = lookup.runtimeLookup("SOFA_UNRELATED_HARNESS_ENV")
	assert.False(t, ok, "redact_only refs must stay hidden even when LookupEnv is nil")
}
