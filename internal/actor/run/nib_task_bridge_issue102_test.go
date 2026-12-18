package run

import (
	"context"
	"encoding/json"
	"testing"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

func TestIssue102EffectiveHarnessEnvRefEmittedWhenStaticScanOmitsIt(t *testing.T) {
	t.Parallel()

	workerRaw, err := json.Marshal(workerspec.Config{
		Harness: cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("harness.work"),
			"name":    cty.StringVal("work"),
		}),
	})
	require.NoError(t, err)

	startReq := &node.StartOrResumeReq{
		RunID:    "run-effective-harness-env",
		NodeAddr: "worker.w1",
		Worker:   workerRaw,
		Harnesses: map[string]harnessspec.HarnessConfig{
			"harness.work":   {EnvRefs: map[string]string{"EFFECTIVE": "SOFA_DEFERRED_HARNESS_ENV"}},
			"harness.unused": {EnvRefs: map[string]string{"UNUSED": "SOFA_UNRELATED_HARNESS_ENV"}},
		},
		RequiredEnvKeys: []string{"SOFA_STATIC_ONLY_ENV", "SOFA_UNRELATED_HARNESS_ENV"},
	}
	bridge := NewNibTaskBridge(nil, nil)
	nibReq, err := bridge.buildWorkerNibRequest(1, 1, startReq, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"SOFA_DEFERRED_HARNESS_ENV"}, nibReq.HarnessEnvKeys,
		"only the selected effective harness contributes harness_env refs")

	spec, err := bridge.BuildWorkerTaskSpec(1, 1, startReq)
	require.NoError(t, err)

	scopes := make(map[string]string, len(spec.SecretRefs))
	for _, secretRef := range spec.SecretRefs {
		require.NoError(t, secretRef.Validate())
		scopes[secretRef.Name] = secretRef.Scope
	}
	assert.Equal(t, model.SecretScopeHarnessEnv, scopes["SOFA_DEFERRED_HARNESS_ENV"],
		"an effective selected harness ref must be granted even when the static scan misses the deferred list")
	assert.Equal(t, model.SecretScopeRedactOnly, scopes["SOFA_STATIC_ONLY_ENV"],
		"a scan-only ref must stay redact_only")
	assert.Equal(t, model.SecretScopeRedactOnly, scopes["SOFA_UNRELATED_HARNESS_ENV"],
		"a ref declared by an unselected harness must stay redact_only")

	resolved, err := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			values := map[string]string{
				"SOFA_DEFERRED_HARNESS_ENV":  "authorized-deferred-value",
				"SOFA_STATIC_ONLY_ENV":       "redacted-static-value",
				"SOFA_UNRELATED_HARNESS_ENV": "redacted-unrelated-value",
			}
			value, ok := values[key]
			return value, ok
		},
	}).Resolve(context.Background(), model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "issue102-harness-env"}, spec.SecretRefs)
	require.NoError(t, err)
	harnessEnv := resolved.ValuesForScope(secrets.ScopeHarnessEnv)
	assert.Equal(t, "authorized-deferred-value", harnessEnv["SOFA_DEFERRED_HARNESS_ENV"])
	assert.NotContains(t, harnessEnv, "SOFA_STATIC_ONLY_ENV")
	assert.NotContains(t, harnessEnv, "SOFA_UNRELATED_HARNESS_ENV")
}
