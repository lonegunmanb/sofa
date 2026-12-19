package minimaldomain

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/session"
)

// nodeActor is the example's local canonical NodeActor adapter. It owns the epoch-fenced node
// state machine and exposes the same DTO methods as the production actor without any dependency on
// the removed legacy stack.
type nodeActor struct {
	dispatcher *miniDispatcher
	notifier   *miniRunNotifier
	clock      func() time.Time

	mu                   sync.Mutex
	runID                string
	nodeAddr             string
	processID            string
	appID                string
	currentEpoch         uint64
	status               run.NodeStatus
	manualPaused         bool
	pausePending         bool
	leaseID              string
	leaseKey             string
	lastError            string
	dispatch             *run.StartOrResumeReq
	checkpoints          []checkpoint.CheckpointRecord
	nextCheckpointSeq    uint64
	decisionCards        []run.DecisionCard
	nextCardSeq          uint64
	pendingInterjections []session.HumanInterjection
	interjectionLog      []run.InterjectionRecord
	nextInterjectionSeq  uint64
	conversation         []session.ConversationEntry
	nextTimelineSeq      uint64
	pendingUnreplied     int
	outcome              *runner.NodeOutcome
	qcLedger             []byte
	afterSteps           []run.NodeAfterStepRecord
}

func newLocalNodeActor(
	dispatcher *miniDispatcher,
	notifier *miniRunNotifier,
	runID string,
	nodeAddr string,
	processID string,
	appID string,
) *nodeActor {
	return &nodeActor{
		dispatcher:      dispatcher,
		notifier:        notifier,
		clock:           func() time.Time { return time.Now().UTC() },
		runID:           runID,
		nodeAddr:        nodeAddr,
		processID:       processID,
		appID:           appID,
		currentEpoch:    1,
		status:          run.StatusPending,
		nextTimelineSeq: 1,
	}
}

func (n *nodeActor) now() time.Time {
	if n.clock != nil {
		return n.clock()
	}
	return time.Now().UTC()
}

func (n *nodeActor) StartOrResume(ctx context.Context, req *run.StartOrResumeReq) (*run.StartOrResumeResp, error) {
	if req == nil {
		return nil, fmt.Errorf("start or resume: request is required")
	}
	n.mu.Lock()
	if req.RunID != "" {
		n.runID = req.RunID
	}
	if req.NodeAddr != "" {
		n.nodeAddr = req.NodeAddr
	}
	if n.status == run.StatusRunning && !n.manualPaused && !req.ForceResume {
		resp := &run.StartOrResumeResp{
			Accepted: true, Epoch: n.currentEpoch, Status: n.status,
			LeaseID: n.leaseID, WorkerProcessID: n.processID, WorkerAppID: n.appID,
		}
		n.mu.Unlock()
		return resp, nil
	}
	wasDispatched := n.dispatch != nil
	shouldAdvance := n.manualPaused || n.status == run.StatusWaitingHuman ||
		n.status == run.StatusPaused || n.status == run.StatusFailed ||
		(req.ForceResume && (n.status == run.StatusRunning || n.status == run.StatusSucceeded))
	if shouldAdvance || (!wasDispatched && n.currentEpoch == 0) {
		n.currentEpoch++
	}
	if n.currentEpoch == 0 {
		n.currentEpoch = 1
	}
	n.dispatch = cloneStartRequest(req)
	n.manualPaused = false
	n.pausePending = false
	n.leaseID = ""
	n.leaseKey = ""
	n.lastError = ""
	n.status = run.StatusQueuedSlot
	epoch := n.currentEpoch
	n.mu.Unlock()

	if err := n.dispatchCurrentEpoch(ctx, epoch, false); err != nil {
		return &run.StartOrResumeResp{ //nolint:nilerr // dispatch failures are surfaced in the typed response.
			Accepted: false, Epoch: epoch, Status: run.StatusFailed, ErrorMessage: err.Error(),
		}, nil
	}
	n.mu.Lock()
	resp := &run.StartOrResumeResp{
		Accepted: true, Epoch: n.currentEpoch, Status: n.status,
		LeaseID: n.leaseID, WorkerProcessID: n.processID, WorkerAppID: n.appID,
	}
	n.mu.Unlock()
	return resp, nil
}

