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

func lastLifecycleQuery(t *testing.T, svc *writeFakeService) mcpserver.RunLifecycleQuery {
	t.Helper()
	svc.mu.Lock()
	defer svc.mu.Unlock()
	for i := len(svc.queries) - 1; i >= 0; i-- {
		if query, ok := svc.queries[i].(mcpserver.RunLifecycleQuery); ok {
			return query
		}
	}
	t.Fatal("no RunLifecycleQuery was recorded")
	return mcpserver.RunLifecycleQuery{}
}

func TestPauseRunTool_GraceAndImmediatePassedThrough(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		svc := &writeFakeService{}
		session := newWriteMCPFixture(t, svc)
		callTool(t, session, "sofa_pause_run", map[string]any{"run_id": "run-1"})
		query := lastLifecycleQuery(t, svc)
		assert.Equal(t, "run-1", query.RunID)
		assert.Nil(t, query.GraceSeconds)
		assert.False(t, query.Immediate)
	})
	t.Run("grace", func(t *testing.T) {
		svc := &writeFakeService{}
		session := newWriteMCPFixture(t, svc)
		callTool(t, session, "sofa_pause_run", map[string]any{"run_id": "run-1", "grace_seconds": 30})
		query := lastLifecycleQuery(t, svc)
		require.NotNil(t, query.GraceSeconds)
		assert.Equal(t, 30, *query.GraceSeconds)
		assert.False(t, query.Immediate)
	})
	t.Run("immediate", func(t *testing.T) {
		svc := &writeFakeService{}
		session := newWriteMCPFixture(t, svc)
		callTool(t, session, "sofa_pause_run", map[string]any{"run_id": "run-1", "immediate": true})
		query := lastLifecycleQuery(t, svc)
		assert.Nil(t, query.GraceSeconds)
		assert.True(t, query.Immediate)
	})
}

func TestPauseRunTool_InvalidGraceRejected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		grace int
	}{
		{name: "zero", grace: 0},
		{name: "negative", grace: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &writeFakeService{}
			session := newWriteMCPFixture(t, svc)
			rpcErr := callPauseToolInvalidParams(t, session, map[string]any{"run_id": "run-1", "grace_seconds": tc.grace})
			assert.Contains(t, rpcErr.Message, "invalid grace_seconds")
			assert.Zero(t, svc.callCount())
		})
	}
}

func TestPauseRunTool_ImmediateAndGraceMutuallyExclusive(t *testing.T) {
	svc := &writeFakeService{}
	session := newWriteMCPFixture(t, svc)
	rpcErr := callPauseToolInvalidParams(t, session, map[string]any{
		"run_id":        "run-1",
		"grace_seconds": 10,
		"immediate":     true,
	})
	assert.Contains(t, rpcErr.Message, "immediate and grace_seconds are mutually exclusive")
	assert.Zero(t, svc.callCount())
}

func TestPauseRunTool_LegacyModeRejected(t *testing.T) {
	svc := &writeFakeService{}
	session := newWriteMCPFixture(t, svc)
	callToolExpectIsError(t, session, "sofa_pause_run", map[string]any{"run_id": "run-1", "mode": "immediate"})
	assert.Zero(t, svc.callCount())
}

func callPauseToolInvalidParams(t *testing.T, session *mcp.ClientSession, args map[string]any) *jsonrpc.Error {
	t.Helper()
	_, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "sofa_pause_run", Arguments: args})
	require.Error(t, err)
	var rpcErr *jsonrpc.Error
	require.True(t, errors.As(err, &rpcErr), "expected a *jsonrpc.Error, got %T: %v", err, err)
	assert.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
	return rpcErr
}
