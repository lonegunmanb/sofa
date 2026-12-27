package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	internalsession "github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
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

const issue112WidgetHTML = `<html><body><h1>Pick a database</h1></body></html>`

var issue112FixedTime = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// issue112FakeNibClient models the nib CreateDecision idempotency contract: the first create of a
// deterministic decision ID succeeds, and any duplicate create returns HTTP 409.
type issue112FakeNibClient struct {
	mu          sync.Mutex
	created     []nibclient.CreateDecisionRequest
	createCalls int
	seen        map[string]struct{}
}

func (f *issue112FakeNibClient) ListWorkers(context.Context, bool) (*nibclient.WorkersResponse, error) {
	return &nibclient.WorkersResponse{}, nil
}

func (f *issue112FakeNibClient) UpdateWorkerTaints(context.Context, string, nibclient.UpdateWorkerTaintsRequest) (*nibclient.WorkerTaintsResponse, error) {
	return &nibclient.WorkerTaintsResponse{}, nil
}

func (f *issue112FakeNibClient) ListDecisions(context.Context, ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error) {
	return &nibclient.ListDecisionsResponse{}, nil
}

func (f *issue112FakeNibClient) CreateDecision(_ context.Context, req nibclient.CreateDecisionRequest) (*nibclient.Decision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	if f.seen == nil {
		f.seen = make(map[string]struct{})
	}
	if _, exists := f.seen[req.ID]; exists {
		return nil, &nibclient.APIError{
			StatusCode: http.StatusConflict,
			Code:       "CONFLICT",
			Message:    "decision already exists",
		}
	}
	f.seen[req.ID] = struct{}{}
	f.created = append(f.created, req)
	return &nibclient.Decision{
		ID:         req.ID,
		OwnerRef:   req.OwnerRef,
		TaskID:     req.TaskID,
		Generation: req.Generation,
		Status:     "PENDING",
		Prompt:     req.Prompt,
		Metadata:   req.Metadata,
		CreatedAt:  issue112FixedTime,
	}, nil
}

func (f *issue112FakeNibClient) AnswerDecision(context.Context, string, nibclient.AnswerDecisionRequest) (*nibclient.AnswerDecisionResponse, error) {
	return &nibclient.AnswerDecisionResponse{Accepted: true}, nil
}

func (f *issue112FakeNibClient) GetTask(context.Context, string, uint64) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{Found: true, ControlVersion: 3, Status: model.TaskStatusDecisionAnswered}, nil
}

func (f *issue112FakeNibClient) ResumeTask(context.Context, task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return &task.ResumeTaskResp{Accepted: true, Status: model.TaskStatusQueued}, nil
}

type issue112FailingBlobStore struct {
	blob.Store
}

func (issue112FailingBlobStore) Stat(context.Context, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, blob.ErrNotFound
}

func (issue112FailingBlobStore) Put(context.Context, string, io.Reader, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, errors.New("simulated blob upload failure")
}

// issue112NibBackend mirrors production nib wiring: run snapshots carry the namespace, node
// metadata is absent (cards live in nib), and the legacy decision projection stays empty.
type issue112NibBackend struct {
	Backend
	state       *run.GetRunStateResp
	listFailure atomic.Bool
}

func (b *issue112NibBackend) setListFailure(fail bool) {
	b.listFailure.Store(fail)
}

func (b *issue112NibBackend) GetRunState(context.Context, string) (*run.GetRunStateResp, error) {
	if b.state == nil {
		return nil, run.ErrRunNotFound
	}
	return b.state, nil
}

func (b *issue112NibBackend) GetNodeState(context.Context, string, string) (*run.GetNodeStateResp, error) {
	return nil, run.ErrNodeNotFound
}

func (b *issue112NibBackend) ListDecisions(_ context.Context, runID string, _ *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	if b.listFailure.Load() {
		return nil, errors.New("simulated legacy decision read outage")
	}
	return &run.ListDecisionsResp{RunID: runID}, nil
}

func issue112SeedWaitingHumanTask(t *testing.T, real *nibTestRealServer) {
	t.Helper()
	real.tasks.mu.Lock()
	defer real.tasks.mu.Unlock()
	real.tasks.tasks[nibTestTaskKey("task-112-1", 1)] = task.GetTaskResp{
		Found:          true,
		Status:         model.TaskStatusWaitingHuman,
		Generation:     1,
		Attempt:        1,
		ControlVersion: 3,
		Spec: model.TaskSpec{
			TaskID:     "task-112-1",
			Owner:      nibTestOwner("run-1", "worker.alpha"),
			Executor:   "worker",
			Generation: 1,
		},
	}
}

func issue112RequestDecisionPayload() nibWorkerOutcomePayload {
	return nibWorkerOutcomePayload{
		Status:        model.TaskStatusWaitingHuman,
		OutcomeStatus: string(runner.StatusWaitingHuman),
		TaskID:        "task-112-1",
		Generation:    1,
		Attempt:       1,
		PauseReason:   "needs a product decision",
		DecisionRequest: &session.DecisionRequest{
			Question:          "Which database should we use?",
			Context:           "Need durable storage",
			Options:           []string{"postgres", "sqlite"},
			Recommended:       "postgres",
			RecommendedReason: "strong consistency",
			OptionHints:       map[string]string{"postgres": "managed", "sqlite": "local"},
			Category:          session.DecisionCategoryArchitecture,
			Tags:              []string{"storage", "db"},
			Questions: []session.DecisionQuestion{{
				ID:          "q1",
				Question:    "Deployment mode?",
				Options:     []string{"single", "ha"},
				OptionHints: map[string]string{"ha": "replicated"},
			}},
			WidgetHTML: issue112WidgetHTML,
		},
	}
}

