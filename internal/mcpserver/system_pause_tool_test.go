package mcpserver_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func lastSystemPauseQuery(t *testing.T, svc *writeFakeService) mcpserver.SystemPauseQuery {
	t.Helper()
	svc.mu.Lock()
	defer svc.mu.Unlock()
	for i := len(svc.queries) - 1; i >= 0; i-- {
		if query, ok := svc.queries[i].(mcpserver.SystemPauseQuery); ok {
			return query
		}
	}
	t.Fatal("no SystemPauseQuery was recorded")
	return mcpserver.SystemPauseQuery{}
}

func callSystemPauseInvalidParams(t *testing.T, session *mcp.ClientSession, args map[string]any) *jsonrpc.Error {
	t.Helper()
	_, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "sofa_system_pause", Arguments: args})
	require.Error(t, err)
	var rpcErr *jsonrpc.Error
	require.True(t, errors.As(err, &rpcErr), "expected a *jsonrpc.Error, got %T: %v", err, err)
	assert.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
	return rpcErr
}

func TestSystemPauseTools_PassThroughAndValidation(t *testing.T) {
	svc := &writeFakeService{}
	session := newWriteMCPFixture(t, svc)

	out := callTool(t, session, "sofa_system_pause", map[string]any{
		"reason":        "maintenance",
		"grace_seconds": 30,
	})
	assert.Equal(t, true, out["paused"])
	assert.Equal(t, "maintenance", out["reason"])
	query := lastSystemPauseQuery(t, svc)
	require.NotNil(t, query.GraceSeconds)
	assert.Equal(t, 30, *query.GraceSeconds)
	assert.False(t, query.Immediate)
	assert.Equal(t, "maintenance", query.Reason)

	out = callTool(t, session, "sofa_system_pause", map[string]any{"immediate": true})
	assert.Equal(t, true, out["paused"])
	query = lastSystemPauseQuery(t, svc)
	assert.True(t, query.Immediate)
	assert.Nil(t, query.GraceSeconds)

	out = callTool(t, session, "sofa_system_resume", nil)
	assert.NotEmpty(t, out["resumed_run_ids"])

	out = callTool(t, session, "sofa_system_pause_status", nil)
	assert.EqualValues(t, 2, out["manual_paused_count"])
}

func TestSystemPauseTool_ValidationRejectsBadInput(t *testing.T) {
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "zero grace", args: map[string]any{"grace_seconds": 0}},
		{name: "negative grace", args: map[string]any{"grace_seconds": -5}},
		{name: "both immediate and grace", args: map[string]any{"grace_seconds": 10, "immediate": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &writeFakeService{}
			session := newWriteMCPFixture(t, svc)
			rpcErr := callSystemPauseInvalidParams(t, session, tc.args)
			require.NotNil(t, rpcErr)
			assert.Zero(t, svc.callCount())
		})
	}
}