func (n *nodeActor) dispatchCurrentEpoch(ctx context.Context, epoch uint64, notifyRunning bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	n.mu.Lock()
	if n.currentEpoch != epoch || n.dispatch == nil {
		n.mu.Unlock()
		return fmt.Errorf("stale epoch %d", epoch)
	}
	leaseID := fmt.Sprintf("lease-%s-%d", n.nodeAddr, epoch)
	leaseKey := leaseID
	n.leaseID = leaseID
	n.leaseKey = leaseKey
	n.status = run.StatusRunning
	req := buildExecuteNodeRequest(n.dispatch, n.processID, leaseID, leaseKey, epoch)
	n.mu.Unlock()

	resp, err := n.dispatcher.StartNode(ctx, n.appID, req)
	if err == nil && (resp.Accepted || resp.AlreadyRunning) {
		if notifyRunning {
			n.notifyIfRunning(epoch, req)
		}
		return nil
	}
	if err == nil {
		err = fmt.Errorf("worker rejected start_node")
	}
	n.mu.Lock()
	if n.currentEpoch == epoch {
		n.status = run.StatusFailed
		n.lastError = err.Error()
		n.leaseID = ""
		n.leaseKey = ""
	}
	n.mu.Unlock()
	return err
}

func (n *nodeActor) notifyIfRunning(epoch uint64, req runner.ExecuteNodeRequest) {
	n.mu.Lock()
	if n.currentEpoch != epoch || n.status != run.StatusRunning {
		n.mu.Unlock()
		return
	}
	event := run.NodeEventNotification{
		RunID: n.runID, NodeAddr: n.nodeAddr, Epoch: epoch,
		Status: run.StatusRunning, OccurredAt: n.now(),
	}
	n.mu.Unlock()
	_ = req
	_ = n.notifier.NotifyNodeEvent(context.Background(), event)
}

func buildExecuteNodeRequest(
	req *run.StartOrResumeReq,
	processID, leaseID, leaseKey string,
	epoch uint64,
) runner.ExecuteNodeRequest {
	return runner.ExecuteNodeRequest{
		ProcessID: processID, LeaseID: leaseID, LeaseKey: leaseKey,
		RunID: req.RunID, NodeAddr: req.NodeAddr, Epoch: epoch,
		RepoURL: req.RepoURL, BasedSource: req.BasedSource, BaseSHA: req.BaseSHA,
		Auth: req.Auth, Worker: slices.Clone(req.Worker),
		SystemPrompt: req.SystemPrompt, Prompt: req.Prompt, QCPrompt: req.QCPrompt,
		Sandboxes: req.Sandboxes, Harnesses: req.Harnesses, ModelProviders: req.ModelProviders,
		MCPServers: req.MCPServers, MCPResources: req.MCPResources, Tools: req.Tools,
		ToolEnvs: req.ToolEnvs, Imports: req.Imports, BundlePath: req.BundlePath,
		TargetPlatform:       req.TargetPlatform,
		MaxGatekeeperReworks: req.MaxGatekeeperReworks, MaxArtifactReworks: req.MaxArtifactReworks,
	}
}

func cloneStartRequest(req *run.StartOrResumeReq) *run.StartOrResumeReq {
	if req == nil {
		return nil
	}
	cloned := *req
	cloned.Worker = slices.Clone(req.Worker)
	return &cloned
}