func issue112OutcomeEvent(t *testing.T, eventID string, outcome nibWorkerOutcomePayload) task.TaskEvent {
	t.Helper()
	raw, err := json.Marshal(outcome)
	require.NoError(t, err)
	return task.TaskEvent{
		EventID:    eventID,
		TaskID:     "task-112-1",
		RunID:      "run-1",
		NodeAddr:   "worker.alpha",
		Epoch:      2,
		Generation: 1,
		Attempt:    1,
		Type:       "sofa.worker.outcome",
		Payload:    raw,
		CreatedAt:  issue112FixedTime,
	}
}

func issue112OutcomeEventWithArbitration(t *testing.T, eventID string, arb runner.ArbitrationDecisionPayload) task.TaskEvent {
	t.Helper()
	payload := nibWorkerOutcomePayload{
		Status:              model.TaskStatusWaitingHuman,
		OutcomeStatus:       string(runner.StatusWaitingHuman),
		TaskID:              "task-112-1",
		Generation:          1,
		Attempt:             1,
		PauseReason:         arb.RouteReason,
		ArbitrationDecision: &arb,
	}
	return issue112OutcomeEvent(t, eventID, payload)
}

func issue112HydrateCard(req nibclient.CreateDecisionRequest) run.DecisionCard {
	return decisionCardFromNib(nibclient.Decision{
		ID:         req.ID,
		OwnerRef:   req.OwnerRef,
		TaskID:     req.TaskID,
		Generation: req.Generation,
		Status:     "PENDING",
		Prompt:     req.Prompt,
		Metadata:   req.Metadata,
		CreatedAt:  issue112FixedTime,
	})
}

func issue112DecodeMetadata(t *testing.T, req nibclient.CreateDecisionRequest) nibWorkerDecisionMetadata {
	t.Helper()
	var meta nibWorkerDecisionMetadata
	require.NoError(t, json.Unmarshal(req.Metadata, &meta))
	return meta
}

func issue112ReadHubFrames(t *testing.T, ch <-chan []byte, count int) []WSEvent {
	t.Helper()
	frames := make([]WSEvent, 0, count)
	for index := range count {
		select {
		case raw, ok := <-ch:
			require.True(t, ok, "hub channel closed before frame %d", index+1)
			var frame WSEvent
			require.NoError(t, json.Unmarshal(raw, &frame))
			frames = append(frames, frame)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for hub frame %d/%d", index+1, count)
		}
	}
	return frames
}

func issue112CountFrameType(frames []WSEvent, eventType string) int {
	count := 0
	for index := range frames {
		if frames[index].Type == eventType {
			count++
		}
	}
	return count
}

func TestIssue112_RequestDecisionMetadataWithBlobOffload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	fake := &issue112FakeNibClient{}
	srv := &Server{cfg: Config{NibClient: fake, BlobStore: store}}

	require.NoError(t, srv.handleNibTaskEvent(ctx, issue112OutcomeEvent(t, "evt-112-blob", issue112RequestDecisionPayload())))
	require.Len(t, fake.created, 1)

	req := fake.created[0]
	expectedID := deterministicWorkerDecisionID("task-112-1", 1, 1)
	require.Equal(t, expectedID, req.ID)
	require.Equal(t, "Which database should we use?", req.Prompt)

	meta := issue112DecodeMetadata(t, req)
	wantKey := fmt.Sprintf("runs/run-1/decisions/%s/widget.html", expectedID)
	sum := sha256.Sum256([]byte(issue112WidgetHTML))
	wantSHA := hex.EncodeToString(sum[:])
	require.Equal(t, "strong consistency", meta.RecommendedReason)
	require.Equal(t, map[string]string{"postgres": "managed", "sqlite": "local"}, meta.OptionHints)
	require.Len(t, meta.Questions, 1)
	require.Equal(t, "q1", meta.Questions[0].ID)
	require.Equal(t, wantKey, meta.WidgetBlobKey)
	require.Equal(t, wantSHA, meta.WidgetSHA256)
	require.True(t, meta.HasWidget)
	require.Empty(t, meta.WidgetHTML)

	reader, obj, err := store.Get(ctx, wantKey, wantSHA)
	require.NoError(t, err)
	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, issue112WidgetHTML, string(body))
	require.Equal(t, wantSHA, obj.SHA256)

	card := issue112HydrateCard(req)
	require.Equal(t, run.DecisionKindRequestDecision, card.Kind)
	require.Equal(t, "Which database should we use?", card.Question)
	require.Equal(t, "Need durable storage", card.Context)
	require.Equal(t, []string{"postgres", "sqlite"}, card.Options)
	require.Equal(t, "postgres", card.Recommended)
	require.Equal(t, "strong consistency", card.RecommendedReason)
	require.Equal(t, map[string]string{"postgres": "managed", "sqlite": "local"}, card.OptionHints)
	require.Equal(t, session.DecisionCategoryArchitecture, card.Category)
	require.Equal(t, []string{"storage", "db"}, card.Tags)
	require.Len(t, card.Questions, 1)
	require.Equal(t, "Deployment mode?", card.Questions[0].Question)
	require.Equal(t, map[string]string{"ha": "replicated"}, card.Questions[0].OptionHints)
	require.True(t, card.HasWidget)
	require.Equal(t, wantKey, card.WidgetBlobKey)
	require.Equal(t, wantSHA, card.WidgetSHA256)
	require.Empty(t, card.WidgetHTML)
}

