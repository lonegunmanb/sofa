package secrets_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func envLookup(values map[string]string) secrets.LookupFunc {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func TestHostResolverResolvesOnlyAuthorizedScopesInMemory(t *testing.T) {
	t.Parallel()

	const (
		llmSecret   = "sk-live-llm-0123456789abcdef"
		gitSecret   = "ghp_git0123456789abcdef"
		auditSecret = "audit-redact-9876543210"
	)
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"}
	refs := []model.SecretRef{
		{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy},
		{Name: "git", Source: "SOFA_GIT_TOKEN", Scope: model.SecretScopeGitCredHelper},
		{Name: "audit", Source: "SOFA_AUDIT_TRACE", Scope: model.SecretScopeRedactOnly},
	}
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: envLookup(map[string]string{
			"SOFA_LLM_KEY":     llmSecret,
			"SOFA_GIT_TOKEN":   gitSecret,
			"SOFA_AUDIT_TRACE": auditSecret,
		}),
	})

	resolved, err := resolver.Resolve(context.Background(), owner, refs)
	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, map[string]string{"llm": llmSecret}, resolved.ValuesForScope(secrets.ScopeLLMProxy))
	assert.Equal(t, map[string]string{"git": gitSecret}, resolved.ValuesForScope(secrets.ScopeGitCredHelper))
	assert.Nil(t, resolved.ValuesForScope(secrets.ScopeRedactOnly), "redact_only values must never be exposed")
	assert.Nil(t, resolved.ValuesForScope("unknown"))

	scrubbed := resolved.Scrub("llm=" + llmSecret + " git=" + gitSecret + " audit=" + auditSecret)
	assert.NotContains(t, scrubbed, llmSecret)
	assert.NotContains(t, scrubbed, gitSecret)
	assert.NotContains(t, scrubbed, auditSecret)
	assert.Equal(t, 3, strings.Count(scrubbed, redact.Placeholder))

	resolved.Clear()
	assert.Nil(t, resolved.ValuesForScope(secrets.ScopeLLMProxy))
	assert.Equal(t, llmSecret, resolved.Scrub(llmSecret), "Clear must drop the task redactor references")
}

func TestHostResolverEmptyRefsNeedsNoOwnerOrHostLookup(t *testing.T) {
	t.Parallel()

	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(string) (string, bool) {
			t.Fatal("empty SecretRefs must not query the host secret source")
			return "", false
		},
	})
	resolved, err := resolver.Resolve(context.Background(), model.OwnerRef{}, nil)
	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, "plain text", resolved.Scrub("plain text"))
}

func TestResolvedSecretsScrubStrictRedactsShortAcceptedValues(t *testing.T) {
	t.Parallel()

	const (
		oneByte    = "q"
		twoBytes   = "z9"
		threeBytes = "x7k"
		fourBytes  = "abcd"
		extraShort = "m"
	)
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: envLookup(map[string]string{
			"SOFA_ONE":        oneByte,
			"SOFA_TWO":        twoBytes,
			"SOFA_THREE":      threeBytes,
			"SOFA_FOUR":       fourBytes,
			"SOFA_REDACT_KEY": "r4v",
		}),
	}).Resolve(context.Background(),
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-short-secret"},
		[]model.SecretRef{
			{Name: "one", Source: "SOFA_ONE", Scope: model.SecretScopeHarnessEnv},
			{Name: "two", Source: "SOFA_TWO", Scope: model.SecretScopeHarnessEnv},
			{Name: "three", Source: "SOFA_THREE", Scope: model.SecretScopeHarnessEnv},
			{Name: "four", Source: "SOFA_FOUR", Scope: model.SecretScopeRedactOnly},
			{Name: "redact", Source: "SOFA_REDACT_KEY", Scope: model.SecretScopeRedactOnly},
		},
	)
	require.NoError(t, err)

	message := "diag " + oneByte + " " + twoBytes + " " + threeBytes + " " + fourBytes + " r4v"
	normal := resolved.Scrub(message)
	assert.Contains(t, normal, oneByte, "normal stream redaction keeps the min-four-byte readability guard")
	assert.Contains(t, normal, twoBytes)
	assert.Contains(t, normal, threeBytes)
	assert.NotContains(t, normal, fourBytes)
	assert.Contains(t, normal, "r4v", "three-byte accepted values stay untouched by normal redaction")

	strict := resolved.ScrubStrict(message)
	for _, raw := range []string{oneByte, twoBytes, threeBytes, fourBytes, "r4v"} {
		assert.NotContains(t, strict, raw)
	}
	assert.Equal(t, strict, resolved.ScrubStrict(strict), "strict scrubbing must preserve existing placeholders")

	resolved.AddRedactionValues([]string{extraShort})
	withExtra := resolved.ScrubStrict("extra " + extraShort + " value")
	assert.NotContains(t, withExtra, extraShort)
	assert.Equal(t, withExtra, resolved.ScrubStrict(withExtra))
}