func (n *nodeActor) PauseNode(ctx context.Context, req *run.PauseNodeReq) (*run.PauseNodeResp, error) {
	if req == nil {
		req = &run.PauseNodeReq{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	n.mu.Lock()
	if n.status != run.StatusRunning && n.status != run.StatusQueuedSlot {
		n.manualPaused = true
		if n.status == run.StatusPending || n.status == run.StatusArmed {
			n.status = run.StatusPaused
		}
		n.pausePending = false
		n.leaseID = ""
		n.leaseKey = ""
		resp := &run.PauseNodeResp{
			Paused: true, Epoch: n.currentEpoch, Status: n.status,
		}
		n.mu.Unlock()
		return resp, nil
	}
	n.manualPaused = true
	epoch := n.currentEpoch
	if req.Force {
		// Advance the epoch before aborting so a late outcome from the aborted attempt
		// is rejected as stale instead of reopening the paused node.
		n.currentEpoch++
		newEpoch := n.currentEpoch
		n.status = run.StatusPaused
		n.pausePending = false
		n.leaseID = ""
		n.leaseKey = ""
		n.lastError = req.Reason
		runID := n.runID
		nodeAddr := n.nodeAddr
		n.mu.Unlock()
		_, _ = n.dispatcher.AbortNode(context.Background(), n.appID, runner.AbortNodeRequest{
			RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
		})
		return &run.PauseNodeResp{Paused: true, Epoch: newEpoch, Status: run.StatusPaused}, nil
	}
	n.pausePending = true
	status := n.status
	n.mu.Unlock()

	resp, err := n.dispatcher.PauseNode(ctx, n.appID, runner.PauseNodeRequest{
		RunID: n.runID, NodeAddr: n.nodeAddr, Epoch: epoch,
	})
	if err != nil || !resp.Accepted {
		return &run.PauseNodeResp{ //nolint:nilerr // cooperative pause failures are reported as pending in the response.
			Paused: false, Epoch: epoch, Status: status, PausePending: true,
		}, nil
	}
	return &run.PauseNodeResp{
		Paused: false, Epoch: epoch, Status: run.StatusRunning, PausePending: true,
	}, nil
}

func (n *nodeActor) AdvanceForRework(_ context.Context, req *run.AdvanceForReworkReq) (*run.AdvanceForReworkResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if req != nil && req.ExpectedEpoch != 0 && req.ExpectedEpoch != n.currentEpoch {
		return nil, fmt.Errorf("advance for rework: stale epoch %d", req.ExpectedEpoch)
	}
	n.currentEpoch++
	n.status = run.StatusQueuedSlot
	n.manualPaused = false
	n.pausePending = false
	n.leaseID = ""
	n.leaseKey = ""
	n.lastError = ""
	n.outcome = nil
	if req != nil && req.ClearCheckpoints {
		n.checkpoints = nil
	}
	return &run.AdvanceForReworkResp{Epoch: n.currentEpoch, Status: n.status}, nil
}

func (n *nodeActor) ResetForRerun(_ context.Context, req *run.ResetForRerunReq) (*run.ResetForRerunResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.currentEpoch++
	n.status = run.StatusPending
	n.manualPaused = false
	n.pausePending = false
	n.leaseID = ""
	n.leaseKey = ""
	n.lastError = ""
	n.outcome = nil
	if req != nil {
		if req.ClearInterjections {
			n.pendingInterjections = nil
		}
		if req.ClearConversation {
			n.conversation = nil
			n.nextTimelineSeq = 1
		}
	}
	return &run.ResetForRerunResp{Epoch: n.currentEpoch, Status: n.status}, nil
}

func (n *nodeActor) ReportNodeOutcome(_ context.Context, req *runner.NodeOutcomeReport) (*run.ReportNodeOutcomeResp, error) {
	if req == nil {
		return nil, fmt.Errorf("report node outcome: report is required")
	}
	now := n.now()
	n.mu.Lock()
	if req.Epoch != n.currentEpoch || (n.leaseID != "" && req.LeaseID != "" && req.LeaseID != n.leaseID) {
		resp := &run.ReportNodeOutcomeResp{
			Accepted: false, StaleEpoch: true, CurrentEpoch: n.currentEpoch, Status: n.status,
		}
		n.mu.Unlock()
		return resp, nil
	}
	n.leaseID = ""
	n.leaseKey = ""
	if req.Aborted {
		resp := &run.ReportNodeOutcomeResp{
			Accepted: false, IgnoredAborted: true, CurrentEpoch: n.currentEpoch, Status: n.status,
		}
		n.mu.Unlock()
		return resp, nil
	}
	outcome := req.Outcome
	if req.ErrMessage != "" && outcome.FailureReason == "" {
		outcome.FailureReason = req.ErrMessage
	}
	var card *run.DecisionCard
	switch outcome.Status {
	case runner.StatusSucceeded:
		n.applySucceededOutcome(&outcome, now)
	case runner.StatusPaused:
		if n.status == run.StatusRunning {
			n.status = run.StatusPaused
			n.manualPaused = true
			n.pausePending = false
			n.lastError = ""
			n.outcome = cloneNodeOutcome(&outcome)
		}
	case runner.StatusWaitingHuman:
		n.status = run.StatusWaitingHuman
		n.pausePending = false
		n.lastError = ""
		n.outcome = cloneNodeOutcome(&outcome)
		card = n.appendDecisionCardLocked(outcome.DecisionRequest, now)
	default:
		n.status = run.StatusFailed
		n.pausePending = false
		n.lastError = fallbackReason(&outcome)
		n.outcome = cloneNodeOutcome(&outcome)
	}
	event := run.NodeEventNotification{
		RunID: n.runID, NodeAddr: n.nodeAddr, Epoch: n.currentEpoch,
		Status: n.status, Outcome: cloneNodeOutcome(&outcome), DecisionCard: cloneCardPtr(card),
		ErrorMessage: n.lastError, OccurredAt: now,
	}
	resp := &run.ReportNodeOutcomeResp{
		Accepted: true, CurrentEpoch: n.currentEpoch, Status: n.status, DecisionCard: cloneCardPtr(card),
	}
	n.mu.Unlock()
	_ = n.notifier.NotifyNodeEvent(context.Background(), event)
	return resp, nil
}

func (n *nodeActor) applySucceededOutcome(outcome *runner.NodeOutcome, _ time.Time) {
	n.status = run.StatusSucceeded
	n.manualPaused = false
	n.pausePending = false
	n.lastError = ""
	n.outcome = cloneNodeOutcome(outcome)
	for i := range n.decisionCards {
		if n.decisionCards[i].Status == run.DecisionStatusPending {
			n.decisionCards[i].Status = run.DecisionStatusInvalidated
			n.decisionCards[i].InvalidatedReason = "node succeeded"
		}
	}
}

func fallbackReason(outcome *runner.NodeOutcome) string {
	if outcome.FailureReason != "" {
		return outcome.FailureReason
	}
	if outcome.FallbackReason != "" {
		return outcome.FallbackReason
	}
	return fmt.Sprintf("node failed with status %s", outcome.Status)
}

func (n *nodeActor) appendDecisionCardLocked(
	req *session.DecisionRequest,
	now time.Time,
) *run.DecisionCard {
	if req == nil {
		req = &session.DecisionRequest{Question: "Human decision required"}
	}
	for i := range n.decisionCards {
		if n.decisionCards[i].Status == run.DecisionStatusPending {
			n.decisionCards[i].Status = run.DecisionStatusInvalidated
			n.decisionCards[i].InvalidatedReason = "superseded by a newer decision request"
		}
	}
	n.nextCardSeq++
	card := run.DecisionCard{
		CardID: fmt.Sprintf("card-%s-%d", strings.ReplaceAll(n.nodeAddr, ".", "-"), n.nextCardSeq),
		RunID:  n.runID, NodeAddr: n.nodeAddr, Epoch: n.currentEpoch,
		Kind: run.DecisionKindRequestDecision, Status: run.DecisionStatusPending,
		Question: req.Question, Context: req.Context, Options: slices.Clone(req.Options),
		Recommended: req.Recommended, Category: req.Category, Tags: slices.Clone(req.Tags),
		RecommendedReason: req.RecommendedReason, OptionHints: cloneOptionHints(req.OptionHints),
		Questions: slices.Clone(req.Questions),
		Snapshot:  &run.DecisionContextSnapshot{NodeKind: "worker"},
		CreatedAt: now, UpdatedAt: now,
	}
	n.decisionCards = append(n.decisionCards, card)
	n.appendConversationEntryLocked(session.ConversationKindDecisionRequest, req.Question, func(e *session.ConversationEntry) {
		e.CardID = card.CardID
		e.DecisionKind = string(card.Kind)
		e.Question = card.Question
		e.Context = card.Context
		e.Options = slices.Clone(card.Options)
		e.Recommended = card.Recommended
	}, now)
	return &n.decisionCards[len(n.decisionCards)-1]
}

func cloneOptionHints(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneCardPtr(card *run.DecisionCard) *run.DecisionCard {
	if card == nil {
		return nil
	}
	cloned := cloneDecisionCard(*card)
	return &cloned
}

func cloneDecisionCard(card run.DecisionCard) run.DecisionCard {
	card.Options = slices.Clone(card.Options)
	card.TrapOptions = slices.Clone(card.TrapOptions)
	card.Tags = slices.Clone(card.Tags)
	card.ArtifactIDs = slices.Clone(card.ArtifactIDs)
	card.Artifacts = slices.Clone(card.Artifacts)
	card.Questions = slices.Clone(card.Questions)
	card.OptionHints = cloneOptionHints(card.OptionHints)
	if card.Answers != nil {
		answers := make(map[string]run.DecisionAnswer, len(card.Answers))
		for k, v := range card.Answers {
			answers[k] = v
		}
		card.Answers = answers
	}
	if card.AnsweredAt != nil {
		t := *card.AnsweredAt
		card.AnsweredAt = &t
	}
	return card
}

func cloneNodeOutcome(outcome *runner.NodeOutcome) *runner.NodeOutcome {
	if outcome == nil {
		return nil
	}
	cloned := *outcome
	cloned.Artifacts = slices.Clone(outcome.Artifacts)
	cloned.FallbackArtifacts = slices.Clone(outcome.FallbackArtifacts)
	cloned.ResultJSON = slices.Clone(outcome.ResultJSON)
	if outcome.DecisionRequest != nil {
		dr := *outcome.DecisionRequest
		dr.Options = slices.Clone(dr.Options)
		dr.Tags = slices.Clone(dr.Tags)
		dr.OptionHints = cloneOptionHints(dr.OptionHints)
		dr.Questions = slices.Clone(dr.Questions)
		cloned.DecisionRequest = &dr
	}
	return &cloned
}

func (n *nodeActor) SubmitDecision(ctx context.Context, req *run.SubmitDecisionReq) (*run.SubmitDecisionResp, error) {
	if req == nil {
		return nil, fmt.Errorf("submit decision: request is required")
	}
	now := n.now()
	n.mu.Lock()
	idx := -1
	for i := range n.decisionCards {
		if n.decisionCards[i].CardID == req.CardID {
			idx = i
			break
		}
	}
	if idx < 0 {
		n.mu.Unlock()
		return nil, fmt.Errorf("decision card %q not found", req.CardID)
	}
	if n.decisionCards[idx].Status != run.DecisionStatusPending {
		n.mu.Unlock()
		return nil, fmt.Errorf("decision card %q is not pending", req.CardID)
	}
	card := &n.decisionCards[idx]
	card.Status = run.DecisionStatusAnswered
	card.SelectedOption = req.SelectedOption
	card.AnswerText = req.AnswerText
	if req.Answers != nil {
		card.Answers = req.Answers
	}
	card.UpdatedAt = now
	card.AnsweredAt = &now
	answered := cloneDecisionCard(*card)
	n.appendConversationEntryLocked(session.ConversationKindDecisionResponse, req.SelectedOption, func(e *session.ConversationEntry) {
		e.CardID = answered.CardID
		e.DecisionKind = string(answered.Kind)
		e.Question = answered.Question
		e.SelectedOption = answered.SelectedOption
	}, now)
	if answered.Kind == run.DecisionKindRequestDecision {
		n.appendInterjectionLocked("decision:"+answered.CardID, formatMiniDecision(answered), session.InterjectionTargetWorker, false, now)
		n.confirmAwaitingInterjectionsLocked(now)
	}
	if req.RunPaused || n.status == run.StatusPaused || (n.manualPaused && n.status != run.StatusWaitingHuman) {
		event := run.NodeEventNotification{
			RunID: n.runID, NodeAddr: n.nodeAddr, Epoch: n.currentEpoch,
			Status: n.status, DecisionCard: &answered, OccurredAt: now,
		}
		resp := &run.SubmitDecisionResp{
			Accepted: true, Card: &answered, Epoch: n.currentEpoch, Status: n.status,
		}
		n.mu.Unlock()
		_ = n.notifier.NotifyNodeEvent(context.Background(), event)
		return resp, nil
	}
	n.currentEpoch++
	n.manualPaused = false
	n.pausePending = false
	n.leaseID = ""
	n.leaseKey = ""
	n.lastError = ""
	n.status = run.StatusQueuedSlot
	epoch := n.currentEpoch
	event := run.NodeEventNotification{
		RunID: n.runID, NodeAddr: n.nodeAddr, Epoch: epoch,
		Status: run.StatusQueuedSlot, DecisionCard: &answered, OccurredAt: now,
	}
	n.mu.Unlock()
	_ = n.notifier.NotifyNodeEvent(context.Background(), event)
	if err := n.dispatchCurrentEpoch(ctx, epoch, true); err != nil {
		return &run.SubmitDecisionResp{ //nolint:nilerr // dispatch failures are surfaced in the typed response.
			Accepted: true, Card: &answered, Epoch: epoch, Status: run.StatusFailed, AutoResumed: true,
		}, nil
	}
	n.mu.Lock()
	resp := &run.SubmitDecisionResp{
		Accepted: true, Card: &answered, Epoch: n.currentEpoch, Status: n.status, AutoResumed: true,
	}
	n.mu.Unlock()
	return resp, nil
}

func formatMiniDecision(card run.DecisionCard) string {
	if card.AnswerText != "" {
		return fmt.Sprintf("Human decision (%s): selected option %q — %s", card.Question, card.SelectedOption, card.AnswerText)
	}
	return fmt.Sprintf("Human decision (%s): selected option %q", card.Question, card.SelectedOption)
}

func (n *nodeActor) EnqueueInterjection(_ context.Context, req *run.EnqueueInterjectionReq) (*run.EnqueueInterjectionResp, error) {
	if req == nil {
		return nil, fmt.Errorf("enqueue interjection: request is required")
	}
	message := strings.TrimSpace(req.Message)
	if message == "" {
		return nil, fmt.Errorf("enqueue interjection: message is required")
	}
	target, err := session.NormalizeInterjectionTarget(req.Target)
	if err != nil {
		return nil, err
	}
	now := n.now()
	n.mu.Lock()
	if n.status == run.StatusSucceeded || n.status == run.StatusFailed {
		status := n.status
		n.mu.Unlock()
		return nil, fmt.Errorf("cannot enqueue interjection on a %s node", status)
	}
	rec := n.appendInterjectionLocked(req.ID, message, target, req.WaitForConfirmation, now)
	n.appendConversationEntryLocked(session.ConversationKindHumanMessage, message, func(e *session.ConversationEntry) {
		e.Target = target
		e.WaitForConfirmation = req.WaitForConfirmation
		e.Source = req.Source
	}, now)
	resp := &run.EnqueueInterjectionResp{
		ID: rec.ID, Target: target, WaitForConfirmation: req.WaitForConfirmation,
		Status: rec.Status, QueuedCount: len(n.pendingInterjections),
		Epoch: n.currentEpoch, AutoResumed: false,
	}
	n.mu.Unlock()
	return resp, nil
}

func (n *nodeActor) appendInterjectionLocked(
	explicitID, message, target string,
	waitForConfirmation bool,
	now time.Time,
) run.InterjectionRecord {
	id := strings.TrimSpace(explicitID)
	if id == "" {
		n.nextInterjectionSeq++
		id = fmt.Sprintf("interj-%s-%d", strings.ReplaceAll(n.nodeAddr, ".", "-"), n.nextInterjectionSeq)
	}
	n.pendingInterjections = append(n.pendingInterjections, session.HumanInterjection{
		ID: id, Message: message, Target: target, WaitForConfirmation: waitForConfirmation,
	})
	rec := run.InterjectionRecord{
		ID: id, Message: message, Target: target, WaitForConfirmation: waitForConfirmation,
		Status: run.InterjectionStatusPending, CreatedAt: now,
	}
	n.interjectionLog = append(n.interjectionLog, rec)
	return rec
}

func (n *nodeActor) confirmAwaitingInterjectionsLocked(now time.Time) {
	for i := range n.interjectionLog {
		if n.interjectionLog[i].WaitForConfirmation && n.interjectionLog[i].Status != run.InterjectionStatusConfirmed {
			n.interjectionLog[i].Status = run.InterjectionStatusConfirmed
			n.interjectionLog[i].ConfirmedAt = &now
		}
	}
}

func (n *nodeActor) DrainInterjections(ctx context.Context, req *run.DrainInterjectionsReq) (*run.DrainInterjectionsResp, error) {
	_ = ctx
	n.mu.Lock()
	defer n.mu.Unlock()
	if req != nil && req.Epoch != 0 && req.Epoch != n.currentEpoch {
		return &run.DrainInterjectionsResp{StaleEpoch: true, CurrentEpoch: n.currentEpoch}, nil
	}
	role := session.InterjectionTargetWorker
	if req != nil && strings.TrimSpace(req.Role) != "" {
		role = req.Role
	}
	return &run.DrainInterjectionsResp{
		Items: n.drainInterjectionsLocked(role), CurrentEpoch: n.currentEpoch,
	}, nil
}

func (n *nodeActor) drainInterjectionsLocked(role string) []session.HumanInterjection {
	items := make([]session.HumanInterjection, 0, len(n.pendingInterjections))
	remaining := n.pendingInterjections[:0]
	var drainedIDs []string
	for _, item := range n.pendingInterjections {
		target, err := session.NormalizeInterjectionTarget(item.Target)
		if err == nil && session.InterjectionTargetIncludesRole(target, role) {
			item.Target = target
			items = append(items, item)
			drainedIDs = append(drainedIDs, item.ID)
			continue
		}
		remaining = append(remaining, item)
	}
	n.pendingInterjections = remaining
	if len(drainedIDs) > 0 {
		now := n.now()
		ids := make(map[string]struct{}, len(drainedIDs))
		for _, id := range drainedIDs {
			ids[id] = struct{}{}
		}
		for i := range n.interjectionLog {
			if _, ok := ids[n.interjectionLog[i].ID]; ok {
				n.interjectionLog[i].Status = run.InterjectionStatusDrained
				n.interjectionLog[i].DrainedAt = &now
			}
		}
	}
	return items
}

func (n *nodeActor) HasPendingInterjections(_ context.Context, req *run.HasPendingInterjectionsReq) (*run.HasPendingInterjectionsResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	role := session.InterjectionTargetWorker
	if req != nil && strings.TrimSpace(req.Role) != "" {
		role = req.Role
	}
	has := false
	for _, item := range n.pendingInterjections {
		target, err := session.NormalizeInterjectionTarget(item.Target)
		if err == nil && session.InterjectionTargetIncludesRole(target, role) {
			has = true
			break
		}
	}
	return &run.HasPendingInterjectionsResp{HasPending: has}, nil
}

func (n *nodeActor) RecordAfterSteps(_ context.Context, req *run.RecordAfterStepsReq) (*run.RecordAfterStepsResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if req != nil {
		n.afterSteps = append(n.afterSteps, req.AfterSteps...)
	}
	return &run.RecordAfterStepsResp{Recorded: len(n.afterSteps), Status: n.status}, nil
}

func (n *nodeActor) RaiseTrapDecision(_ context.Context, req *run.RaiseTrapDecisionReq) (*run.RaiseTrapDecisionResp, error) {
	if req == nil {
		return nil, fmt.Errorf("raise trap decision: request is required")
	}
	now := n.now()
	n.mu.Lock()
	defer n.mu.Unlock()
	for i := range n.decisionCards {
		if n.decisionCards[i].Status == run.DecisionStatusPending {
			n.decisionCards[i].Status = run.DecisionStatusInvalidated
			n.decisionCards[i].InvalidatedReason = "superseded by a trap decision"
		}
	}
	cardID := strings.TrimSpace(req.CardID)
	if cardID == "" {
		n.nextCardSeq++
		cardID = fmt.Sprintf("trap-%s-%d", strings.ReplaceAll(n.nodeAddr, ".", "-"), n.nextCardSeq)
	}
	card := run.DecisionCard{
		CardID: cardID, RunID: n.runID, NodeAddr: n.nodeAddr, Epoch: n.currentEpoch,
		Kind: run.DecisionKindTrapHuman, Status: run.DecisionStatusPending,
		Question: req.Prompt, Context: req.Context, TrapOptions: slices.Clone(req.TrapOptions),
		TrapType: req.TrapType, TrapName: req.TrapName, CommitSHA: req.CommitSHA,
		Artifacts: slices.Clone(req.Artifacts), ArtifactIDs: slices.Clone(req.ArtifactIDs),
		CreatedAt: now, UpdatedAt: now,
	}
	n.decisionCards = append(n.decisionCards, card)
	return &run.RaiseTrapDecisionResp{
		Accepted: true, Card: cloneDecisionCard(card), Epoch: n.currentEpoch, Status: n.status,
	}, nil
}

func (n *nodeActor) appendConversationEntryLocked(
	kind session.ConversationKind,
	text string,
	mutate func(*session.ConversationEntry),
	now time.Time,
) *session.ConversationEntry {
	seq := n.nextTimelineSeq
	n.nextTimelineSeq++
	entry := session.ConversationEntry{
		ID: fmt.Sprintf("%s-talk-%d", n.runID, seq), TimelineSeq: seq,
		Epoch: n.currentEpoch, Kind: kind, Text: text, CreatedAt: now,
	}
	if mutate != nil {
		mutate(&entry)
	}
	n.conversation = append(n.conversation, entry)
	if kind == session.ConversationKindHumanMessage {
		n.pendingUnreplied++
	}
	return &n.conversation[len(n.conversation)-1]
}

func (n *nodeActor) ListConversation(_ context.Context, req *run.ListConversationReq) (*run.ListConversationResp, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	after := uint64(0)
	if req != nil {
		after = req.AfterSeq
	}
	entries := make([]session.ConversationEntry, 0, len(n.conversation))
	for _, entry := range n.conversation {
		if entry.TimelineSeq > after {
			entries = append(entries, cloneConversationEntry(entry))
		}
	}
	return &run.ListConversationResp{
		OK: true, Entries: entries, PendingUnrepliedHumanCount: n.pendingUnreplied,
		CurrentEpoch: n.currentEpoch,
	}, nil
}

func (n *nodeActor) PostBoardMessage(_ context.Context, req *run.PostBoardMessageReq) (*run.PostBoardMessageResp, error) {
	if req == nil {
		return &run.PostBoardMessageResp{ErrorCode: "INVALID_REQUEST", ErrorMessage: "request is required"}, nil
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return &run.PostBoardMessageResp{OK: false, ErrorCode: "EMPTY_MESSAGE", ErrorMessage: "message is required"}, nil
	}
	now := n.now()
	n.mu.Lock()
	defer n.mu.Unlock()
	if req.Epoch != 0 && req.Epoch != n.currentEpoch {
		return &run.PostBoardMessageResp{
			StaleEpoch: true, CurrentEpoch: n.currentEpoch, ErrorCode: "STALE_EPOCH",
		}, nil
	}
	entry := n.appendConversationEntryLocked(session.ConversationKindAgentReply, text, nil, now)
	n.pendingUnreplied = 0
	return &run.PostBoardMessageResp{
		OK: true, CurrentEpoch: n.currentEpoch, Seq: entry.TimelineSeq, Reply: text,
	}, nil
}

func cloneConversationEntry(entry session.ConversationEntry) session.ConversationEntry {
	entry.Options = slices.Clone(entry.Options)
	return entry
}
