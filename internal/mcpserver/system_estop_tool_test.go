package mcpserver_test

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/mcpserver"
)

func lastSystemEmergencyStopQuery(t *testing.T, svc *writeFakeService) mcpserver.SystemEmergencyStopQuery {
	t.Helper()
	svc.mu.Lock()
	defer svc.mu.Unlock()
	for i := len(svc.queries) - 1; i >= 0; i-- {
		if query, ok := svc.queries[i].(mcpserver.SystemEmergencyStopQuery); ok {
			return query
		}
	}
	t.Fatal("no SystemEmergencyStopQuery was recorded")
	return mcpserver.SystemEmergencyStopQuery{}
}

func TestSystemEmergencyStopTool_DestructiveAnnotationsAndPassThrough(t *testing.T) {
	svc := &writeFakeService{}
	session := newWriteMCPFixture(t, svc)

	list, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
	require.NoError(t, err)
	var tool *mcp.Tool
	for _, candidate := range list.Tools {
		if candidate.Name == mcpserver.ToolSystemEmergencyStop {
			tool = candidate
			break
		}
	}
	require.NotNil(t, tool, "sofa_system_emergency_stop must be registered")
	require.NotNil(t, tool.Annotations)
	require.NotNil(t, tool.Annotations.DestructiveHint)
	assert.True(t, *tool.Annotations.DestructiveHint)
	assert.False(t, tool.Annotations.ReadOnlyHint)

	out := callTool(t, session, mcpserver.ToolSystemEmergencyStop, map[string]any{"reason": "runaway tokens"})
	assert.Equal(t, true, out["estop"])
	assert.Equal(t, true, out["paused"])
	assert.Equal(t, "estop", out["pause_source"])
	assert.EqualValues(t, 2, out["killed_leases"])
	assert.Equal(t, "runaway tokens", out["reason"])

	query := lastSystemEmergencyStopQuery(t, svc)
	assert.Equal(t, "runaway tokens", query.Reason)
}