func TestHostResolverRejectsOutOfBoundsOwnerAndScope(t *testing.T) {
	t.Parallel()

	const rawSecret = "sk-live-raw-secret-value-123456"
	validOwner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"}
	validRef := model.SecretRef{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}
	envValues := map[string]string{
		"SOFA_LLM_KEY":   rawSecret,
		"SOFA_EMPTY_KEY": "   ",
		"R42_LLM_KEY":    "r42-secret-value",
	}

	cases := []struct {
		name     string
		config   secrets.PolicyConfig
		owner    model.OwnerRef
		refs     []model.SecretRef
		wantCode secrets.ErrorCode
		wantErr  error
	}{
		{
			name:     "missing owner namespace",
			owner:    model.OwnerRef{Kind: "sofa.node", ID: "run-1"},
			refs:     []model.SecretRef{validRef},
			wantCode: secrets.CodeInvalidOwner,
			wantErr:  secrets.ErrInvalidOwner,
		},
		{
			name:     "missing owner kind",
			owner:    model.OwnerRef{Namespace: "sofa", ID: "run-1"},
			refs:     []model.SecretRef{validRef},
			wantCode: secrets.CodeInvalidOwner,
			wantErr:  secrets.ErrInvalidOwner,
		},
		{
			name:     "missing owner id",
			owner:    model.OwnerRef{Namespace: "sofa", Kind: "sofa.node"},
			refs:     []model.SecretRef{validRef},
			wantCode: secrets.CodeInvalidOwner,
			wantErr:  secrets.ErrInvalidOwner,
		},
		{
			name:     "cross namespace source",
			owner:    model.OwnerRef{Namespace: "ext", Kind: "ext.unit", ID: "run-1"},
			refs:     []model.SecretRef{validRef},
			wantCode: secrets.CodeOwnerUnauthorized,
			wantErr:  secrets.ErrOwnerUnauthorized,
		},
		{
			name:     "disallowed namespace",
			config:   secrets.PolicyConfig{AllowedNamespaces: []string{"sofa"}},
			owner:    model.OwnerRef{Namespace: "r42", Kind: "r42.unit", ID: "run-1"},
			refs:     []model.SecretRef{{Name: "llm", Source: "R42_LLM_KEY", Scope: model.SecretScopeLLMProxy}},
			wantCode: secrets.CodeOwnerUnauthorized,
			wantErr:  secrets.ErrOwnerUnauthorized,
		},
		{
			name:     "unknown scope",
			owner:    validOwner,
			refs:     []model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: "admin"}},
			wantCode: secrets.CodeScopeUnauthorized,
			wantErr:  secrets.ErrScopeUnauthorized,
		},
		{
			name:     "empty scope",
			owner:    validOwner,
			refs:     []model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: ""}},
			wantCode: secrets.CodeInvalidRef,
			wantErr:  secrets.ErrInvalidRef,
		},
		{
			name:     "inline plaintext source",
			owner:    validOwner,
			refs:     []model.SecretRef{{Name: "llm", Source: rawSecret, Scope: model.SecretScopeLLMProxy}},
			wantCode: secrets.CodeInvalidRef,
			wantErr:  secrets.ErrInvalidRef,
		},
		{
			name:     "inline plaintext name",
			owner:    validOwner,
			refs:     []model.SecretRef{{Name: "ghp_rawsecret123456", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}},
			wantCode: secrets.CodeInvalidRef,
			wantErr:  secrets.ErrInvalidRef,
		},
		{
			name:     "missing host source",
			owner:    validOwner,
			refs:     []model.SecretRef{{Name: "llm", Source: "SOFA_MISSING_KEY", Scope: model.SecretScopeLLMProxy}},
			wantCode: secrets.CodeSourceMissing,
			wantErr:  secrets.ErrSourceMissing,
		},
		{
			name:     "empty host source",
			owner:    validOwner,
			refs:     []model.SecretRef{{Name: "llm", Source: "SOFA_EMPTY_KEY", Scope: model.SecretScopeLLMProxy}},
			wantCode: secrets.CodeSourceEmpty,
			wantErr:  secrets.ErrSourceEmpty,
		},
		{
			name:  "duplicate logical names",
			owner: validOwner,
			refs: []model.SecretRef{
				validRef,
				{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeRedactOnly},
			},
			wantCode: secrets.CodeInvalidRef,
			wantErr:  secrets.ErrInvalidRef,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			policy := secrets.NewNamespacePolicy(tc.config)
			resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
				LookupEnv:  envLookup(envValues),
				Authorizer: policy,
			})
			resolved, err := resolver.Resolve(context.Background(), tc.owner, tc.refs)
			require.Error(t, err)
			assert.Nil(t, resolved)
			assert.ErrorIs(t, err, tc.wantErr)

			var resolveErr *secrets.ResolveError
			require.True(t, errors.As(err, &resolveErr))
			assert.Equal(t, tc.wantCode, resolveErr.Code)
			assert.NotContains(t, err.Error(), rawSecret, "structured errors must never echo secret values")
			assert.NotContains(t, err.Error(), "r42-secret-value")
		})
	}
}

