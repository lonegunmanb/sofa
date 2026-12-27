package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	runpkg "github.com/lonegunmanb/sofa/internal/actor/run"
	runnerpkg "github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/session"
)

const (
	nibDecisionOwnerNamespace = "sofa"
	nibDecisionOwnerKind      = "sofa.node"
)

// NibClient is the narrow nib/client surface consumed by the control-plane REST
// handlers. *nibclient.Client satisfies it directly.
type NibClient interface {
	ListWorkers(ctx context.Context, includeDead bool) (*nibclient.WorkersResponse, error)
	UpdateWorkerTaints(ctx context.Context, processID string, req nibclient.UpdateWorkerTaintsRequest) (*nibclient.WorkerTaintsResponse, error)
	ListDecisions(ctx context.Context, filters ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error)
	CreateDecision(ctx context.Context, req nibclient.CreateDecisionRequest) (*nibclient.Decision, error)
	AnswerDecision(ctx context.Context, decisionID string, req nibclient.AnswerDecisionRequest) (*nibclient.AnswerDecisionResponse, error)
	GetTask(ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, error)
}

// NibInteractClient is the optional side-channel extension to NibClient.
type NibInteractClient interface {
	InteractTask(ctx context.Context, taskID string, req *nibclient.InteractTaskRequest) (*nibclient.InteractTaskResponse, error)
	InteractTaskStream(ctx context.Context, taskID string, req *nibclient.InteractTaskRequest, onEvent func(nibclient.InteractEvent) error) error
}

// NewNibClient builds the standard nib HTTP client used by both the embedded
// --dev work plane and an external --nib-endpoint cluster.
func NewNibClient(baseURL, token string) NibClient {
	return nibclient.New(baseURL, token)
}

// nibProxy adapts the control-plane read/write paths onto nib/client. When a
// NibClient is configured it is always preferred; the legacy WorkerLister is
// kept only as a transitional compatibility source for pre-214b callers.
type nibProxy struct {
	client  NibClient
	workers WorkerLister
	tasks   *TaskStateCache
}

func newNibProxy(client NibClient, workers WorkerLister) *nibProxy {
	p := &nibProxy{client: client, workers: workers}
	if client != nil {
		p.tasks = NewTaskStateCache(client, StateCacheOptions{})
	}
	return p
}

func (p *nibProxy) hasClient() bool { return p != nil && p.client != nil }

func (p *nibProxy) hasWorkers() bool {
	if p == nil {
		return false
	}
	return p.client != nil || p.workers != nil
}

func (p *nibProxy) supportsTaintUpdates() bool {
	if p == nil {
		return false
	}
	if p.client != nil {
		return true
	}
	_, ok := p.workers.(WorkerTaintUpdater)
	return ok
}

func (p *nibProxy) listWorkers(ctx context.Context, includeDead bool) (*WorkersResponse, *apiError) {
	if p == nil {
		return nil, serviceUnavailableAPIError("process registry is not configured")
	}
	if p.client != nil {
		resp, err := p.client.ListWorkers(ctx, includeDead)
		if err != nil {
			return nil, mapNibError(err)
		}
		return buildWorkersResponseFromNib(resp), nil
	}
	if p.workers == nil {
		return nil, serviceUnavailableAPIError("process registry is not configured")
	}
	snapshot, err := p.workers.ListProcesses(ctx, &registry.ListProcessesReq{})
	if err != nil {
		return nil, internalAPIError(err)
	}
	resp := buildWorkersResponse(snapshot, includeDead)
	return &resp, nil
}

func (p *nibProxy) updateWorkerTaints(
	ctx context.Context,
	req registry.UpdateTaintsReq,
) (*WorkerTaintsResponse, *apiError) {
	if p == nil || (p.client == nil && p.workers == nil) {
		return nil, serviceUnavailableAPIError("process registry is not configured")
	}
	if p.client != nil {
		return p.updateWorkerTaintsViaNib(ctx, req)
	}
	updater, ok := p.workers.(WorkerTaintUpdater)
	if !ok {
		return nil, serviceUnavailableAPIError("process registry does not support taint updates")
	}
	return p.updateWorkerTaintsViaLegacy(ctx, req, updater)
}

func (p *nibProxy) updateWorkerTaintsViaNib(
	ctx context.Context,
	req registry.UpdateTaintsReq,
) (*WorkerTaintsResponse, *apiError) {
	processID := strings.TrimSpace(req.ProcessID)
	before, found, err := p.findNibWorkerView(ctx, processID)
	if err != nil {
		return nil, mapNibError(err)
	}
	if !found {
		return nil, workerNotFoundAPIError(processID)
	}
	if before.Status == string(registry.StatusDead) {
		return nil, workerDeadAPIError(processID)
	}
	resp, err := p.client.UpdateWorkerTaints(ctx, processID, nibclient.UpdateWorkerTaintsRequest{
		Mode:   req.Mode,
		Taints: req.Taints,
		Add:    req.Add,
		Remove: req.Remove,
	})
	if err != nil {
		return nil, mapNibError(err)
	}
	taints := []string{}
	if resp != nil {
		taints = normalizedWorkerTaints(resp.Taints)
	}
	after := before
	if view, stillPresent, readErr := p.findNibWorkerView(ctx, processID); readErr == nil && stillPresent {
		after = view
	}
	out := buildWorkerTaintsResponseFromView(after, taints)
	out.PreviousTaints = normalizedWorkerTaints(before.Taints)
	return out, nil
}