func TestIssue112_RequestDecisionMetadataFallbackWithoutBlobStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := &issue112FakeNibClient{}
	srv := &Server{cfg: Config{NibClient: fake}}

	require.NoError(t, srv.handleNibTaskEvent(ctx, issue112OutcomeEvent(t, "evt-112-inline", issue112RequestDecisionPayload())))
	require.Len(t, fake.created, 1)

	meta := issue112DecodeMetadata(t, fake.created[0])
	require.Equal(t, issue112WidgetHTML, meta.WidgetHTML)
	require.True(t, meta.HasWidget)
	require.Empty(t, meta.WidgetBlobKey)
	require.Empty(t, meta.WidgetSHA256)

	card := issue112HydrateCard(fake.created[0])
	require.Equal(t, "strong consistency", card.RecommendedReason)
	require.Equal(t, map[string]string{"postgres": "managed", "sqlite": "local"}, card.OptionHints)
	require.Len(t, card.Questions, 1)
	require.Equal(t, issue112WidgetHTML, card.WidgetHTML)
	require.True(t, card.HasWidget)
	require.Empty(t, card.WidgetBlobKey)
	require.Empty(t, card.WidgetSHA256)
}

func TestIssue112_DuoReviewSplitOptionsAndDirectives(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := &issue112FakeNibClient{}
	srv := &Server{cfg: Config{NibClient: fake}}

	event := issue112OutcomeEventWithArbitration(t, "evt-112-split", runner.ArbitrationDecisionPayload{
		TriggerRound:   3,
		RouteReason:    "duo_review split verdict",
		SplitReason:    "expert1 overrules QC while expert2 upholds QC",
		FailedCriteria: []string{"tests"},
		QCSummary:      "QC flagged missing regression coverage",
		Expert1: &internalsession.ArbitratorOpinion{
			ExpertRole:      "expert1",
			Verdict:         internalsession.ArbitratorVerdictOverruleQC,
			Summary:         "existing tests are enough",
			RemediationPlan: "keep the current plan",
		},
		Expert2: &internalsession.ArbitratorOpinion{
			ExpertRole:      "expert2",
			Verdict:         internalsession.ArbitratorVerdictUpholdQC,
			Summary:         "add a focused regression test",
			RemediationPlan: "add regression test for the split path",
		},
		ResultJSON:    json.RawMessage(`{"ok":true}`),
		CheckpointSeq: 12,
		FinalSHA:      strings.Repeat("a", 40),
	})
	require.NoError(t, srv.handleNibTaskEvent(ctx, event))
	require.Len(t, fake.created, 1)

	req := fake.created[0]
	require.Contains(t, req.Prompt, "experts disagree")
	card := issue112HydrateCard(req)
	require.Equal(t, run.DecisionKindArbitration, card.Kind)
	require.Equal(t, []string{"approve_e2", "adopt_expert1", "adopt_expert2", "clarify_and_rework"}, card.Options)
	require.NotNil(t, card.Arbitration)
	require.Equal(t, "expert1", card.Arbitration.Expert1.ExpertRole)
	require.Equal(t, "expert2", card.Arbitration.Expert2.ExpertRole)
	require.Contains(t, card.Context, "duo_review round 3")
	require.Contains(t, card.Context, "split=")

	dir1, err := buildNibArbitrationDirective(card, RespondDecisionRequest{SelectedOption: "adopt_expert1"})
	require.NoError(t, err)
	require.Equal(t, runner.ArbitrationDirectiveAdoptExpert1, dir1.Action)
	require.Equal(t, "expert1", dir1.SelectedExpertRole)
	require.Equal(t, "keep the current plan", dir1.SelectedPlan)

	dir2, err := buildNibArbitrationDirective(card, RespondDecisionRequest{SelectedOption: "adopt_expert2"})
	require.NoError(t, err)
	require.Equal(t, runner.ArbitrationDirectiveAdoptExpert2, dir2.Action)
	require.Equal(t, "expert2", dir2.SelectedExpertRole)
	require.Equal(t, "add regression test for the split path", dir2.SelectedPlan)

	approve, err := buildNibArbitrationDirective(card, RespondDecisionRequest{SelectedOption: "approve_e2"})
	require.NoError(t, err)
	require.Equal(t, runner.ArbitrationDirectiveApproveE2, approve.Action)
	require.Equal(t, uint64(12), approve.CheckpointSeq)
	require.Equal(t, strings.Repeat("a", 40), approve.FinalSHA)
}