func TestNamespacePolicySharedSourcesAndPrefixNormalization(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "MY_ORG_", secrets.NamespaceSourcePrefix("my-org"))
	assert.Equal(t, "R42_", secrets.NamespaceSourcePrefix("r42"))

	policy := secrets.NewNamespacePolicy(secrets.PolicyConfig{
		AllowedNamespaces: []string{"sofa"},
		SharedSources:     []string{"SHARED_TOKEN"},
	})
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"}
	require.NoError(t, policy.Authorize(owner, model.SecretRef{
		Name: "shared", Source: "SHARED_TOKEN", Scope: model.SecretScopeLLMProxy,
	}))

	err := policy.Authorize(owner, model.SecretRef{
		Name: "other", Source: "OTHER_TOKEN", Scope: model.SecretScopeLLMProxy,
	})
	require.ErrorIs(t, err, secrets.ErrOwnerUnauthorized)
}

func TestHostResolverResolvesHostHelperScopeAndRedacts(t *testing.T) {
	t.Parallel()

	const (
		hostHelperSecret = "host-helper-secret-0123456789"
		auditSecret      = "audit-redact-9876543210"
	)
	require.Equal(t, model.SecretScopeHostHelper, secrets.ScopeHostHelper)
	require.True(t, secrets.IsKnownScope(secrets.ScopeHostHelper))

	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: envLookup(map[string]string{
			"SOFA_HOST_HELPER_TOKEN": hostHelperSecret,
			"SOFA_AUDIT_TOKEN":       auditSecret,
		}),
	})
	resolved, err := resolver.Resolve(context.Background(),
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-host-helper"},
		[]model.SecretRef{
			{Name: "host", Source: "SOFA_HOST_HELPER_TOKEN", Scope: model.SecretScopeHostHelper},
			{Name: "audit", Source: "SOFA_AUDIT_TOKEN", Scope: model.SecretScopeRedactOnly},
		},
	)
	require.NoError(t, err)
	require.NotNil(t, resolved)

	assert.Equal(t, map[string]string{"host": hostHelperSecret}, resolved.ValuesForScope(secrets.ScopeHostHelper))
	assert.Nil(t, resolved.ValuesForScope(secrets.ScopeRedactOnly), "redact_only values must never be exposed")
	assert.Nil(t, resolved.ValuesForScope("host_helper_admin"), "unknown scopes must never expose values")

	redactionValues := resolved.RedactionValues()
	assert.Contains(t, redactionValues, hostHelperSecret)
	assert.Contains(t, redactionValues, auditSecret)

	scrubbed := resolved.Scrub("host=" + hostHelperSecret + " audit=" + auditSecret)
	assert.NotContains(t, scrubbed, hostHelperSecret)
	assert.NotContains(t, scrubbed, auditSecret)
	assert.Equal(t, 2, strings.Count(scrubbed, redact.Placeholder))

	strict := resolved.ScrubStrict("host=" + hostHelperSecret + " audit=" + auditSecret)
	assert.NotContains(t, strict, hostHelperSecret)
	assert.NotContains(t, strict, auditSecret)
	assert.Equal(t, 2, strings.Count(strict, redact.Placeholder))
}