func (p *nibProxy) updateWorkerTaintsViaLegacy(
	ctx context.Context,
	req registry.UpdateTaintsReq,
	updater WorkerTaintUpdater,
) (*WorkerTaintsResponse, *apiError) {
	processID := strings.TrimSpace(req.ProcessID)
	record, found, err := findWorkerRecord(ctx, p.workers, processID)
	if err != nil {
		return nil, internalAPIError(err)
	}
	if !found {
		return nil, workerNotFoundAPIError(processID)
	}
	if record.Status == registry.StatusDead {
		return nil, workerDeadAPIError(processID)
	}
	resp, err := updater.UpdateTaints(ctx, &req)
	if err != nil {
		return nil, workerTaintsWriteAPIError(err)
	}
	taints := []string{}
	if resp != nil {
		taints = normalizedWorkerTaints(resp.Taints)
	}
	updated := record
	if after, stillPresent, readErr := findWorkerRecord(ctx, p.workers, processID); readErr == nil && stillPresent {
		updated = after
	}
	previous := normalizedWorkerTaints(record.Taints)
	return buildWorkerTaintsResponse(updated, taints, previous), nil
}

func (p *nibProxy) currentWorkerTaints(ctx context.Context, processID string) (*WorkerTaintsResponse, *apiError) {
	if p == nil || !p.hasWorkers() {
		return nil, serviceUnavailableAPIError("process registry is not configured")
	}
	trimmed := strings.TrimSpace(processID)
	if trimmed == "" {
		return nil, badRequestAPIError("process_id must not be empty")
	}
	if p.client != nil {
		view, found, err := p.findNibWorkerView(ctx, trimmed)
		if err != nil {
			return nil, mapNibError(err)
		}
		if !found {
			return nil, workerNotFoundAPIError(trimmed)
		}
		taints := normalizedWorkerTaints(view.Taints)
		out := buildWorkerTaintsResponseFromView(view, taints)
		out.PreviousTaints = taints
		return out, nil
	}
	record, found, err := findWorkerRecord(ctx, p.workers, trimmed)
	if err != nil {
		return nil, internalAPIError(err)
	}
	if !found {
		return nil, workerNotFoundAPIError(trimmed)
	}
	taints := normalizedWorkerTaints(record.Taints)
	return buildWorkerTaintsResponse(record, taints, taints), nil
}

func (p *nibProxy) findNibWorkerView(ctx context.Context, processID string) (WorkerView, bool, error) {
	resp, err := p.client.ListWorkers(ctx, true)
	if err != nil {
		return WorkerView{}, false, err
	}
	if resp == nil {
		return WorkerView{}, false, nil
	}
	for _, worker := range resp.Workers {
		if worker.ProcessID == processID {
			return buildWorkerViewFromNib(worker), true, nil
		}
	}
	return WorkerView{}, false, nil
}

func (p *nibProxy) getTask(ctx context.Context, taskID string, generation uint64) (*task.GetTaskResp, *apiError) {
	if p == nil || p.client == nil {
		return nil, serviceUnavailableAPIError("nib client is not configured")
	}
	var (
		resp *task.GetTaskResp
		err  error
	)
	if p.tasks != nil {
		resp, err = p.tasks.GetTask(ctx, taskID, generation)
	} else {
		resp, err = p.client.GetTask(ctx, taskID, generation)
	}
	if err != nil {
		return nil, mapNibError(err)
	}
	return resp, nil
}

func (p *nibProxy) invalidateTask(taskID string) {
	if p != nil && p.tasks != nil {
		p.tasks.InvalidateTask(taskID)
	}
}

func (p *nibProxy) supportsInteract() bool {
	if p == nil || p.client == nil {
		return false
	}
	_, ok := p.client.(NibInteractClient)
	return ok
}

func (p *nibProxy) interactTask(
	ctx context.Context,
	taskID string,
	req *nibclient.InteractTaskRequest,
) (*nibclient.InteractTaskResponse, error) {
	if p == nil || p.client == nil {
		return nil, errors.New("nib client is not configured")
	}
	client, ok := p.client.(NibInteractClient)
	if !ok {
		return nil, errors.New("nib client does not support interact")
	}
	return client.InteractTask(ctx, taskID, req)
}

func (p *nibProxy) interactTaskStream(
	ctx context.Context,
	taskID string,
	req *nibclient.InteractTaskRequest,
	onEvent func(nibclient.InteractEvent) error,
) error {
	if p == nil || p.client == nil {
		return errors.New("nib client is not configured")
	}
	client, ok := p.client.(NibInteractClient)
	if !ok {
		return errors.New("nib client does not support interact")
	}
	return client.InteractTaskStream(ctx, taskID, req, onEvent)
}

// nibTaskStatusToNodeStatus projects nib's closed task lifecycle onto the legacy node status
// enum so REST run and node reads stay JSON-compatible during the Stage 13 cutover.
func nibTaskStatusToNodeStatus(status model.TaskStatus) (runpkg.NodeStatus, bool) {
	switch status {
	case model.TaskStatusQueued, model.TaskStatusClaiming, model.TaskStatusLaunching:
		return runpkg.StatusQueuedSlot, true
	case model.TaskStatusRunning, model.TaskStatusPausing:
		return runpkg.StatusRunning, true
	case model.TaskStatusWaitingHuman, model.TaskStatusDecisionAnswered:
		return runpkg.StatusWaitingHuman, true
	case model.TaskStatusPaused:
		return runpkg.StatusPaused, true
	case model.TaskStatusSucceeded:
		return runpkg.StatusSucceeded, true
	case model.TaskStatusFailed, model.TaskStatusCanceled:
		return runpkg.StatusFailed, true
	default:
		return "", false
	}
}