func TestIssue112_DuoReviewOverrideConfirmation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := &issue112FakeNibClient{}
	srv := &Server{cfg: Config{NibClient: fake}}

	event := issue112OutcomeEventWithArbitration(t, "evt-112-override", runner.ArbitrationDecisionPayload{
		TriggerRound:      4,
		RouteReason:       "duo_review both experts overrule QC",
		QCSummary:         "QC finding was a false positive",
		IsOverrideConfirm: true,
		Expert1: &internalsession.ArbitratorOpinion{
			ExpertRole: "expert1",
			Verdict:    internalsession.ArbitratorVerdictOverruleQC,
			Summary:    "QC finding is invalid",
		},
		Expert2: &internalsession.ArbitratorOpinion{
			ExpertRole: "expert2",
			Verdict:    internalsession.ArbitratorVerdictOverruleQC,
			Summary:    "confirmed false positive",
		},
		ResultJSON:    json.RawMessage(`{"scope":"ok"}`),
		CheckpointSeq: 21,
		FinalSHA:      strings.Repeat("b", 40),
	})
	require.NoError(t, srv.handleNibTaskEvent(ctx, event))
	require.Len(t, fake.created, 1)

	req := fake.created[0]
	require.Contains(t, req.Prompt, "experts agree that QC was wrong")
	card := issue112HydrateCard(req)
	require.Equal(t, run.DecisionKindArbitration, card.Kind)
	require.Equal(t, []string{"approve_e2", "clarify_and_rework"}, card.Options)
	require.Equal(t, "approve_e2", card.Recommended)
	require.NotNil(t, card.Arbitration)
	require.True(t, card.Arbitration.IsOverrideConfirm)

	dir, err := buildNibArbitrationDirective(card, RespondDecisionRequest{SelectedOption: "approve_e2"})
	require.NoError(t, err)
	require.Equal(t, runner.ArbitrationDirectiveApproveE2, dir.Action)
	require.Equal(t, uint64(21), dir.CheckpointSeq)
	require.Equal(t, strings.Repeat("b", 40), dir.FinalSHA)
	require.JSONEq(t, `{"scope":"ok"}`, string(dir.ResultJSON))
}

func TestIssue112_DuoReviewBudgetExhaustionFailDirective(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := &issue112FakeNibClient{}
	srv := &Server{cfg: Config{NibClient: fake}}

	event := issue112OutcomeEventWithArbitration(t, "evt-112-budget", runner.ArbitrationDecisionPayload{
		TriggerRound:      5,
		RouteReason:       "duo_review budget exhausted after 2 of 2 consultations",
		QCSummary:         "QC still sees one issue",
		IsBudgetExhausted: true,
		ArbitrationsUsed:  2,
		MaxArbitrations:   2,
		Expert1: &internalsession.ArbitratorOpinion{
			ExpertRole: "expert1",
			Verdict:    internalsession.ArbitratorVerdictUpholdQC,
			Summary:    "issue remains",
		},
		ResultJSON:    json.RawMessage(`{"ok":true}`),
		CheckpointSeq: 30,
		FinalSHA:      strings.Repeat("c", 40),
	})
	require.NoError(t, srv.handleNibTaskEvent(ctx, event))
	require.Len(t, fake.created, 1)

	req := fake.created[0]
	require.Contains(t, req.Prompt, "budget exhausted (2/2)")
	card := issue112HydrateCard(req)
	require.Equal(t, []string{"approve_e2", "clarify_and_rework", "fail"}, card.Options)
	require.NotNil(t, card.Arbitration)
	require.True(t, card.Arbitration.IsBudgetExhausted)

	dir, err := buildNibArbitrationDirective(card, RespondDecisionRequest{SelectedOption: "fail", AnswerText: "stop the run"})
	require.NoError(t, err)
	require.Equal(t, runner.ArbitrationDirectiveFail, dir.Action)
	require.Equal(t, "stop the run", dir.HumanFeedback)
	require.Equal(t, 5, dir.TriggerRound)
}

func issue112AssertDuplicateConflict(t *testing.T, ctx context.Context) {
	t.Helper()
	hub := NewWSHub(defaultWSClientBuffer)
	t.Cleanup(hub.Close)
	_, ch, ok := hub.subscribe("run-1", map[string]struct{}{run.DefaultRunEventsTopic: {}}, nil)
	require.True(t, ok)

	fake := &issue112FakeNibClient{}
	srv := &Server{cfg: Config{NibClient: fake}, hub: hub}
	first := issue112OutcomeEvent(t, "evt-112-dup-1", issue112RequestDecisionPayload())
	require.NoError(t, srv.handleNibTaskEvent(ctx, first))
	second := issue112OutcomeEvent(t, "evt-112-dup-2", issue112RequestDecisionPayload())
	require.NoError(t, srv.handleNibTaskEvent(ctx, second))

	require.Equal(t, 2, fake.createCalls, "the duplicate delivery must reach CreateDecision and hit the 409 conflict")
	require.Len(t, fake.created, 1, "the conflicting create must not duplicate the stored card")

	frames := issue112ReadHubFrames(t, ch, 3)
	require.Equal(t, 1, issue112CountFrameType(frames, "decision_requested"))
	require.Equal(t, 2, issue112CountFrameType(frames, "node_status"))
}

