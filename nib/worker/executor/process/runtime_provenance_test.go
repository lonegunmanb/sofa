package process

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

func TestRuntimeDrainDecisionsPreservesSourceProvenanceAcrossGRPC(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	decisions := &fakeDecisionClient{drain: []executor.Decision{
		{
			ID:               "human-board",
			Prompt:           "waiver",
			Answer:           json.RawMessage(`"HUMAN_WAIVER"`),
			Target:           "qc",
			SourceKind:       "human",
			SourceClientName: "operator",
		},
		{
			ID:               "mcp-board",
			Prompt:           "guidance",
			Answer:           json.RawMessage(`"MCP_GUIDANCE"`),
			Target:           "qc",
			SourceKind:       "mcp",
			SourceClientName: "mcp-client",
		},
	}}
	server, err := startRuntimeServer(ctx, runtimeTestTask(), &fakeRuntime{decisions: decisions}, t.TempDir())
	require.NoError(t, err)
	defer server.stop()

	conn, err := dialProtoEndpoint(server.endpoint)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	client := nibexecutorv1.NewRuntimeServiceClient(conn)

	drained, err := client.DrainDecisions(ctx, &nibexecutorv1.DrainDecisionsRequest{})
	require.NoError(t, err)
	require.Len(t, drained.GetDecisions(), 2)

	human := drained.GetDecisions()[0]
	assert.Equal(t, "human-board", human.GetId())
	assert.Equal(t, "qc", human.GetTarget())
	assert.Equal(t, "human", human.GetSourceKind())
	assert.Equal(t, "operator", human.GetSourceClientName())
	assert.JSONEq(t, `"HUMAN_WAIVER"`, string(human.GetAnswerJson()))

	mcp := drained.GetDecisions()[1]
	assert.Equal(t, "mcp-board", mcp.GetId())
	assert.Equal(t, "qc", mcp.GetTarget())
	assert.Equal(t, "mcp", mcp.GetSourceKind())
	assert.Equal(t, "mcp-client", mcp.GetSourceClientName())
	assert.JSONEq(t, `"MCP_GUIDANCE"`, string(mcp.GetAnswerJson()))

	empty, err := client.DrainDecisions(ctx, &nibexecutorv1.DrainDecisionsRequest{})
	require.NoError(t, err)
	assert.Empty(t, empty.GetDecisions())
}