func (p *nibProxy) listDecisions(ctx context.Context, filters ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, *apiError) {
	if p == nil || p.client == nil {
		return nil, serviceUnavailableAPIError("nib client is not configured")
	}
	resp, err := p.client.ListDecisions(ctx, filters...)
	if err != nil {
		return nil, mapNibError(err)
	}
	return resp, nil
}

// listScopedDecisions restricts every Decision Center read to records owned by sofa.
// A shared nib server may host other applications, and their cards must never leak into
// sofa's decision center or node detail projections.
func (p *nibProxy) listScopedDecisions(
	ctx context.Context,
	filter nibclient.DecisionFilter,
) (*nibclient.ListDecisionsResponse, *apiError) {
	filter.OwnerNamespace = nibDecisionOwnerNamespace
	filter.OwnerKind = nibDecisionOwnerKind
	resp, apiErr := p.listDecisions(ctx, filter)
	if apiErr != nil || resp == nil {
		return resp, apiErr
	}
	scoped := make([]nibclient.Decision, 0, len(resp.Decisions))
	for _, decision := range resp.Decisions {
		if nibDecisionOwnedBySofa(decision) {
			scoped = append(scoped, decision)
		}
	}
	return &nibclient.ListDecisionsResponse{Decisions: scoped}, nil
}

func nibDecisionOwnedBySofa(decision nibclient.Decision) bool {
	return decision.OwnerRef.Namespace == nibDecisionOwnerNamespace &&
		decision.OwnerRef.Kind == nibDecisionOwnerKind
}

// validateNibDecisionResponse enforces the same REST answer contract as the legacy NodeActor and
// RunActor trap path: top-level answers obey the shared byte quota, simple cards require a
// selection or text, and trap/arbitration cards enforce their declared choices and required
// feedback before a write can consume a pending decision.
func validateNibDecisionResponse(card runpkg.DecisionCard, req RespondDecisionRequest) error {
	answer := strings.TrimSpace(req.AnswerText)
	if len(answer) > session.MaxDecisionAnswerTextBytes {
		return fmt.Errorf("answer_text exceeds %d bytes", session.MaxDecisionAnswerTextBytes)
	}
	if len(card.Questions) > 0 {
		return validateNibStructuredAnswers(card.Questions, req.Answers)
	}
	selected := strings.TrimSpace(req.SelectedOption)
	if selected == "" && answer == "" {
		return errors.New("selected_option or answer_text is required")
	}
	switch card.Kind {
	case runpkg.DecisionKindTrapHuman:
		return validateNibTrapHumanAnswer(card, selected, answer)
	case runpkg.DecisionKindTrapPRClosed:
		return validateNibTrapPRClosedAnswer(selected)
	case runpkg.DecisionKindArbitration:
		return validateNibArbitrationAnswer(card, selected, answer)
	default:
		return nil
	}
}

func validateNibTrapHumanAnswer(card runpkg.DecisionCard, selected, answer string) error {
	if len(card.TrapOptions) > 0 {
		option, ok := lookupNibTrapOption(card.TrapOptions, selected)
		if !ok {
			return fmt.Errorf("selected_option %q is not a declared trap option", selected)
		}
		if option.RequireFeedback && answer == "" {
			return fmt.Errorf("option %q requires feedback, answer_text is required", selected)
		}
		return nil
	}
	if len(card.Options) > 0 && !slices.Contains(card.Options, selected) {
		return fmt.Errorf("selected_option %q is not a declared trap option", selected)
	}
	return nil
}

func lookupNibTrapOption(options []runpkg.TrapOption, id string) (runpkg.TrapOption, bool) {
	for _, option := range options {
		if option.ID == id {
			return option, true
		}
	}
	return runpkg.TrapOption{}, false
}

func validateNibTrapPRClosedAnswer(selected string) error {
	switch selected {
	case "continue_rework", "abort_run":
		return nil
	default:
		return fmt.Errorf("trap PR closed decision: unsupported option %q", selected)
	}
}

func validateNibArbitrationAnswer(card runpkg.DecisionCard, selected, answer string) error {
	allowed := card.Options
	if len(allowed) == 0 {
		allowed = []string{"approve_e2", "adopt_expert1", "adopt_expert2", "clarify_and_rework", "fail"}
	}
	if !slices.Contains(allowed, selected) {
		return fmt.Errorf("invalid arbitration option %q: selected_option is not a declared arbitration choice", selected)
	}
	if card.Arbitration == nil {
		return fmt.Errorf("arbitration card %q is missing its arbitration context", card.CardID)
	}
	arb := card.Arbitration
	switch selected {
	case "approve_e2":
		directive := runnerpkg.ArbitrationResumeDirective{
			Action:          runnerpkg.ArbitrationDirectiveApproveE2,
			CheckpointSeq:   arb.CheckpointSeq,
			FinalSHA:        arb.FinalSHA,
			HasArtifacts:    arb.HasArtifacts,
			ArtifactsSHA256: arb.ArtifactsSHA256,
		}
		if err := directive.ValidateApproveE2Fingerprint(); err != nil {
			return fmt.Errorf("arbitration card %q cannot approve e2: %w", card.CardID, err)
		}
	case "adopt_expert1":
		if arb.Expert1 == nil {
			return fmt.Errorf("arbitration card %q is missing the expert1 opinion", card.CardID)
		}
	case "adopt_expert2":
		if arb.Expert2 == nil {
			return fmt.Errorf("arbitration card %q is missing the expert2 opinion", card.CardID)
		}
	case "clarify_and_rework":
		if answer == "" {
			return errors.New("clarify_and_rework requires non-empty answer_text: answer_text is required")
		}
	}
	return nil
}