func TestIssue112_DuplicateOutcomeConflictEmitsNoDuplicateDecisionRequested(t *testing.T) {
	t.Parallel()
	issue112AssertDuplicateConflict(t, context.Background())
}

func TestIssue112_DecisionRequestedBroadcastOnWSHub(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	hub := NewWSHub(defaultWSClientBuffer)
	t.Cleanup(hub.Close)
	_, ch, ok := hub.subscribe("run-1", map[string]struct{}{run.DefaultRunEventsTopic: {}}, nil)
	require.True(t, ok)

	fake := &issue112FakeNibClient{}
	srv := &Server{cfg: Config{NibClient: fake}, hub: hub}
	require.NoError(t, srv.handleNibTaskEvent(ctx, issue112OutcomeEvent(t, "evt-112-broadcast", issue112RequestDecisionPayload())))
	require.Len(t, fake.created, 1)
	req := fake.created[0]

	frames := issue112ReadHubFrames(t, ch, 2)
	var requested *WSEvent
	statusCount := 0
	for index := range frames {
		switch frames[index].Type {
		case "node_status":
			statusCount++
		case "decision_requested":
			requested = &frames[index]
		}
	}
	require.Equal(t, 1, statusCount)
	require.NotNil(t, requested)
	require.Equal(t, run.DefaultRunEventsTopic, requested.Topic)
	require.Equal(t, "run-1", requested.RunID)
	require.Equal(t, "worker.alpha", requested.NodeAddr)
	require.Equal(t, uint64(2), requested.Epoch)
	require.Equal(t, issue112FixedTime, requested.Timestamp)

	var payload struct {
		Kind         string   `json:"kind"`
		CardID       string   `json:"card_id"`
		RunID        string   `json:"run_id"`
		NodeAddr     string   `json:"node_addr"`
		Namespace    string   `json:"namespace"`
		Epoch        uint64   `json:"epoch"`
		TaskID       string   `json:"task_id"`
		DecisionKind string   `json:"decision_kind"`
		Category     string   `json:"category"`
		Tags         []string `json:"tags"`
		HasWidget    bool     `json:"has_widget"`
		DeepLink     string   `json:"deeplink"`
	}
	require.NoError(t, json.Unmarshal(requested.Payload, &payload))
	require.Equal(t, "decision_requested", payload.Kind)
	require.Equal(t, req.ID, payload.CardID)
	require.Equal(t, "run-1", payload.RunID)
	require.Equal(t, "worker.alpha", payload.NodeAddr)
	require.Equal(t, nibDecisionOwnerNamespace, payload.Namespace)
	require.Equal(t, uint64(2), payload.Epoch)
	require.Equal(t, "task-112-1", payload.TaskID)
	require.Equal(t, string(run.DecisionKindRequestDecision), payload.DecisionKind)
	require.Equal(t, string(session.DecisionCategoryArchitecture), payload.Category)
	require.Equal(t, []string{"storage", "db"}, payload.Tags)
	require.True(t, payload.HasWidget)
	require.Equal(t, fmt.Sprintf("/decisions/%s?run=run-1&node=worker.alpha", req.ID), payload.DeepLink)
}

func TestIssue112_DecisionRequestedObservedByEventIngestor(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                string
		priorRunObservation bool
		legacyReadOutage    bool
	}{
		{name: "live nib only card after prior run status", priorRunObservation: true},
		{name: "live nib only card as first observation", priorRunObservation: false},
		{
			name:                "live nib only card preserves run projection during legacy read outage",
			priorRunObservation: true,
			legacyReadOutage:    true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			issue112AssertNibOnlySEPFlow(t, tc.priorRunObservation, tc.legacyReadOutage)
		})
	}
}