func TestNamespacePolicyHostHelperBlocksCrossNamespaceAndAllowsSharedSources(t *testing.T) {
	t.Parallel()

	const (
		sofaSecret   = "sofa-helper-secret-0123456789"
		otherSecret  = "other-helper-secret-0123456789"
		sharedSecret = "shared-helper-secret-0123456789"
	)
	policy := secrets.NewNamespacePolicy(secrets.PolicyConfig{
		AllowedNamespaces: []string{"sofa"},
		SharedSources:     []string{"SHARED_HELPER_TOKEN"},
	})
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: envLookup(map[string]string{
			"SOFA_HELPER_TOKEN":   sofaSecret,
			"OTHER_HELPER_TOKEN":  otherSecret,
			"SHARED_HELPER_TOKEN": sharedSecret,
		}),
		Authorizer: policy,
	})
	sofaOwner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"}
	otherOwner := model.OwnerRef{Namespace: "other", Kind: "other.unit", ID: "run-2"}

	resolved, err := resolver.Resolve(context.Background(), sofaOwner, []model.SecretRef{
		{Name: "own", Source: "SOFA_HELPER_TOKEN", Scope: model.SecretScopeHostHelper},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"own": sofaSecret}, resolved.ValuesForScope(secrets.ScopeHostHelper))

	_, err = resolver.Resolve(context.Background(), sofaOwner, []model.SecretRef{
		{Name: "other", Source: "OTHER_HELPER_TOKEN", Scope: model.SecretScopeHostHelper},
	})
	require.ErrorIs(t, err, secrets.ErrOwnerUnauthorized)

	resolved, err = resolver.Resolve(context.Background(), sofaOwner, []model.SecretRef{
		{Name: "shared", Source: "SHARED_HELPER_TOKEN", Scope: model.SecretScopeHostHelper},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"shared": sharedSecret}, resolved.ValuesForScope(secrets.ScopeHostHelper))

	_, err = resolver.Resolve(context.Background(), otherOwner, []model.SecretRef{
		{Name: "shared", Source: "SHARED_HELPER_TOKEN", Scope: model.SecretScopeHostHelper},
	})
	require.ErrorIs(t, err, secrets.ErrOwnerUnauthorized, "shared sources must not bypass AllowedNamespaces")
}

