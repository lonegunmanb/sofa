package secrets_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQC105OversizedStrictStreamSecretNeverLeaksAcrossWindowBoundary(t *testing.T) {
	t.Parallel()

	largeSecret := "HEAD-" + strings.Repeat("S", 12000) + "-TAIL"
	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_OVERSIZED_SECRET" {
				return largeSecret, true
			}
			return "", false
		},
	}).Resolve(context.Background(), model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "qc105-oversized"}, []model.SecretRef{{
		Name:   "oversized",
		Scope:  executor.SecretScopeRedactOnly,
		Source: "SOFA_OVERSIZED_SECRET",
	}})
	require.NoError(t, err)
	defer resolved.Clear()

	var out strings.Builder
	var pending []byte
	for offset := 0; offset < len(largeSecret); offset += 1009 {
		end := offset + 1009
		if end > len(largeSecret) {
			end = len(largeSecret)
		}
		pending = append(pending, largeSecret[offset:end]...)
		emitted, rest := resolved.ScrubStreamPrefixStrict(pending)
		out.WriteString(emitted)
		pending = append([]byte(nil), rest...)
	}
	out.WriteString(resolved.ScrubStrict(string(pending)))

	got := out.String()
	assert.NotContains(t, got, "HEAD-")
	assert.NotContains(t, got, "-TAIL")
	assert.NotContains(t, got, strings.Repeat("S", 64))
	assert.Contains(t, got, redact.Placeholder)
}

func TestQC105ScrubJSONStrictlyScrubsShortCredentialValues(t *testing.T) {
	t.Parallel()

	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_SHORT_DIARY_SECRET" {
				return "q9", true
			}
			return "", false
		},
	}).Resolve(context.Background(), model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "qc105-json"}, []model.SecretRef{{
		Name:   "short",
		Scope:  executor.SecretScopeRedactOnly,
		Source: "SOFA_SHORT_DIARY_SECRET",
	}})
	require.NoError(t, err)
	defer resolved.Clear()

	scrubbed := resolved.ScrubJSON([]byte(`{"diary":{"completed":["inline q9 done"]}}`))
	require.True(t, json.Valid(scrubbed), "scrubbed checkpoint JSON must stay valid: %s", scrubbed)
	assert.NotContains(t, string(scrubbed), "q9")
	assert.Contains(t, string(scrubbed), redact.Placeholder)
}