func issue112AssertNibOnlySEPFlow(t *testing.T, priorRunObservation, legacyReadOutage bool) {
	t.Helper()
	ctx := context.Background()
	real := startRealNibTestServer(t, nil)
	issue112SeedWaitingHumanTask(t, real)
	journal := mcpjournal.NewMemoryJournal()
	journal.SetClock(func() time.Time { return issue112FixedTime })

	inner := &issue112NibBackend{state: &run.GetRunStateResp{
		RunID:     "run-1",
		Namespace: "team-a",
		Status:    run.RunStatusWaitingHuman,
		Nodes: []run.NodeRunSummary{{
			Address:          "worker.alpha",
			CanonicalAddress: "worker.alpha",
			Kind:             "worker",
			Status:           run.StatusWaitingHuman,
			CurrentEpoch:     2,
		}},
	}}
	caching := NewCachingBackend(inner, StateCacheOptions{})
	client := nibclient.New(real.ts.URL, nibTestToken)
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		NibClient:  client,
		Backend:    caching,
		MCPJournal: journal,
	})
	require.NoError(t, err)
	require.NotNil(t, srv.mcpEvents)

	_, ch, ok := srv.hub.subscribe("run-1", map[string]struct{}{run.DefaultRunEventsTopic: {}}, nil)
	require.True(t, ok)
	if priorRunObservation {
		require.NoError(t, srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic, []byte(`{"run_id":"run-1","status":"WAITING_HUMAN"}`)))
		baselineFrames := issue112ReadHubFrames(t, ch, 1)
		require.Zero(t, issue112CountFrameType(baselineFrames, "decision_requested"))
	}
	tail, err := srv.mcpEvents.Poll(ctx, mcpserver.PollRequest{Name: mcpserver.EventDecisionRequested})
	require.NoError(t, err)
	priorCursor := tail.Cursor
	require.NotEmpty(t, priorCursor)
	runTail, err := srv.mcpEvents.Poll(ctx, mcpserver.PollRequest{})
	require.NoError(t, err)
	runCursor := runTail.Cursor
	require.NotEmpty(t, runCursor)

	if legacyReadOutage {
		inner.setListFailure(true)
	}

	outcome := issue112OutcomeEvent(t, "evt-live-1", issue112RequestDecisionPayload())
	raw, err := json.Marshal(outcome)
	require.NoError(t, err)
	require.NoError(t, srv.HandlePubSubEvent(ctx, task.TopicTaskLogs, raw))

	cardID := deterministicWorkerDecisionID("task-112-1", 1, 1)
	_, found, err := real.store.Get(ctx, cardID)
	require.NoError(t, err)
	require.True(t, found)
	frames := issue112ReadHubFrames(t, ch, 2)
	require.Equal(t, 1, issue112CountFrameType(frames, "decision_requested"))

	page, err := srv.mcpEvents.Poll(ctx, mcpserver.PollRequest{
		Name:   mcpserver.EventDecisionRequested,
		Cursor: &priorCursor,
	})
	require.NoError(t, err)
	require.Len(t, page.Events, 1)
	require.Equal(t, "evt_decreq_run-1_"+cardID, page.Events[0].EventID)
	require.Equal(t, mcpserver.EventDecisionRequested, page.Events[0].Name)
	var data map[string]any
	require.NoError(t, json.Unmarshal(page.Events[0].Data, &data))
	require.Equal(t, cardID, data["card_id"])
	require.Equal(t, "run-1", data["run_id"])
	require.Equal(t, "worker.alpha", data["node_addr"])
	require.Equal(t, "team-a", data["namespace"])
	require.Equal(t, true, data["has_widget"])
	_, hasWidgetHTML := data["widget_html"]
	require.False(t, hasWidgetHTML)

	if legacyReadOutage {
		// Once the legacy decision read recovers, replaying the same run status must not diff the
		// decision publication's projection into phantom run transitions.
		inner.setListFailure(false)
		require.NoError(t, srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic, []byte(`{"run_id":"run-1","status":"WAITING_HUMAN"}`)))
		restoredFrames := issue112ReadHubFrames(t, ch, 1)
		require.Zero(t, issue112CountFrameType(restoredFrames, "decision_requested"))
		runPage, err := srv.mcpEvents.Poll(ctx, mcpserver.PollRequest{
			Name:   mcpserver.EventRunStateChanged,
			Cursor: &runCursor,
		})
		require.NoError(t, err)
		require.Empty(t, runPage.Events)
	}

	replay := issue112OutcomeEvent(t, "evt-live-2", issue112RequestDecisionPayload())
	raw, err = json.Marshal(replay)
	require.NoError(t, err)
	require.NoError(t, srv.HandlePubSubEvent(ctx, task.TopicTaskLogs, raw))
	replayFrames := issue112ReadHubFrames(t, ch, 1)
	require.Equal(t, "node_status", replayFrames[0].Type)
	select {
	case extra := <-ch:
		t.Fatalf("unexpected hub frame after duplicate replay: %s", extra)
	default:
	}
	again, err := srv.mcpEvents.Poll(ctx, mcpserver.PollRequest{
		Name:   mcpserver.EventDecisionRequested,
		Cursor: &priorCursor,
	})
	require.NoError(t, err)
	require.Len(t, again.Events, 1)
	require.Equal(t, page.Events[0].EventID, again.Events[0].EventID)
	nextCursor := page.Cursor
	tailPage, err := srv.mcpEvents.Poll(ctx, mcpserver.PollRequest{
		Name:   mcpserver.EventDecisionRequested,
		Cursor: &nextCursor,
	})
	require.NoError(t, err)
	require.Empty(t, tailPage.Events)
}