func TestResolvedSecretsScrubsSecretSplitAcross8KiBBoundary(t *testing.T) {
	t.Parallel()

	require.Equal(t, 8<<10, secrets.StreamWindowBytes)
	const secret = "sk-live-boundary-0123456789ABCDEFGHIJ"
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: envLookup(map[string]string{"SOFA_LLM_KEY": secret}),
	})
	resolved, err := resolver.Resolve(context.Background(),
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
		[]model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}},
	)
	require.NoError(t, err)

	// Place the secret so its midpoint is the exact 8 KiB buffer boundary.
	prefixLen := secrets.StreamWindowBytes - len(secret)/2
	stream := strings.Repeat("a", prefixLen) + secret + "\ntail\n"

	scrubber := resolved.Stream()
	var emitted strings.Builder
	for _, chunk := range splitAt8KiB(stream) {
		emitted.WriteString(scrubber.Write([]byte(chunk)))
	}
	emitted.WriteString(scrubber.Flush())

	out := emitted.String()
	assert.NotContains(t, out, secret)
	assert.NotContains(t, out, secret[:12])
	assert.NotContains(t, out, secret[len(secret)-12:])
	assert.Equal(t, 1, strings.Count(out, redact.Placeholder))
	assert.True(t, strings.HasSuffix(out, "\ntail\n"))

	first := stream[:secrets.StreamWindowBytes]
	second := stream[secrets.StreamWindowBytes:]
	out1, rest := resolved.ScrubStreamChunk([]byte(first))
	out2, rest2 := resolved.ScrubStreamChunk(append(append([]byte(nil), rest...), second...))
	combined := out1 + out2 + resolved.Scrub(string(rest2))
	assert.NotContains(t, combined, secret)
	assert.NotContains(t, combined, secret[:12])
	assert.Equal(t, 1, strings.Count(combined, redact.Placeholder))
}

func splitAt8KiB(stream string) []string {
	boundary := secrets.StreamWindowBytes
	if len(stream) <= boundary {
		return []string{stream}
	}
	return []string{stream[:boundary], stream[boundary : boundary+3], stream[boundary+3:]}
}

func TestResolvedSecretsScrubsJSONEscapedSecrets(t *testing.T) {
	t.Parallel()

	const secret = "sk-live-\"quoted\"\\slash-0123456789"
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: envLookup(map[string]string{"SOFA_LLM_KEY": secret}),
	})
	resolved, err := resolver.Resolve(context.Background(),
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
		[]model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}},
	)
	require.NoError(t, err)

	payload, err := json.Marshal(map[string]any{
		"message": "token=" + secret,
		"nested":  []any{secret, 42},
	})
	require.NoError(t, err)
	scrubbed := resolved.ScrubJSON(payload)
	assert.True(t, json.Valid(scrubbed))
	assert.NotContains(t, string(scrubbed), "quoted")
	assert.NotContains(t, string(scrubbed), "slash")
	assert.Contains(t, string(scrubbed), redact.Placeholder)

	raw := resolved.ScrubJSON([]byte("plain " + secret))
	assert.NotContains(t, string(raw), "quoted")
	assert.Contains(t, string(raw), redact.Placeholder)
	assert.Empty(t, resolved.ScrubJSON(nil))
}

func TestResolvedSecretsLeaveProcessEnvironmentAndEventsClean(t *testing.T) {
	t.Parallel()

	const secret = "sk-live-env-zero-leak-123456"
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: envLookup(map[string]string{"SOFA_LLM_KEY": secret}),
	})
	resolved, err := resolver.Resolve(context.Background(),
		model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1"},
		[]model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: model.SecretScopeLLMProxy}},
	)
	require.NoError(t, err)

	for _, entry := range os.Environ() {
		assert.NotContains(t, entry, secret, "resolution must never inject values into the process environment")
	}
	eventPayload := []byte(`{"type":"tool_output","message":"` + secret + `"}`)
	scrubbed := resolved.ScrubJSON(eventPayload)
	assert.NotContains(t, string(scrubbed), secret)
	assert.Contains(t, string(scrubbed), redact.Placeholder)
}