func validateNibStructuredAnswers(
	questions []session.DecisionQuestion,
	answers map[string]runpkg.DecisionAnswer,
) error {
	byID := make(map[string]session.DecisionQuestion, len(questions))
	required := make([]string, 0, len(questions))
	for _, question := range questions {
		byID[question.ID] = question
		required = append(required, question.ID)
	}
	answered := false
	answerIDs := make([]string, 0, len(answers))
	for id := range answers {
		answerIDs = append(answerIDs, id)
	}
	sort.Strings(answerIDs)
	for _, id := range answerIDs {
		answer := answers[id]
		question, ok := byID[id]
		if !ok {
			return fmt.Errorf("unknown question ID %q", id)
		}
		text := strings.TrimSpace(answer.Text)
		if len(text) > session.MaxDecisionPerQuestionNoteByte {
			return fmt.Errorf("answer for question %q exceeds %d bytes", id, session.MaxDecisionPerQuestionNoteByte)
		}
		selected := make([]string, 0, len(answer.SelectedOptions))
		for _, option := range answer.SelectedOptions {
			trimmed := strings.TrimSpace(option)
			if !slices.Contains(question.Options, trimmed) {
				return fmt.Errorf("selected option %q is not declared for question %q", trimmed, id)
			}
			selected = append(selected, trimmed)
		}
		if len(selected) > 1 && !question.MultiSelect {
			return fmt.Errorf("question %q is single-select; select at most one option", id)
		}
		if len(selected) > 0 || text != "" {
			answered = true
		}
	}
	if !answered {
		return fmt.Errorf("at least one answer is required for one of: %s", strings.Join(required, ", "))
	}
	return nil
}

func (p *nibProxy) answerDecision(ctx context.Context, decisionID string, req nibclient.AnswerDecisionRequest) (*nibclient.AnswerDecisionResponse, *apiError) {
	if p == nil || p.client == nil {
		return nil, serviceUnavailableAPIError("nib client is not configured")
	}
	resp, err := p.client.AnswerDecision(ctx, decisionID, req)
	if err != nil {
		return nil, mapNibError(err)
	}
	return resp, nil
}

func (p *nibProxy) createDecision(ctx context.Context, req nibclient.CreateDecisionRequest) (*nibclient.Decision, *apiError) {
	if p == nil || p.client == nil {
		return nil, serviceUnavailableAPIError("nib client is not configured")
	}
	resp, err := p.client.CreateDecision(ctx, req)
	if err != nil {
		return nil, mapNibError(err)
	}
	return resp, nil
}

func (p *nibProxy) submitDecisionAnswer(
	ctx context.Context,
	decision nibclient.Decision,
	card runpkg.DecisionCard,
	req RespondDecisionRequest,
) (*nibclient.AnswerDecisionResponse, *apiError) {
	directive, err := buildNibArbitrationDirective(card, req)
	if err != nil {
		return nil, badRequestAPIError(err.Error())
	}
	raw, err := encodeNibDecisionAnswer(req.SelectedOption, req.AnswerText, req.Answers, directive, req.cumulativeGrantedWritablePaths)
	if err != nil {
		return nil, badRequestAPIError(err.Error())
	}
	owner := decision.OwnerRef
	return p.answerDecision(ctx, strings.TrimSpace(decision.ID), nibclient.AnswerDecisionRequest{
		OwnerRef:   &owner,
		TaskID:     decision.TaskID,
		Generation: decision.Generation,
		Answer:     raw,
	})
}

func (p *nibProxy) decisionRunIDs(ctx context.Context, status runpkg.DecisionCardStatus) ([]string, *apiError) {
	if !p.hasClient() {
		return nil, nil
	}
	filter := nibclient.DecisionFilter{}
	if status != "" && status != runpkg.DecisionStatusInvalidated {
		filter.Status = strings.ToUpper(string(status))
	}
	resp, apiErr := p.listScopedDecisions(ctx, filter)
	if apiErr != nil {
		return nil, apiErr
	}
	if resp == nil {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(resp.Decisions))
	runIDs := make([]string, 0, len(resp.Decisions))
	for _, decision := range resp.Decisions {
		runID := strings.TrimSpace(decision.OwnerRef.ID)
		if runID == "" {
			continue
		}
		if _, ok := seen[runID]; ok {
			continue
		}
		seen[runID] = struct{}{}
		runIDs = append(runIDs, runID)
	}
	return runIDs, nil
}

// nibProxyError carries an HTTP-shaped nib proxy failure across shared orchestration
// boundaries so REST and MCP surfaces keep their existing status semantics.
type nibProxyError struct {
	apiErr *apiError
}

func (e *nibProxyError) Error() string {
	if e == nil || e.apiErr == nil {
		return ""
	}
	return payloadMessage(e.apiErr.Payload)
}

func (e *nibProxyError) Unwrap() error {
	if e == nil || e.apiErr == nil {
		return nil
	}
	return e.apiErr.Cause
}

