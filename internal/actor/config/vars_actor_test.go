package config_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	configactor "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Var builds one Input Variable upsert item.
func Var(name, value string, sensitive bool) configactor.VarInput {
	return configactor.VarInput{Name: name, Value: json.RawMessage(value), Sensitive: sensitive}
}

func TestVarsStoreIsolatedFromEnvSecretStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newTestConfigActor()

	_, err := a.UpsertEntries(ctx, &configactor.UpsertEntriesReq{
		Scope:   configactor.ScopeGlobal,
		Entries: []configactor.EntryInput{{Name: "repo_url", Value: "env-val"}},
	})
	require.NoError(t, err)

	_, err = a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeGlobal,
		Entries: []configactor.VarInput{Var("repo_url", `"hcl-val"`, false)},
	})
	require.NoError(t, err, "same name in a different store must not conflict")

	meta, err := a.ListMetadata(ctx, &configactor.ListMetadataReq{Scope: configactor.ScopeGlobal})
	require.NoError(t, err)
	require.Len(t, meta.Envs, 1)
	assert.Equal(t, "repo_url", meta.Envs[0].Name)
	assert.Equal(t, "env-val", meta.Envs[0].Value)
	assert.Empty(t, meta.Secrets)

	vars, err := a.ListVars(ctx, &configactor.ListVarsReq{Scope: configactor.ScopeGlobal})
	require.NoError(t, err)
	require.Len(t, vars.Vars, 1)
	assert.Equal(t, "repo_url", vars.Vars[0].Name)
	assert.JSONEq(t, `"hcl-val"`, string(vars.Vars[0].Value))

	// Overwriting the variable must not touch the Env entry, and vice versa.
	_, err = a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeGlobal,
		Entries: []configactor.VarInput{Var("repo_url", `"hcl-val-2"`, false)},
	})
	require.NoError(t, err)
	_, err = a.UpsertEntries(ctx, &configactor.UpsertEntriesReq{
		Scope:   configactor.ScopeGlobal,
		Entries: []configactor.EntryInput{{Name: "repo_url", Value: "env-val-2"}},
	})
	require.NoError(t, err)

	meta, err = a.ListMetadata(ctx, &configactor.ListMetadataReq{Scope: configactor.ScopeGlobal})
	require.NoError(t, err)
	require.Len(t, meta.Envs, 1)
	assert.Equal(t, "env-val-2", meta.Envs[0].Value)

	vars, err = a.ListVars(ctx, &configactor.ListVarsReq{Scope: configactor.ScopeGlobal})
	require.NoError(t, err)
	require.Len(t, vars.Vars, 1)
	assert.JSONEq(t, `"hcl-val-2"`, string(vars.Vars[0].Value))
}

func TestListVarsNeverReturnsSensitivePlaintextOrLength(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newTestConfigActor()

	_, err := a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope: configactor.ScopeGlobal,
		Entries: []configactor.VarInput{
			Var("work_api_key", `"sk-live-9876543210abcdef"`, true),
			Var("auth_cfg", `{"token":"secret-xyz"}`, true),
			Var("safe_name", `"plain"`, false),
		},
	})
	require.NoError(t, err)

	resp, err := a.ListVars(ctx, &configactor.ListVarsReq{Scope: configactor.ScopeGlobal})
	require.NoError(t, err)
	require.Len(t, resp.Vars, 3)

	raw, err := json.Marshal(resp)
	require.NoError(t, err)
	serialized := string(raw)

	assert.NotContains(t, serialized, "sk-live")
	assert.NotContains(t, serialized, "secret-xyz")
	assert.NotContains(t, serialized, "9876543210abcdef")
	assert.NotContains(t, serialized, `"length"`)
	assert.NotContains(t, serialized, `"size"`)
	assert.NotContains(t, serialized, "<sensitive>")

	byName := make(map[string]configactor.VarEntryView, len(resp.Vars))
	for _, view := range resp.Vars {
		byName[view.Name] = view
	}

	for _, name := range []string{"work_api_key", "auth_cfg"} {
		view := byName[name]
		assert.True(t, view.Sensitive, name)
		assert.True(t, view.IsSet, name)
		assert.Nil(t, view.Value, "sensitive entry %q must not carry a value", name)
	}
	assert.JSONEq(t, `"plain"`, string(byName["safe_name"].Value))

	// Structural check: the sensitive entries must have no "value" key at all, and no
	// numeric length field either.
	var decoded map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &decoded))
	var entries []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(decoded["vars"], &entries))
	for _, entry := range entries {
		var name string
		require.NoError(t, json.Unmarshal(entry["name"], &name))
		if name != "safe_name" {
			_, hasValue := entry["value"]
			assert.False(t, hasValue, "entry %q must omit the value key", name)
			for _, field := range entry {
				var num json.Number
				assert.Error(t, json.Unmarshal(field, &num), "entry %q must not expose numeric metadata", name)
			}
		}
	}
}

