package process

import (
	"context"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

func TestRuntimeHandlerSanitizesFreeFormFieldsAtSource(t *testing.T) {
	t.Parallel()
	decisions := &fakeDecisionClient{drain: []executor.Decision{{
		ID:     "decision-1",
		Prompt: "prompt \xff",
		Target: "qc",
	}}}
	rt := &fakeRuntime{decisions: decisions, sessions: struct{}{}}
	handler := &runtimeHandler{task: runtimeTestTask(), rt: rt, stopCh: make(chan struct{})}

	_, err := handler.AnswerDecision(context.Background(), &nibexecutorv1.AnswerDecisionRequest{
		Id:         "answer-1",
		Prompt:     "answer prompt \xfe",
		AnswerJson: []byte(`"ok"`),
	})
	require.NoError(t, err)
	answered := decisions.snapshots()
	require.Len(t, answered, 1)
	assert.Equal(t, "answer-1", answered[0].ID)
	assert.True(t, utf8.ValidString(answered[0].Prompt))
	assert.Equal(t, "answer prompt \uFFFD", answered[0].Prompt)

	drained, err := handler.DrainDecisions(context.Background(), &nibexecutorv1.DrainDecisionsRequest{})
	require.NoError(t, err)
	require.Len(t, drained.GetDecisions(), 1)
	assert.Equal(t, "decision-1", drained.GetDecisions()[0].GetId())
	assert.Equal(t, "qc", drained.GetDecisions()[0].GetTarget())
	assert.True(t, utf8.ValidString(drained.GetDecisions()[0].GetPrompt()))
	assert.Equal(t, "prompt \uFFFD", drained.GetDecisions()[0].GetPrompt())

	registered, err := handler.RegisterSession(context.Background(), &nibexecutorv1.RegisterSessionRequest{
		Session: &nibexecutorv1.SessionRecord{Role: "work", SessionId: "sess-1"},
	})
	require.NoError(t, err)
	assert.False(t, registered.GetAccepted())
	assert.True(t, utf8.ValidString(registered.GetReason()))
}

func TestRuntimeServerAndDialPluginRejectControlBeforeSanitization(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	checkpoints := &fakeCheckpointStore{}
	decisions := &fakeDecisionClient{drain: []executor.Decision{{
		ID:     "decision-1",
		Prompt: "drain \xff",
		Target: "qc",
	}}}
	rt := &fakeRuntime{checkpoints: checkpoints, decisions: decisions}
	server, err := startRuntimeServer(ctx, runtimeTestTask(), rt, t.TempDir())
	require.NoError(t, err)
	defer server.stop()

	conn, err := dialPlugin(server.lsn.network, server.lsn.address)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	client := nibexecutorv1.NewRuntimeServiceClient(conn)

	_, err = client.SaveCheckpoint(ctx, &nibexecutorv1.SaveCheckpointRequest{
		Seq:           1,
		OutcomeDigest: "digest\xff",
		BlobKey:       "blob\xfe",
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Empty(t, checkpoints.snapshots(), "malformed checkpoint identifiers must never reach the store")

	_, err = client.AnswerDecision(ctx, &nibexecutorv1.AnswerDecisionRequest{Id: "answer\xff", Prompt: "ok"})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Empty(t, decisions.snapshots(), "malformed decision ids must never reach the handler")

	_, err = client.AnswerDecision(ctx, &nibexecutorv1.AnswerDecisionRequest{Id: "answer-1", Prompt: "question \xff"})
	require.NoError(t, err)
	answered := decisions.snapshots()
	require.Len(t, answered, 1)
	assert.True(t, utf8.ValidString(answered[0].Prompt))
	assert.Equal(t, "question \uFFFD", answered[0].Prompt)

	drained, err := client.DrainDecisions(ctx, &nibexecutorv1.DrainDecisionsRequest{})
	require.NoError(t, err)
	require.Len(t, drained.GetDecisions(), 1)
	assert.True(t, utf8.ValidString(drained.GetDecisions()[0].GetPrompt()))
	assert.Equal(t, "drain \uFFFD", drained.GetDecisions()[0].GetPrompt())

	badServer, err := startRuntimeServer(ctx, executor.AssignedTask{TaskID: "task\xff", LeaseID: "lease\xfe"}, &fakeRuntime{}, t.TempDir())
	require.NoError(t, err)
	defer badServer.stop()
	badConn, err := dialPlugin(badServer.lsn.network, badServer.lsn.address)
	require.NoError(t, err)
	defer func() { _ = badConn.Close() }()

	_, err = nibexecutorv1.NewRuntimeServiceClient(badConn).Describe(ctx, &nibexecutorv1.DescribeRuntimeRequest{})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "server response control fields must be rejected instead of sanitized")
}