func wrapNibProxyError(apiErr *apiError) error {
	if apiErr == nil {
		return nil
	}
	return &nibProxyError{apiErr: apiErr}
}

func nibProxyAPIError(err error) *apiError {
	var proxyErr *nibProxyError
	if errors.As(err, &proxyErr) {
		return proxyErr.apiErr
	}
	return nil
}

// decisionCards fetches the Decision Center projection through nib/client. The bool reports
// whether a nib client is configured so callers can retain the legacy backend fallback.
func (p *nibProxy) decisionCards(
	ctx context.Context,
	runID string,
	status runpkg.DecisionCardStatus,
) ([]nibclient.Decision, bool, *apiError) {
	if !p.hasClient() {
		return nil, false, nil
	}
	filter := nibclient.DecisionFilter{}
	// INVALIDATED is a server projection of stale raw PENDING cards, so upstream filtering must
	// not drop those candidates before the projection can run.
	if status != "" && status != runpkg.DecisionStatusInvalidated {
		filter.Status = strings.ToUpper(string(status))
	}
	if trimmed := strings.TrimSpace(runID); trimmed != "" {
		filter.OwnerID = trimmed
	}
	resp, apiErr := p.listScopedDecisions(ctx, filter)
	if apiErr != nil {
		return nil, true, apiErr
	}
	if resp == nil {
		return nil, true, nil
	}
	return append([]nibclient.Decision(nil), resp.Decisions...), true, nil
}

func (p *nibProxy) nodeDecisionCards(
	ctx context.Context,
	runID, nodeAddr string,
	status runpkg.DecisionCardStatus,
) ([]nibclient.Decision, bool, *apiError) {
	if !p.hasClient() {
		return nil, false, nil
	}
	filter := nibclient.DecisionFilter{
		OwnerID:    strings.TrimSpace(runID),
		OwnerSubID: strings.TrimSpace(nodeAddr),
	}
	if status != "" {
		filter.Status = strings.ToUpper(string(status))
	}
	resp, apiErr := p.listScopedDecisions(ctx, filter)
	if apiErr != nil {
		return nil, true, apiErr
	}
	if resp == nil {
		return nil, true, nil
	}
	return append([]nibclient.Decision(nil), resp.Decisions...), true, nil
}

// nodeTrapCards returns the taskless nib decisions owned by a run for one node. These are the
// RunActor-owned trap gates; task-linked decisions remain NodeActor request cards.
func (p *nibProxy) nodeTrapCards(
	ctx context.Context,
	runID, nodeAddr string,
) ([]nibclient.Decision, *apiError) {
	if !p.hasClient() {
		return nil, nil
	}
	resp, apiErr := p.listScopedDecisions(ctx, nibclient.DecisionFilter{
		OwnerID:    strings.TrimSpace(runID),
		OwnerSubID: strings.TrimSpace(nodeAddr),
	})
	if apiErr != nil {
		return nil, apiErr
	}
	if resp == nil {
		return nil, nil
	}
	out := make([]nibclient.Decision, 0, len(resp.Decisions))
	for _, decision := range resp.Decisions {
		if strings.TrimSpace(decision.TaskID) != "" {
			continue
		}
		out = append(out, decision)
	}
	return out, nil
}

// nibDecisionNeedsRunTrapMetadata reports whether a taskless human trap decision carries the
// RunActor correlation that keeps rich display metadata in NibTrapDecisions rather than in the
// GetRunState projection. Only those cards need the scoped RunActor metadata read.
func nibDecisionNeedsRunTrapMetadata(decision nibclient.Decision) bool {
	return strings.TrimSpace(decision.TaskID) == "" &&
		strings.HasPrefix(strings.TrimSpace(decision.OwnerRef.CorrelationID), "trap-human:")
}

func (p *nibProxy) findDecision(
	ctx context.Context,
	cardID, runID string,
) (*nibclient.Decision, bool, *apiError) {
	if !p.hasClient() {
		return nil, false, nil
	}
	cardID = strings.TrimSpace(cardID)
	if cardID == "" {
		return nil, false, nil
	}
	filter := nibclient.DecisionFilter{}
	if trimmed := strings.TrimSpace(runID); trimmed != "" {
		filter.OwnerID = trimmed
	}
	resp, apiErr := p.listScopedDecisions(ctx, filter)
	if apiErr != nil {
		return nil, false, apiErr
	}
	hit, ok := findDecisionInList(resp, cardID)
	return hit, ok, nil
}

func findDecisionInList(resp *nibclient.ListDecisionsResponse, cardID string) (*nibclient.Decision, bool) {
	if resp == nil {
		return nil, false
	}
	for i := range resp.Decisions {
		if resp.Decisions[i].ID == cardID {
			return &resp.Decisions[i], true
		}
	}
	return nil, false
}

type nibDecisionAnswer struct {
	SelectedOption       string                                `json:"selected_option,omitempty"`
	AnswerText           string                                `json:"answer_text,omitempty"`
	Outcome              string                                `json:"outcome,omitempty"`
	Feedback             string                                `json:"feedback,omitempty"`
	Answers              map[string]runpkg.DecisionAnswer      `json:"answers,omitempty"`
	ArbitrationDirective *runnerpkg.ArbitrationResumeDirective `json:"arbitration_directive,omitempty"`
	GrantedWritablePaths []string                              `json:"granted_writable_paths,omitempty"`
}