func TestVarsSensitivityDowngradeBlockedInSameScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newTestConfigActor()

	_, err := a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeGlobal,
		Entries: []configactor.VarInput{Var("token", `"s1"`, true)},
	})
	require.NoError(t, err)

	_, err = a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeGlobal,
		Entries: []configactor.VarInput{Var("token", `"plain"`, false)},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, configactor.ErrKindConflict), gotErr(err))

	// Same-sensitivity overwrite stays allowed.
	_, err = a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeGlobal,
		Entries: []configactor.VarInput{Var("token", `"s2"`, true)},
	})
	require.NoError(t, err)

	del, err := a.DeleteVar(ctx, &configactor.DeleteVarReq{Scope: configactor.ScopeGlobal, Name: "token"})
	require.NoError(t, err)
	assert.True(t, del.Deleted)

	_, err = a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeGlobal,
		Entries: []configactor.VarInput{Var("token", `"plain"`, false)},
	})
	require.NoError(t, err)

	// Upgrading false -> true is always allowed.
	_, err = a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeGlobal,
		Entries: []configactor.VarInput{Var("token", `"secret-again"`, true)},
	})
	require.NoError(t, err)

	resp, err := a.ListVars(ctx, &configactor.ListVarsReq{Scope: configactor.ScopeGlobal})
	require.NoError(t, err)
	require.Len(t, resp.Vars, 1)
	assert.True(t, resp.Vars[0].Sensitive)
	assert.Nil(t, resp.Vars[0].Value)
}

func TestResolveVarsForPlanPrecedenceAndStickySensitivity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newTestConfigActor()

	_, err := a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope: configactor.ScopeGlobal,
		Entries: []configactor.VarInput{
			Var("a", `"g"`, false),
			Var("secret_k", `"g-sec"`, true),
		},
	})
	require.NoError(t, err)

	_, err = a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:     configactor.ScopeNamespace,
		Namespace: "dev",
		Entries: []configactor.VarInput{
			Var("a", `"ns"`, false),
			Var("b", `42`, false),
		},
	})
	require.NoError(t, err)

	_, err = a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeRun,
		RunID:   "r1",
		Entries: []configactor.VarInput{Var("b", `99`, false)},
	})
	require.NoError(t, err)

	resolved, err := a.ResolveVarsForPlan(ctx, &configactor.ResolveVarsForPlanReq{
		Namespace: "dev",
		RunID:     "r1",
	})
	require.NoError(t, err)

	assert.JSONEq(t, `"ns"`, string(resolved.Values["a"]))
	assert.JSONEq(t, `99`, string(resolved.Values["b"]))
	assert.JSONEq(t, `"g-sec"`, string(resolved.Values["secret_k"]))
	assert.Len(t, resolved.Values, 3)

	assert.Equal(t, configactor.ScopeNamespace, resolved.SourceScopes["a"])
	assert.Equal(t, configactor.ScopeRun, resolved.SourceScopes["b"])
	assert.Equal(t, configactor.ScopeGlobal, resolved.SourceScopes["secret_k"])

	assert.Equal(t, []string{"secret_k"}, resolved.SensitiveNames)

	_, err = a.DeleteRunScope(ctx, &configactor.DeleteRunScopeReq{RunID: "r1"})
	require.NoError(t, err)

	runVars, err := a.ListVars(ctx, &configactor.ListVarsReq{Scope: configactor.ScopeRun, RunID: "r1"})
	require.NoError(t, err)
	assert.Empty(t, runVars.Vars)
}

