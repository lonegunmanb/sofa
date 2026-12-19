package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

type issue117FakeNibClient struct {
	created   []nibclient.CreateDecisionRequest
	resumed   []task.ResumeTaskReq
	taskState *task.GetTaskResp
}

func (f *issue117FakeNibClient) ListWorkers(context.Context, bool) (*nibclient.WorkersResponse, error) {
	return &nibclient.WorkersResponse{}, nil
}
func (f *issue117FakeNibClient) UpdateWorkerTaints(context.Context, string, nibclient.UpdateWorkerTaintsRequest) (*nibclient.WorkerTaintsResponse, error) {
	return &nibclient.WorkerTaintsResponse{}, nil
}
func (f *issue117FakeNibClient) ListDecisions(context.Context, ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error) {
	return &nibclient.ListDecisionsResponse{}, nil
}
func (f *issue117FakeNibClient) CreateDecision(_ context.Context, req nibclient.CreateDecisionRequest) (*nibclient.Decision, error) {
	f.created = append(f.created, req)
	return &nibclient.Decision{
		ID:         req.ID,
		OwnerRef:   req.OwnerRef,
		TaskID:     req.TaskID,
		Generation: req.Generation,
		Status:     "PENDING",
		Prompt:     req.Prompt,
		Metadata:   req.Metadata,
		CreatedAt:  time.Now().UTC(),
	}, nil
}
func (f *issue117FakeNibClient) AnswerDecision(context.Context, string, nibclient.AnswerDecisionRequest) (*nibclient.AnswerDecisionResponse, error) {
	return &nibclient.AnswerDecisionResponse{Accepted: true}, nil
}
func (f *issue117FakeNibClient) GetTask(context.Context, string, uint64) (*task.GetTaskResp, error) {
	if f.taskState != nil {
		return f.taskState, nil
	}
	return &task.GetTaskResp{Found: true, ControlVersion: 3, Status: model.TaskStatusDecisionAnswered}, nil
}
func (f *issue117FakeNibClient) ResumeTask(_ context.Context, req task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	f.resumed = append(f.resumed, req)
	return &task.ResumeTaskResp{Accepted: true, Status: model.TaskStatusQueued}, nil
}

func TestIssue117_WaitingHumanOutcomeCreatesArbitrationDecisionAndAutoResumes(t *testing.T) {
	t.Parallel()

	fake := &issue117FakeNibClient{}
	srv := &Server{
		cfg: Config{
			NibClient: fake,
		},
	}

	outcomePayload, err := json.Marshal(nibWorkerOutcomePayload{
		Status:        model.TaskStatusWaitingHuman,
		OutcomeStatus: string(runner.StatusWaitingHuman),
		TaskID:        "task-arb-1",
		Generation:    1,
		Attempt:       1,
		PauseReason:   "duo_review arbitration budget exhausted after 2 of 2 consultations",
		ArbitrationDecision: &runner.ArbitrationDecisionPayload{
			TriggerRound:      4,
			IsBudgetExhausted: true,
			ArbitrationsUsed:  2,
			MaxArbitrations:   2,
			RouteReason:       "duo_review arbitration budget exhausted after 2 of 2 consultations",
			QCSummary:         "QC still sees 1 minor issue",
			ResultJSON:        json.RawMessage(`{"ok":true}`),
			CheckpointSeq:     35,
			FinalSHA:          strings.Repeat("a", 40),
		},
	})
	require.NoError(t, err)

	err = srv.handleNibTaskEvent(context.Background(), task.TaskEvent{
		TaskID:     "task-arb-1",
		RunID:      "run-1",
		NodeAddr:   "worker.s215c",
		Epoch:      1,
		Generation: 1,
		Attempt:    1,
		Type:       "sofa.worker.outcome",
		Payload:    outcomePayload,
	})
	require.NoError(t, err)
	require.Len(t, fake.created, 1)

	createdReq := fake.created[0]
	require.Equal(t, "task-arb-1", createdReq.TaskID)
	require.Equal(t, uint64(1), createdReq.Generation)
	require.Equal(t, "run-1", createdReq.OwnerRef.ID)
	require.Equal(t, "worker.s215c", createdReq.OwnerRef.SubID)
	require.Contains(t, createdReq.Prompt, "budget exhausted (2/2)")

	// Hydrate back into DecisionCard via decisionCardFromNib.
	card := decisionCardFromNib(nibclient.Decision{
		ID:         createdReq.ID,
		OwnerRef:   createdReq.OwnerRef,
		TaskID:     createdReq.TaskID,
		Generation: createdReq.Generation,
		Status:     "PENDING",
		Prompt:     createdReq.Prompt,
		Metadata:   createdReq.Metadata,
	})
	require.Equal(t, run.DecisionKindArbitration, card.Kind)
	require.Equal(t, []string{"approve_e2", "clarify_and_rework", "fail"}, card.Options)
	require.NotNil(t, card.Arbitration)
	require.Equal(t, uint64(35), card.Arbitration.CheckpointSeq)

	// Validate directive construction: approve_e2 succeeds with fingerprint.
	dir, err := buildNibArbitrationDirective(card, RespondDecisionRequest{SelectedOption: "approve_e2"})
	require.NoError(t, err)
	require.Equal(t, runner.ArbitrationDirectiveApproveE2, dir.Action)
	require.Equal(t, uint64(35), dir.CheckpointSeq)
	require.JSONEq(t, `{"ok":true}`, string(dir.ResultJSON))

	// clarify_and_rework requires non-empty answer_text.
	_, err = buildNibArbitrationDirective(card, RespondDecisionRequest{SelectedOption: "clarify_and_rework"})
	require.Error(t, err)

	// Auto-resume increments ControlVersion and binds exact DecisionID.
	resumed, resumedStatus := srv.nibProxy().resumeTaskAfterDecision(context.Background(), "task-arb-1", 1, createdReq.ID)
	require.True(t, resumed)
	require.Equal(t, model.TaskStatusQueued, resumedStatus)
	require.Len(t, fake.resumed, 1)
	require.Equal(t, uint64(4), fake.resumed[0].ControlVersion)
	require.Equal(t, createdReq.ID, fake.resumed[0].DecisionID)
}
