package secrets_test

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostResolverHarnessEnvScopeAuthorizationAndRedaction(t *testing.T) {
	t.Parallel()

	const (
		proxyURL = "http://user:proxy-secret-value@127.0.0.1:8080"
		noProxy  = "no-proxy-secret-value"
		audit    = "audit-redacted-secret-value"
	)
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"}
	refs := []model.SecretRef{
		{Name: "SOFA_PROXY_URL", Source: "SOFA_PROXY_URL", Scope: model.SecretScopeHarnessEnv},
		{Name: "SOFA_NO_PROXY", Source: "SOFA_NO_PROXY", Scope: model.SecretScopeHarnessEnv},
		{Name: "AUDIT", Source: "SOFA_AUDIT_TRACE", Scope: model.SecretScopeRedactOnly},
	}
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: envLookup(map[string]string{
			"SOFA_PROXY_URL":   proxyURL,
			"SOFA_NO_PROXY":    noProxy,
			"SOFA_AUDIT_TRACE": audit,
		}),
	})

	resolved, err := resolver.Resolve(context.Background(), owner, refs)
	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, map[string]string{
		"SOFA_PROXY_URL": proxyURL,
		"SOFA_NO_PROXY":  noProxy,
	}, resolved.ValuesForScope(secrets.ScopeHarnessEnv))
	assert.Nil(t, resolved.ValuesForScope(secrets.ScopeRedactOnly),
		"redact_only must never be exposed through ValuesForScope")
	assert.Nil(t, resolved.ValuesForScope("unknown"))

	scrubbed := resolved.Scrub("proxy=" + proxyURL + " no_proxy=" + noProxy + " audit=" + audit)
	assert.NotContains(t, scrubbed, proxyURL)
	assert.NotContains(t, scrubbed, noProxy)
	assert.NotContains(t, scrubbed, audit)

	crossOwner := model.OwnerRef{Namespace: "ext", Kind: "ext.unit", ID: "run-1"}
	_, err = resolver.Resolve(context.Background(), crossOwner, refs[:1])
	require.Error(t, err)
	assert.ErrorIs(t, err, secrets.ErrOwnerUnauthorized)
}