func TestUpsertVarsRejectsInvalidNameAndJSON(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newTestConfigActor()

	for _, name := range []string{"", "1abc", "bad-name", "with space"} {
		_, err := a.UpsertVars(ctx, &configactor.UpsertVarsReq{
			Scope:   configactor.ScopeGlobal,
			Entries: []configactor.VarInput{Var(name, `"x"`, false)},
		})
		require.Error(t, err, name)
		assert.True(t, errors.Is(err, configactor.ErrInvalidKeyName), "name %q: %s", name, gotErr(err))
	}

	for _, value := range []string{"", "   ", "{", "not-json", `"unterminated`} {
		_, err := a.UpsertVars(ctx, &configactor.UpsertVarsReq{
			Scope:   configactor.ScopeGlobal,
			Entries: []configactor.VarInput{Var("ok_name", value, false)},
		})
		require.Error(t, err, "value %q", value)
		assert.True(t, errors.Is(err, configactor.ErrInvalidVarValue), "value %q: %s", value, gotErr(err))
		assert.NotContains(t, err.Error(), "not-json", "error must not echo the rejected value")
	}

	// Deterministic order for the response assertion.
	entries := []configactor.VarInput{
		Var("str_var", `  "main"  `, false),
		Var("num_var", `6`, false),
		Var("bool_var", ` true `, false),
		Var("list_var", `["a","b"]`, false),
		Var("object_var", `{ "a" : [1, 2], "b": null }`, false),
	}

	resp, err := a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeGlobal,
		Entries: entries,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"bool_var", "list_var", "num_var", "object_var", "str_var"}, resp.Updated)

	vars, err := a.ListVars(ctx, &configactor.ListVarsReq{Scope: configactor.ScopeGlobal})
	require.NoError(t, err)
	require.Len(t, vars.Vars, 5)
	expected := map[string]string{
		"str_var":    `"main"`,
		"num_var":    `6`,
		"bool_var":   `true`,
		"list_var":   `["a","b"]`,
		"object_var": `{"a":[1,2],"b":null}`,
	}
	for _, view := range vars.Vars {
		assert.Equal(t, expected[view.Name], string(view.Value), view.Name)
	}
	assert.Equal(t, []string{"bool_var", "list_var", "num_var", "object_var", "str_var"}, names(vars.Vars))
}

func TestDeleteVarScopedIndependence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newTestConfigActor()

	_, err := a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeGlobal,
		Entries: []configactor.VarInput{Var("shared", `"g"`, false)},
	})
	require.NoError(t, err)
	_, err = a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:     configactor.ScopeNamespace,
		Namespace: "dev",
		Entries:   []configactor.VarInput{Var("shared", `"ns"`, false)},
	})
	require.NoError(t, err)
	_, err = a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeRun,
		RunID:   "r1",
		Entries: []configactor.VarInput{Var("shared", `"r"`, false)},
	})
	require.NoError(t, err)

	del, err := a.DeleteVar(ctx, &configactor.DeleteVarReq{Scope: configactor.ScopeGlobal, Name: "shared"})
	require.NoError(t, err)
	assert.True(t, del.Deleted)

	globalVars, err := a.ListVars(ctx, &configactor.ListVarsReq{Scope: configactor.ScopeGlobal})
	require.NoError(t, err)
	assert.Empty(t, globalVars.Vars)

	nsVars, err := a.ListVars(ctx, &configactor.ListVarsReq{Scope: configactor.ScopeNamespace, Namespace: "dev"})
	require.NoError(t, err)
	require.Len(t, nsVars.Vars, 1)
	assert.JSONEq(t, `"ns"`, string(nsVars.Vars[0].Value))

	runVars, err := a.ListVars(ctx, &configactor.ListVarsReq{Scope: configactor.ScopeRun, RunID: "r1"})
	require.NoError(t, err)
	require.Len(t, runVars.Vars, 1)
	assert.JSONEq(t, `"r"`, string(runVars.Vars[0].Value))

	missing, err := a.DeleteVar(ctx, &configactor.DeleteVarReq{Scope: configactor.ScopeRun, RunID: "r1", Name: "nope"})
	require.NoError(t, err)
	assert.False(t, missing.Deleted)
}