func encodeNibDecisionAnswer(
	selected, text string,
	answers map[string]runpkg.DecisionAnswer,
	directive *runnerpkg.ArbitrationResumeDirective,
	grantedWritablePaths []string,
) (json.RawMessage, error) {
	payload := nibDecisionAnswer{
		SelectedOption:       selected,
		AnswerText:           text,
		Outcome:              selected,
		Feedback:             text,
		Answers:              answers,
		ArbitrationDirective: directive,
		GrantedWritablePaths: grantedWritablePaths,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode nib decision answer: %w", err)
	}
	return raw, nil
}

func decisionCardFromNib(decision nibclient.Decision) runpkg.DecisionCard {
	status := runpkg.DecisionCardStatus(strings.ToUpper(strings.TrimSpace(decision.Status)))
	if status == "" {
		status = runpkg.DecisionStatusPending
	}
	card := runpkg.DecisionCard{
		CardID:    decision.ID,
		RunID:     decision.OwnerRef.ID,
		NodeAddr:  decision.OwnerRef.SubID,
		Epoch:     nibDecisionEpoch(decision.OwnerRef.CorrelationID),
		Kind:      decisionKindFromNib(decision),
		Status:    status,
		Question:  decision.Prompt,
		CreatedAt: decision.CreatedAt,
		UpdatedAt: decision.CreatedAt,
	}
	applyNibDecisionMetadata(&card, decision.Metadata)
	if strings.EqualFold(strings.TrimSpace(decision.Status), "answered") {
		selected, feedback, answers, granted := decodeNibDecisionAnswer(decision.Answer)
		card.SelectedOption = selected
		card.AnswerText = feedback
		card.Answers = answers
		card.GrantedWritablePaths = granted
		card.ResultJSON = append(json.RawMessage(nil), decision.Answer...)
		answered := decision.AnsweredAt
		card.AnsweredAt = &answered
		card.UpdatedAt = decision.AnsweredAt
	}
	return card
}

func decisionKindFromNib(decision nibclient.Decision) runpkg.DecisionCardKind {
	correlation := strings.ToLower(strings.TrimSpace(decision.OwnerRef.CorrelationID))
	switch {
	case strings.HasPrefix(correlation, "trap-pr-closed"):
		return runpkg.DecisionKindTrapPRClosed
	case strings.HasPrefix(correlation, "trap-human"):
		return runpkg.DecisionKindTrapHuman
	case strings.TrimSpace(decision.TaskID) == "" &&
		decision.OwnerRef.Namespace == "sofa" && decision.OwnerRef.Kind == "sofa.node":
		return runpkg.DecisionKindTrapHuman
	default:
		return runpkg.DecisionKindRequestDecision
	}
}

func nibDecisionEpoch(correlationID string) uint64 {
	if !strings.HasPrefix(correlationID, "trap-human:") {
		return 0
	}
	parts := strings.Split(strings.TrimPrefix(correlationID, "trap-human:"), ":")
	if len(parts) != 2 {
		return 0
	}
	epoch, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return 0
	}
	return epoch
}

func decodeNibDecisionAnswer(raw json.RawMessage) (selected, feedback string, answers map[string]runpkg.DecisionAnswer, granted []string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", "", nil, nil
	}
	var payload nibDecisionAnswer
	if err := json.Unmarshal(raw, &payload); err == nil {
		selected = nitFirstNonEmpty(payload.SelectedOption, payload.Outcome)
		feedback = nitFirstNonEmpty(payload.AnswerText, payload.Feedback)
		if len(payload.Answers) > 0 {
			answers = make(map[string]runpkg.DecisionAnswer, len(payload.Answers))
			for id, answer := range payload.Answers {
				answers[id] = runpkg.DecisionAnswer{
					SelectedOptions: append([]string(nil), answer.SelectedOptions...),
					Text:            answer.Text,
				}
			}
		}
		if len(payload.GrantedWritablePaths) > 0 {
			granted = slices.Clone(payload.GrantedWritablePaths)
		}
		return selected, feedback, answers, granted
	}
	var plain string
	if err := json.Unmarshal(raw, &plain); err == nil {
		return strings.TrimSpace(plain), "", nil, nil
	}
	return trimmed, "", nil, nil
}

func nibDecisionOutcome(raw json.RawMessage, fallback string) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return fallback
	}
	var payload nibDecisionAnswer
	if err := json.Unmarshal(raw, &payload); err == nil {
		if outcome := strings.TrimSpace(payload.Outcome); outcome != "" {
			return outcome
		}
		return fallback
	}
	var plain string
	if err := json.Unmarshal(raw, &plain); err == nil {
		return strings.TrimSpace(plain)
	}
	return fallback
}

func nitFirstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func mergeDecisionCardMetadata(card, meta runpkg.DecisionCard) runpkg.DecisionCard {
	if meta.CardID == "" || meta.CardID != card.CardID {
		return card
	}
	card = mergeDecisionCardContext(card, meta)
	return mergeDecisionCardPresentation(card, meta)
}

