package minimaldomain

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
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
	lastRerunSequence    uint64
	checkpointBranches   map[string]branchRegistration
	workBranches         map[string]branchRegistration
}

type branchRegistration struct {
	Epoch   uint64
	BaseSHA string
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

func (n *nodeActor) AdvanceForRework(ctx context.Context, req *run.AdvanceForReworkReq) (*run.AdvanceForReworkResp, error) {
	if req == nil {
		req = &run.AdvanceForReworkReq{}
	}
	now := n.now()
	n.mu.Lock()
	if req.ExpectedEpoch > 0 && n.currentEpoch >= req.ExpectedEpoch {
		resp := &run.AdvanceForReworkResp{Epoch: n.currentEpoch, Status: n.status}
		n.mu.Unlock()
		return resp, nil
	}
	oldEpoch, oldStatus, runID, nodeAddr := n.currentEpoch, n.status, n.runID, n.nodeAddr
	n.currentEpoch++
	n.status = run.StatusPending
	n.manualPaused = false
	n.pausePending = false
	n.leaseID = ""
	n.leaseKey = ""
	n.lastError = ""
	n.outcome = nil
	n.invalidatePendingCardsLocked(now, "superseded by rework")
	if req.ClearCheckpoints {
		n.checkpoints = nil
		n.qcLedger = nil
	}
	n.applyBaselineLocked(req.BaseSHA, req.BasedSource, false)
	if reason := strings.TrimSpace(req.Reason); reason != "" {
		rec := n.appendInterjectionLocked("", "[Rework Required] "+reason, session.InterjectionTargetWorker, false, session.CallerSource{}, now)
		n.appendConversationEntryCountedLocked(session.ConversationKindHumanMessage, "[Rework Required] "+reason, false, func(e *session.ConversationEntry) {
			e.ID = conversationEntryID(e.TimelineSeq, rec.ID)
			e.Target = session.InterjectionTargetWorker
		}, now)
	}
	epoch := n.currentEpoch
	resp := &run.AdvanceForReworkResp{Epoch: epoch, Status: n.status}
	n.mu.Unlock()
	if shouldAbortAttempt(oldStatus) && n.dispatcher != nil {
		resp.AbortedWorker = true
		_, _ = n.dispatcher.AbortNode(ctxOrBackground(ctx), n.appID, runner.AbortNodeRequest{
			RunID: runID, NodeAddr: nodeAddr, Epoch: oldEpoch,
		})
	}
	return resp, nil
}

func (n *nodeActor) ResetForRerun(ctx context.Context, req *run.ResetForRerunReq) (*run.ResetForRerunResp, error) {
	if req == nil {
		req = &run.ResetForRerunReq{}
	}
	now := n.now()
	n.mu.Lock()
	if req.RerunSequence != 0 && req.RerunSequence <= n.lastRerunSequence {
		resp := &run.ResetForRerunResp{Epoch: n.currentEpoch, Status: n.status}
		n.mu.Unlock()
		return resp, nil
	}
	oldEpoch, oldStatus, runID, nodeAddr := n.currentEpoch, n.status, n.runID, n.nodeAddr
	n.currentEpoch++
	if req.RerunSequence != 0 {
		n.lastRerunSequence = req.RerunSequence
	}
	n.status = run.StatusPending
	n.manualPaused = false
	n.pausePending = false
	n.leaseID = ""
	n.leaseKey = ""
	n.lastError = ""
	n.outcome = nil
	n.checkpoints = nil
	n.qcLedger = nil
	if req.ClearInterjections {
		n.pendingInterjections = nil
	}
	n.invalidatePendingCardsLocked(now, "reset for rerun")
	n.applyBaselineLocked(req.BaseSHA, req.BasedSource, req.ClearBaseSHA)
	n.resetRerunConversationLocked(req, now)
	epoch := n.currentEpoch
	resp := &run.ResetForRerunResp{Epoch: epoch, Status: n.status}
	n.mu.Unlock()
	if shouldAbortAttempt(oldStatus) && n.dispatcher != nil {
		resp.AbortedWorker = true
		_, _ = n.dispatcher.AbortNode(ctxOrBackground(ctx), n.appID, runner.AbortNodeRequest{
			RunID: runID, NodeAddr: nodeAddr, Epoch: oldEpoch,
		})
	}
	return resp, nil
}

func shouldAbortAttempt(status run.NodeStatus) bool {
	return status == run.StatusRunning || status == run.StatusQueuedSlot
}

func ctxOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (n *nodeActor) applyBaselineLocked(baseSHA, basedSource string, clear bool) {
	if n.dispatch == nil {
		return
	}
	if clear {
		n.dispatch.BaseSHA = ""
		n.dispatch.BasedSource = ""
	}
	if sha := strings.TrimSpace(baseSHA); sha != "" {
		n.dispatch.BaseSHA = sha
	}
	if src := strings.TrimSpace(basedSource); src != "" {
		n.dispatch.BasedSource = src
	}
}

func (n *nodeActor) resetRerunConversationLocked(req *run.ResetForRerunReq, now time.Time) {
	reason := strings.TrimSpace(req.Reason)
	if req.ClearConversation {
		for i := range n.conversation {
			n.conversation[i].Archived = true
		}
		n.pendingInterjections = nil
		n.pendingUnreplied = 0
	} else {
		n.appendConversationEntryCountedLocked(session.ConversationKindRerunDivider,
			"rerun: workspace reset to the base revision, earlier conversation retained", false, nil, now)
	}
	if reason != "" {
		n.appendConversationEntryCountedLocked(session.ConversationKindHumanMessage, reason, true, func(e *session.ConversationEntry) {
			e.Target = session.InterjectionTargetWorker
		}, now)
	}
}

func (n *nodeActor) invalidatePendingCardsLocked(now time.Time, reason string) {
	for i := range n.decisionCards {
		if n.decisionCards[i].Status == run.DecisionStatusPending {
			n.decisionCards[i].Status = run.DecisionStatusInvalidated
			n.decisionCards[i].InvalidatedReason = reason
			n.decisionCards[i].UpdatedAt = now
		}
	}
}

func conversationEntryID(seq uint64, identity string) string {
	if strings.TrimSpace(identity) == "" {
		return fmt.Sprintf("talk-%d", seq)
	}
	return fmt.Sprintf("talk-%d-%s", seq, strings.TrimSpace(identity))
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
	if n.status == run.StatusPaused && outcome.Status == runner.StatusSucceeded {
		resp := &run.ReportNodeOutcomeResp{
			Accepted: false, CurrentEpoch: n.currentEpoch, Status: n.status,
		}
		n.mu.Unlock()
		return resp, nil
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
	if n.notifier != nil {
		_ = n.notifier.NotifyNodeEvent(context.Background(), event)
	}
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

func validateMiniDecisionSubmission(card *run.DecisionCard, req *run.SubmitDecisionReq, selected, answer string) error {
	if len(req.AnswerText) > session.MaxDecisionAnswerTextBytes {
		return fmt.Errorf("%w: answer_text exceeds maximum length", run.ErrInvalidDecision)
	}
	if card.Kind == run.DecisionKindTrapHuman {
		option, ok := lookupMiniTrapOption(card.TrapOptions, selected)
		if !ok {
			return fmt.Errorf("%w: option %q is not valid for decision card %q", run.ErrInvalidDecision, selected, card.CardID)
		}
		if option.RequireFeedback && answer == "" {
			return fmt.Errorf("%w: %w: option %q requires feedback, answer_text is required", run.ErrInvalidInput, run.ErrInvalidDecision, selected)
		}
	} else if len(card.Questions) == 0 && selected == "" && answer == "" && len(req.Answers) == 0 {
		return fmt.Errorf("%w: decision card %q requires a selected option or answer", run.ErrInvalidDecision, card.CardID)
	}
	return nil
}

func (n *nodeActor) notifyDecisionEvent(event run.NodeEventNotification) {
	if n.notifier != nil {
		_ = n.notifier.NotifyNodeEvent(context.Background(), event)
	}
}

func (n *nodeActor) decisionEventResponse(
	answered run.DecisionCard, status run.NodeStatus, epoch uint64, now time.Time,
) *run.SubmitDecisionResp {
	event := run.NodeEventNotification{
		RunID: n.runID, NodeAddr: n.nodeAddr, Epoch: epoch,
		Status: status, DecisionCard: &answered, OccurredAt: now,
	}
	n.notifyDecisionEvent(event)
	return &run.SubmitDecisionResp{
		Accepted: true, Card: &answered, Epoch: epoch, Status: status,
	}
}

func (n *nodeActor) SubmitDecision(ctx context.Context, req *run.SubmitDecisionReq) (*run.SubmitDecisionResp, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: submit decision request is required", run.ErrInvalidInput)
	}
	now := n.now()
	n.mu.Lock()
	idx, err := n.findPendingDecisionCardIndexLocked(req.CardID)
	if err != nil {
		n.mu.Unlock()
		return nil, err
	}
	card := &n.decisionCards[idx]
	selected := strings.TrimSpace(req.SelectedOption)
	answer := strings.TrimSpace(req.AnswerText)
	if err := validateMiniDecisionSubmission(card, req, selected, answer); err != nil {
		n.mu.Unlock()
		return nil, err
	}
	card.Status = run.DecisionStatusAnswered
	card.SelectedOption = selected
	card.AnswerText = answer
	if req.Answers != nil {
		card.Answers = req.Answers
	}
	card.UpdatedAt = now
	card.AnsweredAt = &now
	answered := cloneDecisionCard(*card)
	text := answer
	if text == "" {
		text = selected
	}
	n.appendConversationEntryLocked(session.ConversationKindDecisionResponse, text, func(e *session.ConversationEntry) {
		e.CardID = answered.CardID
		e.DecisionKind = string(answered.Kind)
		e.Question = answered.Question
		e.SelectedOption = answered.SelectedOption
		e.Source = req.Source.Normalize()
	}, now)
	if answered.Kind == run.DecisionKindRequestDecision {
		n.appendInterjectionLocked("decision:"+answered.CardID, formatMiniDecision(answered), session.InterjectionTargetWorker, false, req.Source, now)
		n.confirmAwaitingInterjectionsLocked(now)
	}
	paused := req.RunPaused || n.status == run.StatusPaused || (n.manualPaused && n.status != run.StatusWaitingHuman)
	status := n.status
	epoch := n.currentEpoch
	if paused {
		n.mu.Unlock()
		return n.decisionEventResponse(answered, status, epoch, now), nil
	}
	if answered.Kind == run.DecisionKindTrapHuman {
		if status == run.StatusWaitingHuman {
			status = run.StatusRunning
			n.status = status
		}
		n.mu.Unlock()
		return n.decisionEventResponse(answered, status, epoch, now), nil
	}
	n.currentEpoch++
	n.manualPaused = false
	n.pausePending = false
	n.leaseID = ""
	n.leaseKey = ""
	n.lastError = ""
	n.status = run.StatusQueuedSlot
	epoch = n.currentEpoch
	event := run.NodeEventNotification{
		RunID: n.runID, NodeAddr: n.nodeAddr, Epoch: epoch,
		Status: run.StatusQueuedSlot, DecisionCard: &answered, OccurredAt: now,
	}
	n.mu.Unlock()
	n.notifyDecisionEvent(event)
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

func (n *nodeActor) findPendingDecisionCardIndexLocked(cardID string) (int, error) {
	id := strings.TrimSpace(cardID)
	if id != "" {
		idx := -1
		for i := range n.decisionCards {
			if n.decisionCards[i].CardID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return -1, fmt.Errorf("%w: decision card %q not found", run.ErrInvalidDecision, id)
		}
		if n.decisionCards[idx].Status != run.DecisionStatusPending {
			return -1, fmt.Errorf("%w: decision card %q has status %s, expected PENDING",
				run.ErrInvalidDecision, id, n.decisionCards[idx].Status)
		}
		return idx, nil
	}
	idx := -1
	for i := range n.decisionCards {
		if n.decisionCards[i].Status == run.DecisionStatusPending {
			if idx >= 0 {
				return -1, fmt.Errorf("%w: multiple pending decision cards, card_id is required", run.ErrInvalidDecision)
			}
			idx = i
		}
	}
	if idx < 0 {
		return -1, fmt.Errorf("%w: no pending decision card", run.ErrInvalidDecision)
	}
	return idx, nil
}

func lookupMiniTrapOption(options []run.TrapOption, selected string) (run.TrapOption, bool) {
	selected = strings.TrimSpace(selected)
	if selected == "" {
		return run.TrapOption{}, false
	}
	for _, option := range options {
		if strings.TrimSpace(option.ID) == selected || strings.TrimSpace(option.Label) == selected {
			return option, true
		}
	}
	return run.TrapOption{}, false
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
		return nil, fmt.Errorf("%w: interjection message is required", run.ErrInvalidInput)
	}
	target, err := session.NormalizeInterjectionTarget(req.Target)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", run.ErrInvalidInput, err)
	}
	now := n.now()
	n.mu.Lock()
	if n.status == run.StatusSucceeded || n.status == run.StatusFailed {
		status := n.status
		n.mu.Unlock()
		return nil, fmt.Errorf("%w: cannot enqueue interjection on a %s node", run.ErrInvalidState, status)
	}
	if card := n.pendingSubmitDecisionOnlyCardLocked(); card != nil {
		n.mu.Unlock()
		return nil, fmt.Errorf("%w: pending %s decision %q must be resolved with SubmitDecision",
			run.ErrInvalidDecision, card.Kind, card.CardID)
	}
	source := req.Source.Normalize()
	rec := n.appendInterjectionLocked(req.ID, message, target, req.WaitForConfirmation, source, now)
	n.appendConversationEntryLocked(session.ConversationKindHumanMessage, message, func(e *session.ConversationEntry) {
		e.Target = target
		e.WaitForConfirmation = req.WaitForConfirmation
		e.Source = source
	}, now)
	resp := &run.EnqueueInterjectionResp{
		ID: rec.ID, Target: target, WaitForConfirmation: req.WaitForConfirmation,
		Status: rec.Status, QueuedCount: len(n.pendingInterjections),
		Epoch: n.currentEpoch, AutoResumed: false,
	}
	n.mu.Unlock()
	return resp, nil
}

func (n *nodeActor) pendingSubmitDecisionOnlyCardLocked() *run.DecisionCard {
	for i := range n.decisionCards {
		card := &n.decisionCards[i]
		if card.Status == run.DecisionStatusPending && card.Kind == run.DecisionKindTrapHuman {
			return card
		}
	}
	return nil
}

func (n *nodeActor) appendInterjectionLocked(
	explicitID, message, target string,
	waitForConfirmation bool,
	source session.CallerSource,
	now time.Time,
) run.InterjectionRecord {
	id := strings.TrimSpace(explicitID)
	if id == "" {
		n.nextInterjectionSeq++
		id = fmt.Sprintf("interj-%s-%d", strings.ReplaceAll(n.nodeAddr, ".", "-"), n.nextInterjectionSeq)
	}
	n.pendingInterjections = append(n.pendingInterjections, session.HumanInterjection{
		ID: id, Message: message, Target: target, WaitForConfirmation: waitForConfirmation,
		Source: source.Normalize(),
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
	if len(n.pendingInterjections) == 0 {
		return nil
	}
	normalized, err := session.NormalizeInterjectionTarget(role)
	if err != nil {
		normalized = session.InterjectionTargetWorker
	}
	role = normalized
	now := n.now()
	records := make(map[string]*run.InterjectionRecord, len(n.interjectionLog))
	for i := range n.interjectionLog {
		records[n.interjectionLog[i].ID] = &n.interjectionLog[i]
	}
	remaining := make([]session.HumanInterjection, 0, len(n.pendingInterjections))
	var drained []session.HumanInterjection
	for _, item := range n.pendingInterjections {
		rec := records[item.ID]
		target := item.Target
		if rec != nil && rec.Target != "" {
			target = rec.Target
		}
		if !session.InterjectionTargetIncludesRole(target, role) {
			remaining = append(remaining, item)
			continue
		}
		item.Target = target
		if rec != nil {
			if slices.Contains(rec.DeliveredTo, role) {
				if !miniInterjectionFullyDelivered(*rec) {
					remaining = append(remaining, item)
				}
				continue
			}
			rec.DeliveredTo = append(rec.DeliveredTo, role)
			markMiniInterjectionDelivery(rec, now)
			drained = append(drained, item)
			if !miniInterjectionFullyDelivered(*rec) {
				remaining = append(remaining, item)
			}
			continue
		}
		drained = append(drained, item)
	}
	n.pendingInterjections = remaining
	return drained
}

func markMiniInterjectionDelivery(rec *run.InterjectionRecord, now time.Time) {
	if rec.DrainedAt == nil {
		rec.DrainedAt = &now
	}
	switch {
	case !miniInterjectionFullyDelivered(*rec):
		rec.Status = run.InterjectionStatusPartiallyDrained
	case rec.WaitForConfirmation:
		rec.Status = run.InterjectionStatusAwaitingConfirmation
	default:
		rec.Status = run.InterjectionStatusDrained
	}
}

func miniInterjectionFullyDelivered(rec run.InterjectionRecord) bool {
	for _, role := range session.InterjectionDeliveryRoles(rec.Target) {
		if !slices.Contains(rec.DeliveredTo, role) {
			return false
		}
	}
	return true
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
		return nil, fmt.Errorf("%w: raise trap decision request is required", run.ErrInvalidInput)
	}
	cardID := strings.TrimSpace(req.CardID)
	if cardID == "" {
		return nil, fmt.Errorf("%w: card_id is required", run.ErrInvalidInput)
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return nil, fmt.Errorf("%w: prompt is required", run.ErrInvalidInput)
	}
	trapType := strings.TrimSpace(req.TrapType)
	if trapType != "human" {
		return nil, fmt.Errorf("%w: unsupported trap_type %q", run.ErrInvalidInput, req.TrapType)
	}
	now := n.now()
	n.mu.Lock()
	defer n.mu.Unlock()
	for i := range n.decisionCards {
		if n.decisionCards[i].CardID == cardID {
			if n.decisionCards[i].Status == run.DecisionStatusPending {
				return &run.RaiseTrapDecisionResp{
					Accepted: true, Card: cloneDecisionCard(n.decisionCards[i]),
					Epoch: n.currentEpoch, Status: n.status,
				}, nil
			}
			return nil, fmt.Errorf("%w: decision card %q already exists with status %s",
				run.ErrInvalidDecision, cardID, n.decisionCards[i].Status)
		}
	}
	card := run.DecisionCard{
		CardID: cardID, RunID: n.runID, NodeAddr: n.nodeAddr, Epoch: n.currentEpoch,
		Kind: run.DecisionKindTrapHuman, Status: run.DecisionStatusPending,
		Question: prompt, Context: req.Context, TrapOptions: slices.Clone(req.TrapOptions),
		TrapType: trapType, TrapName: req.TrapName, CommitSHA: req.CommitSHA,
		Artifacts: slices.Clone(req.Artifacts), ArtifactIDs: slices.Clone(req.ArtifactIDs),
		Category:  session.DecisionCategoryReleaseGate,
		CreatedAt: now, UpdatedAt: now,
	}
	n.decisionCards = append(n.decisionCards, card)
	n.status = run.StatusWaitingHuman
	n.appendConversationEntryLocked(session.ConversationKindDecisionRequest, prompt, func(e *session.ConversationEntry) {
		e.CardID = card.CardID
		e.DecisionKind = string(card.Kind)
		e.Question = card.Question
		e.Context = card.Context
		e.WaitForConfirmation = true
	}, now)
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
	return n.appendConversationEntryCountedLocked(kind, text, true, mutate, now)
}

func (n *nodeActor) appendConversationEntryCountedLocked(
	kind session.ConversationKind,
	text string,
	counted bool,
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
	if counted && kind == session.ConversationKindHumanMessage {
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
