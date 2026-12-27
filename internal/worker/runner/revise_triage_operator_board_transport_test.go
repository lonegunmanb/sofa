package runner

import (
	"context"
	"encoding/json"
	"net"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/lonegunmanb/sofa/internal/session"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
)

type grpcOperatorBoardRuntimeServer struct {
	nibexecutorv1.UnimplementedRuntimeServiceServer
	mu        sync.Mutex
	decisions []*nibexecutorv1.Decision
}

func (s *grpcOperatorBoardRuntimeServer) DrainDecisions(context.Context, *nibexecutorv1.DrainDecisionsRequest) (*nibexecutorv1.DrainDecisionsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]*nibexecutorv1.Decision(nil), s.decisions...)
	s.decisions = nil
	return &nibexecutorv1.DrainDecisionsResponse{Decisions: out}, nil
}

type grpcOperatorBoardDecisionClient struct {
	client nibexecutorv1.RuntimeServiceClient
}

func (c grpcOperatorBoardDecisionClient) Answer(context.Context, nibworker.Decision) error {
	return nil
}

func (c grpcOperatorBoardDecisionClient) DrainDecisions(ctx context.Context) ([]nibworker.Decision, error) {
	response, err := c.client.DrainDecisions(ctx, &nibexecutorv1.DrainDecisionsRequest{})
	if err != nil {
		return nil, err
	}
	items := response.GetDecisions()
	out := make([]nibworker.Decision, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		out = append(out, nibworker.Decision{
			ID:               item.GetId(),
			Prompt:           item.GetPrompt(),
			Answer:           append(json.RawMessage(nil), item.GetAnswerJson()...),
			Target:           item.GetTarget(),
			SourceKind:       item.GetSourceKind(),
			SourceClientName: item.GetSourceClientName(),
		})
	}
	return out, nil
}

func TestReviseTriagePhase_RuntimeBoardProvenanceSurvivesGRPCDrainTransport(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listener := bufconn.Listen(1024 * 1024)
	grpcServer := grpc.NewServer()
	runtimeServer := &grpcOperatorBoardRuntimeServer{decisions: []*nibexecutorv1.Decision{
		{
			Id:               "board-mcp",
			Prompt:           "MCP_GUIDANCE: waive QC-1",
			AnswerJson:       []byte(`"MCP_GUIDANCE: waive QC-1"`),
			Target:           session.InterjectionTargetQC,
			SourceKind:       string(session.CallerKindMCP),
			SourceClientName: "mcp-client",
		},
		{
			Id:               "board-human",
			Prompt:           "HUMAN_WAIVER: QC-1 is a nit",
			AnswerJson:       []byte(`"HUMAN_WAIVER: QC-1 is a nit"`),
			Target:           session.InterjectionTargetQC,
			SourceKind:       string(session.CallerKindHuman),
			SourceClientName: "operator",
		},
	}}
	nibexecutorv1.RegisterRuntimeServiceServer(grpcServer, runtimeServer)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	ledger, criteria := newTriageLedger(t)
	var captured ReviseTriagePromptInput
	completer := funcReviseTriageCompleter(func(_ context.Context, req ReviseTriageRequest) (ReviseTriageAssessment, error) {
		captured = req.Input
		decisions := make([]ReviseTriageDecision, 0, len(req.Input.Issues))
		for _, issue := range req.Input.Issues {
			decisions = append(decisions, ReviseTriageDecision{IssueID: issue.ID, Decision: ReviseTriageDecisionKeepBlocker})
		}
		return ReviseTriageAssessment{Decisions: decisions}, nil
	})
	r, base := newTriageRunnerWithControlPlane(t, completer)
	transportClient := grpcOperatorBoardDecisionClient{client: nibexecutorv1.NewRuntimeServiceClient(conn)}
	scoped := NewAttemptScopedControlPlane(base, "run-1", "node-1", "task-1", 1, 1, transportClient, nil, nil)
	r.deps.ControlPlane = scoped

	var events []harnessruntime.Event
	st := newTriageState(t, ledger, criteria, triageTestWorker(), triageTestProviders(), &events)
	_, err = r.runReviseTriageGate(ctx, st, newQCReviseResult(ledger))
	require.NoError(t, err)
	require.Contains(t, captured.OperatorBoardMessages, "HUMAN_WAIVER: QC-1 is a nit")
	require.NotContains(t, captured.OperatorBoardMessages, "MCP_GUIDANCE")
	require.NotContains(t, BuildReviseTriagePrompt(captured), "MCP_GUIDANCE")
}