func mergeDecisionCardContext(card, meta runpkg.DecisionCard) runpkg.DecisionCard {
	if card.RunID == "" {
		card.RunID = meta.RunID
	}
	if card.NodeAddr == "" {
		card.NodeAddr = meta.NodeAddr
	}
	if card.Epoch == 0 && meta.Epoch != 0 {
		card.Epoch = meta.Epoch
	}
	if meta.Kind != "" {
		card.Kind = meta.Kind
	}
	if meta.Status == runpkg.DecisionStatusInvalidated {
		card.Status = meta.Status
		if meta.InvalidatedReason != "" {
			card.InvalidatedReason = meta.InvalidatedReason
		}
		if !meta.UpdatedAt.IsZero() {
			card.UpdatedAt = meta.UpdatedAt
		}
	}
	if card.Question == "" {
		card.Question = meta.Question
	}
	if card.Context == "" {
		card.Context = meta.Context
	}
	if len(card.Options) == 0 {
		card.Options = meta.Options
	}
	if len(card.TrapOptions) == 0 {
		card.TrapOptions = meta.TrapOptions
	}
	if card.TrapType == "" {
		card.TrapType = meta.TrapType
	}
	if card.TrapName == "" {
		card.TrapName = meta.TrapName
	}
	if card.CommitSHA == "" {
		card.CommitSHA = meta.CommitSHA
	}
	if len(card.ArtifactIDs) == 0 {
		card.ArtifactIDs = meta.ArtifactIDs
	}
	if len(card.Artifacts) == 0 {
		card.Artifacts = meta.Artifacts
	}
	if card.Epoch == 0 {
		card.Epoch = meta.Epoch
	}
	if card.CreatedAt.IsZero() {
		card.CreatedAt = meta.CreatedAt
	}
	return card
}

func mergeDecisionCardPresentation(card, meta runpkg.DecisionCard) runpkg.DecisionCard {
	if card.Category == "" {
		card.Category = meta.Category
	}
	if len(card.Tags) == 0 {
		card.Tags = meta.Tags
	}
	if card.Recommended == "" {
		card.Recommended = meta.Recommended
	}
	if card.RecommendedReason == "" {
		card.RecommendedReason = meta.RecommendedReason
	}
	if card.PauseReason == "" {
		card.PauseReason = meta.PauseReason
	}
	if len(card.OptionHints) == 0 {
		card.OptionHints = meta.OptionHints
	}
	if len(card.Questions) == 0 {
		card.Questions = meta.Questions
	}
	if len(card.Answers) == 0 {
		card.Answers = meta.Answers
	}
	if !card.HasWidget {
		card.HasWidget = meta.HasWidget
	}
	if card.WidgetBlobKey == "" {
		card.WidgetBlobKey = meta.WidgetBlobKey
	}
	if card.WidgetSHA256 == "" {
		card.WidgetSHA256 = meta.WidgetSHA256
	}
	if card.WidgetHTML == "" {
		card.WidgetHTML = meta.WidgetHTML
	}
	if card.Snapshot == nil {
		card.Snapshot = meta.Snapshot
	}
	if card.Arbitration == nil {
		card.Arbitration = meta.Arbitration
	}
	return card
}

func buildWorkersResponseFromNib(nibResp *nibclient.WorkersResponse) *WorkersResponse {
	resp := &WorkersResponse{
		Workers:       []WorkerView{},
		PendingClaims: []PendingClaimView{},
	}
	if nibResp == nil {
		return resp
	}
	resp.PendingQueueDepth = nibResp.PendingQueueDepth
	for _, worker := range nibResp.Workers {
		resp.Workers = append(resp.Workers, buildWorkerViewFromNib(worker))
	}
	for _, claim := range nibResp.PendingClaims {
		resp.PendingClaims = append(resp.PendingClaims, pendingClaimViewFromNib(claim))
	}
	if nibResp.ActiveDrain != nil {
		resp.ActiveDrain = activeDrainViewFromNib(nibResp.ActiveDrain)
	}
	sort.SliceStable(resp.Workers, func(i, j int) bool {
		return resp.Workers[i].ProcessID < resp.Workers[j].ProcessID
	})
	return resp
}

func buildWorkerViewFromNib(worker nibclient.WorkerView) WorkerView {
	leases := leaseViewsFromNib(worker.ActiveLeases)
	view := WorkerView{
		ProcessID:         worker.ProcessID,
		AppID:             worker.AppID,
		Status:            worker.Status,
		AllowHostSandbox:  worker.AllowHostSandbox,
		SupportedRuntimes: resolveSupportedRuntimes(worker.Attributes, worker.AllowHostSandbox),
		NestedVirt:        strings.EqualFold(strings.TrimSpace(worker.Attributes["cpu.nested_virt"]), "true"),
		Attributes:        sanitizedAttributes(worker.Attributes),
		Resources: ResourcesView{
			TotalMilliCPU:          worker.TotalMilliCPU,
			AllocatableMilliCPU:    worker.AllocatableMilliCPU,
			TotalMemoryBytes:       worker.TotalMemoryBytes,
			AllocatableMemoryBytes: worker.AllocatableMemoryBytes,
			UsedMilliCPU:           worker.UsedMilliCPU,
			UsedMemoryBytes:        worker.UsedMemoryBytes,
			ActiveSlots:            worker.ActiveSlots,
			MaxConcurrency:         worker.MaxConcurrency,
		},
		ActiveLeases:     leases,
		Devices:          annotateDeviceLeases(deviceViewsFromGroups(worker.Devices), leases),
		Taints:           normalizedWorkerTaints(worker.Taints),
		ReservedForDrain: reservedForDrainViewFromNib(worker.ReservedForDrain),
	}
	return view
}

