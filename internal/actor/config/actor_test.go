package config_test

import (
	"context"
	"testing"

	configactor "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveForNodeSecretKeys covers the 068 contract: a resolved key is reported as secret iff
// it is flagged IsSecret in ANY of the Run, Namespace or Global buckets, even when a
// higher-precedence scope supplied the winning value.
func TestResolveForNodeSecretKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newTestConfigActor()

	_, err := a.UpsertEntries(ctx, &configactor.UpsertEntriesReq{
		Scope: configactor.ScopeGlobal,
		Entries: []configactor.EntryInput{
			{Name: "PLAIN_GLOBAL", Value: "plain-global", IsSecret: false},
			{Name: "GLOBAL_SECRET", Value: "global-secret-value", IsSecret: true},
			{Name: "SHARED_OVERRIDDEN_BY_NS", Value: "global-secret-value", IsSecret: true},
			{Name: "SHARED_OVERRIDDEN_BY_OVERRIDE", Value: "global-secret-value", IsSecret: true},
			{Name: "MISSING_EVERYWHERE_WITH_OTHER_NAME", Value: "unused", IsSecret: false},
		},
	})
	require.NoError(t, err)

	_, err = a.UpsertEntries(ctx, &configactor.UpsertEntriesReq{
		Scope:     configactor.ScopeNamespace,
		Namespace: "proj-a",
		Entries: []configactor.EntryInput{
			{Name: "NS_SECRET", Value: "ns-secret-value", IsSecret: true},
			{Name: "SHARED_OVERRIDDEN_BY_NS", Value: "plain-ns-value", IsSecret: false},
		},
	})
	require.NoError(t, err)

	_, err = a.UpsertEntries(ctx, &configactor.UpsertEntriesReq{
		Scope: configactor.ScopeRun,
		RunID: "run-1",
		Entries: []configactor.EntryInput{
			{Name: "RUN_SECRET", Value: "run-secret-value", IsSecret: true},
		},
	})
	require.NoError(t, err)

	resp, err := a.ResolveForNode(ctx, &configactor.ResolveForNodeReq{
		Namespace: "proj-a",
		RunID:     "run-1",
		RunOverrides: map[string]string{
			"SHARED_OVERRIDDEN_BY_OVERRIDE": "override-wins",
			"OVERRIDE_ONLY":                 "ephemeral-plain",
		},
		Keys: []string{
			"PLAIN_GLOBAL",
			"GLOBAL_SECRET",
			"NS_SECRET",
			"RUN_SECRET",
			"SHARED_OVERRIDDEN_BY_NS",
			"SHARED_OVERRIDDEN_BY_OVERRIDE",
			"OVERRIDE_ONLY",
			"MISSING_KEY",
			// Duplicated request: the secret entry must appear once, in order.
			"GLOBAL_SECRET",
		},
	})
	require.NoError(t, err)

	assert.Equal(t, map[string]string{
		"PLAIN_GLOBAL":                  "plain-global",
		"GLOBAL_SECRET":                 "global-secret-value",
		"NS_SECRET":                     "ns-secret-value",
		"RUN_SECRET":                    "run-secret-value",
		"SHARED_OVERRIDDEN_BY_NS":       "plain-ns-value",
		"SHARED_OVERRIDDEN_BY_OVERRIDE": "override-wins",
		"OVERRIDE_ONLY":                 "ephemeral-plain",
	}, resp.Values, "Values must stay byte-identical to the pre-068 contract")
	assert.Equal(t, []string{"MISSING_KEY"}, resp.MissingKeys)

	assert.Equal(t, []string{
		"GLOBAL_SECRET",
		"NS_SECRET",
		"RUN_SECRET",
		"SHARED_OVERRIDDEN_BY_NS",
		"SHARED_OVERRIDDEN_BY_OVERRIDE",
	}, resp.SecretKeys)
}

// TestResolveForNodeSecretKeysEmptyWhenNoSecrets keeps SecretKeys empty for plain configs.
func TestResolveForNodeSecretKeysEmptyWhenNoSecrets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newTestConfigActor()

	_, err := a.UpsertEntries(ctx, &configactor.UpsertEntriesReq{
		Scope:   configactor.ScopeGlobal,
		Entries: []configactor.EntryInput{{Name: "PLAIN", Value: "plain-value", IsSecret: false}},
	})
	require.NoError(t, err)

	resp, err := a.ResolveForNode(ctx, &configactor.ResolveForNodeReq{Keys: []string{"PLAIN", "NOPE"}})
	require.NoError(t, err)
	assert.Empty(t, resp.SecretKeys)
	assert.Equal(t, map[string]string{"PLAIN": "plain-value"}, resp.Values)
	assert.Equal(t, []string{"NOPE"}, resp.MissingKeys)
}