func TestDeleteRunScopeClearsVarsEvenWithoutEnvBucket(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newTestConfigActor()

	_, err := a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope: configactor.ScopeRun,
		RunID: "vars-only",
		Entries: []configactor.VarInput{
			Var("a", `"1"`, false),
			Var("b", `"2"`, true),
		},
	})
	require.NoError(t, err)

	resp, err := a.DeleteRunScope(ctx, &configactor.DeleteRunScopeReq{RunID: "vars-only"})
	require.NoError(t, err)
	assert.Equal(t, 2, resp.DeletedCount, "run-scoped vars must be counted even without an env bucket")

	left, err := a.ListVars(ctx, &configactor.ListVarsReq{Scope: configactor.ScopeRun, RunID: "vars-only"})
	require.NoError(t, err)
	assert.Empty(t, left.Vars)

	// Both stores populated: cleanup counts env/secret entries and vars.
	_, err = a.UpsertEntries(ctx, &configactor.UpsertEntriesReq{
		Scope: configactor.ScopeRun,
		RunID: "mixed",
		Entries: []configactor.EntryInput{
			{Name: "env_key", Value: "v"},
			{Name: "secret_key", Value: "s", IsSecret: true},
		},
	})
	require.NoError(t, err)
	_, err = a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeRun,
		RunID:   "mixed",
		Entries: []configactor.VarInput{Var("var_key", `"v"`, false)},
	})
	require.NoError(t, err)

	resp, err = a.DeleteRunScope(ctx, &configactor.DeleteRunScopeReq{RunID: "mixed"})
	require.NoError(t, err)
	assert.Equal(t, 3, resp.DeletedCount)

	meta, err := a.ListMetadata(ctx, &configactor.ListMetadataReq{Scope: configactor.ScopeRun, RunID: "mixed"})
	require.NoError(t, err)
	assert.Empty(t, meta.Envs)
	assert.Empty(t, meta.Secrets)

	vars, err := a.ListVars(ctx, &configactor.ListVarsReq{Scope: configactor.ScopeRun, RunID: "mixed"})
	require.NoError(t, err)
	assert.Empty(t, vars.Vars)
}

func TestResolveVarsForPlanStickySensitivityAcrossLowerTier(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newTestConfigActor()

	_, err := a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeGlobal,
		Entries: []configactor.VarInput{Var("cred", `"global-secret"`, true)},
	})
	require.NoError(t, err)

	_, err = a.UpsertVars(ctx, &configactor.UpsertVarsReq{
		Scope:   configactor.ScopeRun,
		RunID:   "r1",
		Entries: []configactor.VarInput{Var("cred", `"run-plain"`, false)},
	})
	require.NoError(t, err)

	resolved, err := a.ResolveVarsForPlan(ctx, &configactor.ResolveVarsForPlanReq{RunID: "r1"})
	require.NoError(t, err)

	assert.JSONEq(t, `"run-plain"`, string(resolved.Values["cred"]))
	assert.Equal(t, configactor.ScopeRun, resolved.SourceScopes["cred"])
	assert.Equal(t, []string{"cred"}, resolved.SensitiveNames,
		"sensitivity is sticky across tiers even when a lower tier wins the value")

	// Run-only resolution (no namespace) must not require or default a namespace lookup error.
	_, err = a.ResolveVarsForPlan(ctx, &configactor.ResolveVarsForPlanReq{})
	require.NoError(t, err)
}

func gotErr(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}

func names(views []configactor.VarEntryView) []string {
	out := make([]string, 0, len(views))
	for _, view := range views {
		out = append(out, view.Name)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