func leaseViewsFromNib(leases []nibclient.WorkerLeaseView) []LeaseView {
	out := make([]LeaseView, 0, len(leases))
	for _, lease := range leases {
		out = append(out, LeaseView{
			LeaseKey:    lease.LeaseKey,
			RunID:       lease.RunID,
			NodeAddr:    lease.NodeAddr,
			MilliCPU:    lease.MilliCPU,
			MemoryBytes: lease.MemoryBytes,
			DeviceIDs:   append([]string(nil), lease.DeviceIDs...),
		})
	}
	return out
}

func reservedForDrainViewFromNib(view *nibclient.WorkerReservedForDrain) *ReservedForDrainView {
	if view == nil {
		return nil
	}
	return &ReservedForDrainView{
		LeaseKey:          view.LeaseKey,
		RunID:             view.RunID,
		NodeAddr:          view.NodeAddr,
		MilliCPU:          view.MilliCPU,
		MemoryBytes:       view.MemoryBytes,
		RequestedGPUCount: view.RequestedGPUCount,
	}
}

func pendingClaimViewFromNib(claim nibclient.WorkerPendingClaimView) PendingClaimView {
	return PendingClaimView{
		LeaseKey:           claim.LeaseKey,
		RunID:              claim.RunID,
		NodeAddr:           claim.NodeAddr,
		MilliCPU:           claim.MilliCPU,
		MemoryBytes:        claim.MemoryBytes,
		RequestedGPUCount:  claim.RequestedGPUCount,
		RequiredArch:       claim.RequiredArch,
		RequireHostSandbox: claim.RequireHostSandbox,
		RequestedAt:        formatWorkerTime(claim.RequestedAt),
		Attempts:           claim.Attempts,
		LastRejections: PlacementRejectionsView{
			UnhealthyOrDead: claim.LastRejections.UnhealthyOrDead,
			HostDisabled:    claim.LastRejections.HostDisabled,
			Constraint:      claim.LastRejections.Constraint,
			CPUMemory:       claim.LastRejections.CPUMemory,
			Device:          claim.LastRejections.Device,
			ActiveDrain:     claim.LastRejections.ActiveDrain,
			Tainted:         claim.LastRejections.Tainted,
		},
	}
}

func activeDrainViewFromNib(view *nibclient.WorkerActiveDrainView) *ActiveDrainView {
	if view == nil {
		return nil
	}
	return &ActiveDrainView{
		LeaseKey:          view.LeaseKey,
		RunID:             view.RunID,
		NodeAddr:          view.NodeAddr,
		TargetProcessID:   view.TargetProcessID,
		MilliCPU:          view.MilliCPU,
		MemoryBytes:       view.MemoryBytes,
		RequestedGPUCount: view.RequestedGPUCount,
		ReservedAt:        formatWorkerTime(view.ReservedAt),
	}
}

func annotateDeviceLeases(devices []DeviceView, leases []LeaseView) []DeviceView {
	owners := make(map[string]LeaseView)
	for _, lease := range leases {
		for _, deviceID := range lease.DeviceIDs {
			if _, exists := owners[deviceID]; !exists {
				owners[deviceID] = lease
			}
		}
	}
	for i := range devices {
		lease, exists := owners[devices[i].ID]
		if !exists {
			continue
		}
		devices[i].LeasedByKey = lease.LeaseKey
		devices[i].RunID = lease.RunID
		devices[i].NodeAddr = lease.NodeAddr
	}
	return devices
}

func deviceViewsFromGroups(groups []sched.NodeDeviceGroup) []DeviceView {
	devices := []DeviceView{}
	for _, group := range groups {
		groupMemory := parseDeviceMemory(group.Attributes["memory"])
		isMIG := strings.EqualFold(group.Attributes["is_mig"], "true")
		for _, instance := range group.Instances {
			devices = append(devices, DeviceView{
				Vendor:      group.Vendor,
				Type:        group.Type,
				Model:       group.Model,
				ID:          instance.ID,
				MemoryBytes: groupMemory,
				IsMIG:       isMIG,
				Healthy:     instance.Healthy,
				HealthDesc:  instance.HealthDesc,
			})
		}
	}
	return devices
}

func buildWorkerTaintsResponseFromView(view WorkerView, taints []string) *WorkerTaintsResponse {
	return &WorkerTaintsResponse{
		ProcessID:      view.ProcessID,
		Status:         view.Status,
		Taints:         taints,
		PreviousTaints: normalizedWorkerTaints(view.Taints),
		ActiveSlots:    view.Resources.ActiveSlots,
		MaxConcurrency: view.Resources.MaxConcurrency,
		Drained:        view.Status != string(registry.StatusDead) && view.Resources.ActiveSlots == 0 && len(taints) > 0,
	}
}

// mapNibError converts a nib/client failure into the control-plane REST shape.
func mapNibError(err error) *apiError {
	if err == nil {
		return nil
	}
	var apiErr *nibclient.APIError
	if errors.As(err, &apiErr) {
		return mapNibAPIError(apiErr)
	}
	return &apiError{
		Status:  http.StatusBadGateway,
		Payload: errorPayload(fmt.Sprintf("nib client error: %v", err)),
		Cause:   err,
	}
}

func mapNibAPIError(apiErr *nibclient.APIError) *apiError {
	status := apiErr.StatusCode
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	message := strings.TrimSpace(apiErr.Message)
	if message == "" {
		message = apiErr.Error()
	}
	payload := errorPayload(message)
	if apiErr.Code != "" {
		payload["code"] = apiErr.Code
	}
	return &apiError{Status: status, Payload: payload, Cause: apiErr}
}