func TestIssue112_DuplicateOutcomeDoesNotOverwritePersistedWidgetBlob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	real := startRealNibTestServer(t, nil)
	issue112SeedWaitingHumanTask(t, real)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	backend := &issue112NibBackend{state: &run.GetRunStateResp{
		RunID:     "run-1",
		Namespace: "default",
		Status:    run.RunStatusWaitingHuman,
		Nodes: []run.NodeRunSummary{{
			Address:          "worker.alpha",
			CanonicalAddress: "worker.alpha",
			Kind:             "worker",
			Status:           run.StatusWaitingHuman,
			CurrentEpoch:     2,
		}},
	}}
	client := nibclient.New(real.ts.URL, nibTestToken)
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		NibClient:  client,
		Backend:    backend,
		BlobStore:  store,
	})
	require.NoError(t, err)
	_, ch, ok := srv.hub.subscribe("run-1", map[string]struct{}{run.DefaultRunEventsTopic: {}}, nil)
	require.True(t, ok)

	const originalHTML = `<p>Original — 東京 & Zürich</p>`
	const conflictingHTML = `<p>Conflicting replay</p>`
	firstPayload := issue112RequestDecisionPayload()
	firstPayload.DecisionRequest.WidgetHTML = originalHTML
	raw, err := json.Marshal(issue112OutcomeEvent(t, "evt-widget-1", firstPayload))
	require.NoError(t, err)
	require.NoError(t, srv.HandlePubSubEvent(ctx, task.TopicTaskLogs, raw))

	cardID := deterministicWorkerDecisionID("task-112-1", 1, 1)
	sum := sha256.Sum256([]byte(originalHTML))
	wantSHA := hex.EncodeToString(sum[:])
	wantKey := fmt.Sprintf("runs/run-1/decisions/%s/widget.html", cardID)
	saved, found, err := real.store.Get(ctx, cardID)
	require.NoError(t, err)
	require.True(t, found)
	var savedMeta nibWorkerDecisionMetadata
	require.NoError(t, json.Unmarshal(saved.Metadata, &savedMeta))
	require.Equal(t, wantKey, savedMeta.WidgetBlobKey)
	require.Equal(t, wantSHA, savedMeta.WidgetSHA256)
	require.Empty(t, savedMeta.WidgetHTML)
	require.True(t, savedMeta.HasWidget)

	firstFrames := issue112ReadHubFrames(t, ch, 2)
	require.Equal(t, 1, issue112CountFrameType(firstFrames, "decision_requested"))

	secondPayload := issue112RequestDecisionPayload()
	secondPayload.DecisionRequest.WidgetHTML = conflictingHTML
	raw, err = json.Marshal(issue112OutcomeEvent(t, "evt-widget-2", secondPayload))
	require.NoError(t, err)
	require.NoError(t, srv.HandlePubSubEvent(ctx, task.TopicTaskLogs, raw))
	conflictFrames := issue112ReadHubFrames(t, ch, 1)
	require.Equal(t, "node_status", conflictFrames[0].Type)
	select {
	case extra := <-ch:
		t.Fatalf("unexpected hub frame after duplicate conflict: %s", extra)
	default:
	}

	persisted, err := client.ListDecisions(ctx)
	require.NoError(t, err)
	require.Len(t, persisted.Decisions, 1)
	require.Equal(t, cardID, persisted.Decisions[0].ID)
	after, found, err := real.store.Get(ctx, cardID)
	require.NoError(t, err)
	require.True(t, found)
	var afterMeta nibWorkerDecisionMetadata
	require.NoError(t, json.Unmarshal(after.Metadata, &afterMeta))
	require.Equal(t, wantKey, afterMeta.WidgetBlobKey)
	require.Equal(t, wantSHA, afterMeta.WidgetSHA256)

	meta, err := store.Stat(ctx, wantKey)
	require.NoError(t, err)
	require.Equal(t, wantSHA, meta.SHA256)
	rc, _, err := store.Get(ctx, wantKey, wantSHA)
	require.NoError(t, err)
	body, readErr := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, readErr)
	require.Equal(t, originalHTML, string(body))

	public := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(public.Close)
	ticketURL := fmt.Sprintf("%s/api/v1/runs/run-1/decisions/%s/widget-ticket", public.URL, cardID)
	ticketReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ticketURL, nil)
	require.NoError(t, err)
	ticketResp, err := public.Client().Do(ticketReq)
	require.NoError(t, err)
	var minted struct {
		Ticket string `json:"ticket"`
	}
	require.NoError(t, json.NewDecoder(ticketResp.Body).Decode(&minted))
	require.NoError(t, ticketResp.Body.Close())
	require.Equal(t, http.StatusOK, ticketResp.StatusCode)
	require.NotEmpty(t, minted.Ticket)

	widgetURL := fmt.Sprintf(
		"%s/api/v1/runs/run-1/decisions/%s/widget?ticket=%s",
		public.URL, cardID, url.QueryEscape(minted.Ticket),
	)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, widgetURL, nil)
	require.NoError(t, err)
	resp, err := public.Client().Do(httpReq)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	widgetBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(widgetBody))
	require.Equal(t, originalHTML, string(widgetBody))
	require.Equal(t, ArtifactPreviewCSP, resp.Header.Get("Content-Security-Policy"))
}

func TestIssue112_DecisionRequestedDeepLinkRoundTripsDynamicAddress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	hub := NewWSHub(defaultWSClientBuffer)
	t.Cleanup(hub.Close)
	_, ch, ok := hub.subscribe("run-1", map[string]struct{}{run.DefaultRunEventsTopic: {}}, nil)
	require.True(t, ok)
	fake := &issue112FakeNibClient{}
	srv := &Server{cfg: Config{NibClient: fake}, hub: hub}
	const dynamicAddr = "dynamic_worker.fanout[db&cache+#]"
	event := issue112OutcomeEvent(t, "evt-address", issue112RequestDecisionPayload())
	event.NodeAddr = dynamicAddr
	require.NoError(t, srv.handleNibTaskEvent(ctx, event))
	require.Len(t, fake.created, 1)

	frames := issue112ReadHubFrames(t, ch, 2)
	var requested *WSEvent
	for index := range frames {
		if frames[index].Type == "decision_requested" {
			requested = &frames[index]
		}
	}
	require.NotNil(t, requested)
	var payload struct {
		NodeAddr string `json:"node_addr"`
		DeepLink string `json:"deeplink"`
	}
	require.NoError(t, json.Unmarshal(requested.Payload, &payload))
	require.Equal(t, dynamicAddr, payload.NodeAddr)
	parsed, err := url.Parse(payload.DeepLink)
	require.NoError(t, err)
	require.Empty(t, parsed.Fragment)
	require.Equal(t, "run-1", parsed.Query().Get("run"))
	require.Equal(t, dynamicAddr, parsed.Query().Get("node"))
	require.Equal(t, "/decisions/"+fake.created[0].ID, parsed.Path)
}

