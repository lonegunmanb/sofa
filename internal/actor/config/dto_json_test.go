package config_test

import (
	"context"
	"encoding/json"
	"testing"

	configactor "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigResponseCollectionsSerializeNonNil(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a := newTestConfigActor()

	upsertEntries, err := a.UpsertEntries(ctx, &configactor.UpsertEntriesReq{Scope: configactor.ScopeGlobal})
	require.NoError(t, err)
	raw, err := json.Marshal(upsertEntries)
	require.NoError(t, err)
	assert.JSONEq(t, `{"updated":[]}`, string(raw))

	preflight, err := a.PreflightCheck(ctx, &configactor.PreflightCheckReq{})
	require.NoError(t, err)
	raw, err = json.Marshal(preflight)
	require.NoError(t, err)
	assert.JSONEq(t, `{"ok":true,"missing_keys":[]}`, string(raw))

	resolveNode, err := a.ResolveForNode(ctx, &configactor.ResolveForNodeReq{})
	require.NoError(t, err)
	raw, err = json.Marshal(resolveNode)
	require.NoError(t, err)
	assert.JSONEq(t, `{"values":{},"missing_keys":[],"secret_keys":[]}`, string(raw))

	upsertVars, err := a.UpsertVars(ctx, &configactor.UpsertVarsReq{Scope: configactor.ScopeGlobal})
	require.NoError(t, err)
	raw, err = json.Marshal(upsertVars)
	require.NoError(t, err)
	assert.JSONEq(t, `{"updated":[]}`, string(raw))

	resolveVars, err := a.ResolveVarsForPlan(ctx, &configactor.ResolveVarsForPlanReq{})
	require.NoError(t, err)
	raw, err = json.Marshal(resolveVars)
	require.NoError(t, err)
	assert.JSONEq(t, `{"values":{},"sensitive_names":[],"source_scopes":{}}`, string(raw))
}