func TestIssue112_Adversarial(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tests := []struct {
		name string
		run  func(t *testing.T, ctx context.Context)
	}{
		{
			name: "positive rich metadata round-trips through DecisionCard",
			run: func(t *testing.T, ctx context.Context) {
				fake := &issue112FakeNibClient{}
				srv := &Server{cfg: Config{NibClient: fake}}
				require.NoError(t, srv.handleNibTaskEvent(ctx, issue112OutcomeEvent(t, "evt-112-adv-pos", issue112RequestDecisionPayload())))
				require.Len(t, fake.created, 1)
				card := issue112HydrateCard(fake.created[0])
				require.Equal(t, "strong consistency", card.RecommendedReason)
				require.Equal(t, map[string]string{"postgres": "managed", "sqlite": "local"}, card.OptionHints)
				require.Len(t, card.Questions, 1)
				require.True(t, card.HasWidget)
				require.Equal(t, issue112WidgetHTML, card.WidgetHTML)
			},
		},
		{
			name: "negative blob upload failure falls back to inline HTML",
			run: func(t *testing.T, ctx context.Context) {
				fake := &issue112FakeNibClient{}
				srv := &Server{cfg: Config{NibClient: fake, BlobStore: issue112FailingBlobStore{}}}
				require.NoError(t, srv.handleNibTaskEvent(ctx, issue112OutcomeEvent(t, "evt-112-adv-fail", issue112RequestDecisionPayload())))
				require.Len(t, fake.created, 1)
				meta := issue112DecodeMetadata(t, fake.created[0])
				require.Equal(t, issue112WidgetHTML, meta.WidgetHTML)
				require.True(t, meta.HasWidget)
				require.Empty(t, meta.WidgetBlobKey)
				require.Empty(t, meta.WidgetSHA256)
				card := issue112HydrateCard(fake.created[0])
				require.Equal(t, issue112WidgetHTML, card.WidgetHTML)
				require.True(t, card.HasWidget)
			},
		},
		{
			name: "isolation non-waiting outcome creates no card or notification",
			run: func(t *testing.T, ctx context.Context) {
				hub := NewWSHub(defaultWSClientBuffer)
				t.Cleanup(hub.Close)
				_, ch, ok := hub.subscribe("run-1", map[string]struct{}{run.DefaultRunEventsTopic: {}}, nil)
				require.True(t, ok)
				fake := &issue112FakeNibClient{}
				srv := &Server{cfg: Config{NibClient: fake}, hub: hub}
				payload := issue112RequestDecisionPayload()
				payload.Status = model.TaskStatusRunning
				payload.OutcomeStatus = string(runner.StatusSucceeded)
				require.NoError(t, srv.handleNibTaskEvent(ctx, issue112OutcomeEvent(t, "evt-112-adv-running", payload)))
				require.Zero(t, fake.createCalls)
				require.Empty(t, fake.created)
				for {
					select {
					case raw := <-ch:
						var frame WSEvent
						require.NoError(t, json.Unmarshal(raw, &frame))
						require.NotEqual(t, "decision_requested", frame.Type, "non-waiting outcome must not emit decision_requested: %s", raw)
					default:
						return
					}
				}
			},
		},
		{
			name: "idempotency duplicate outcome conflict emits one requested event",
			run: func(t *testing.T, ctx context.Context) {
				issue112AssertDuplicateConflict(t, ctx)
			},
		},
		{
			name: "backward-compat legacy pause outcome keeps pause_for_human card",
			run: func(t *testing.T, ctx context.Context) {
				fake := &issue112FakeNibClient{}
				srv := &Server{cfg: Config{NibClient: fake}}
				event := issue112OutcomeEvent(t, "evt-112-adv-legacy", nibWorkerOutcomePayload{
					Status:        model.TaskStatusWaitingHuman,
					OutcomeStatus: string(runner.StatusWaitingHuman),
					TaskID:        "task-112-1",
					Generation:    1,
					Attempt:       1,
					PauseReason:   "operator input required",
				})
				require.NoError(t, srv.handleNibTaskEvent(ctx, event))
				require.Len(t, fake.created, 1)
				card := issue112HydrateCard(fake.created[0])
				require.Equal(t, run.DecisionKindPauseForHuman, card.Kind)
				require.Equal(t, "operator input required", card.PauseReason)
				require.False(t, card.HasWidget)
				require.Empty(t, card.WidgetHTML)
				require.Empty(t, card.RecommendedReason)
				require.Empty(t, card.OptionHints)
				require.Empty(t, card.Questions)
			},
		},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, ctx)
		})
	}
}
