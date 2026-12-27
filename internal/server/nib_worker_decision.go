package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	internalsession "github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
)

type nibTaskResumer interface {
	ResumeTask(ctx context.Context, req task.ResumeTaskReq) (*task.ResumeTaskResp, error)
}

type nibWorkerDecisionMetadata struct {
	Kind                   run.DecisionCardKind            `json:"kind,omitempty"`
	Epoch                  uint64                          `json:"epoch,omitempty"`
	Options                []string                        `json:"options,omitempty"`
	Recommended            string                          `json:"recommended,omitempty"`
	RecommendedReason      string                          `json:"recommended_reason,omitempty"`
	OptionHints            map[string]string               `json:"option_hints,omitempty"`
	Context                string                          `json:"context,omitempty"`
	Category               session.DecisionCategory        `json:"category,omitempty"`
	Tags                   []string                        `json:"tags,omitempty"`
	PauseReason            string                          `json:"pause_reason,omitempty"`
	RequestedWritablePaths []string                        `json:"requested_writable_paths,omitempty"`
	Questions              []session.DecisionQuestion      `json:"questions,omitempty"`
	Arbitration            *run.ArbitrationDecisionContext `json:"arbitration,omitempty"`
	WidgetHTML             string                          `json:"widget_html,omitempty"`
	WidgetBlobKey          string                          `json:"widget_blob_key,omitempty"`
	WidgetSHA256           string                          `json:"widget_sha256,omitempty"`
	HasWidget              bool                            `json:"has_widget,omitempty"`
}

type nibWorkerOutcomePayload struct {
	Status              model.TaskStatus                   `json:"status"`
	OutcomeStatus       string                             `json:"outcome_status"`
	TaskID              string                             `json:"task_id"`
	Generation          uint64                             `json:"generation"`
	Attempt             uint64                             `json:"attempt"`
	PauseReason         string                             `json:"pause_reason,omitempty"`
	FailureReason       string                             `json:"failure_reason,omitempty"`
	DecisionRequest     *session.DecisionRequest           `json:"decision_request,omitempty"`
	ArbitrationDecision *runner.ArbitrationDecisionPayload `json:"arbitration_decision,omitempty"`
}

func deterministicWorkerDecisionID(taskID string, generation, attempt uint64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:g%d:a%d", strings.TrimSpace(taskID), generation, attempt)))
	return "dec-w-" + hex.EncodeToString(sum[:12])
}

func (s *Server) handleNibWorkerOutcomeDecision(ctx context.Context, event task.TaskEvent) {
	if s == nil || len(event.Payload) == 0 {
		return
	}
	var payload nibWorkerOutcomePayload
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return
	}
	isWaiting := strings.EqualFold(strings.TrimSpace(payload.OutcomeStatus), string(runner.StatusWaitingHuman)) ||
		payload.Status == model.TaskStatusWaitingHuman
	if !isWaiting {
		return
	}
	proxy := s.nibProxy()
	if !proxy.hasClient() {
		return
	}
	req, ok := buildWorkerDecisionCreateRequest(event, payload)
	if !ok {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.offloadNibDecisionWidget(ctx, &req)
	saved, apiErr := proxy.createDecision(ctx, req)
	if apiErr != nil && apiErr.Status != http.StatusConflict {
		return
	}
	created := apiErr == nil
	if taskID := strings.TrimSpace(req.TaskID); taskID != "" {
		proxy.invalidateTask(taskID)
	}
	s.invalidateRunCache(event.RunID)
	s.publishNibTaskStatus(event, run.StatusWaitingHuman)
	if created {
		s.publishNibDecisionRequested(ctx, event, req, saved)
	}
}

func (s *Server) offloadNibDecisionWidget(ctx context.Context, req *nibclient.CreateDecisionRequest) {
	if s == nil || req == nil || s.cfg.BlobStore == nil || len(req.Metadata) == 0 {
		return
	}
	var meta nibWorkerDecisionMetadata
	if err := json.Unmarshal(req.Metadata, &meta); err != nil || meta.WidgetHTML == "" {
		return
	}
	runID := strings.TrimSpace(req.OwnerRef.ID)
	cardID := strings.TrimSpace(req.ID)
	if runID == "" || cardID == "" {
		return
	}
	key := fmt.Sprintf("runs/%s/decisions/%s/widget.html", runID, cardID)
	if err := blob.ValidateKey(key); err != nil {
		return
	}
	sum := sha256.Sum256([]byte(meta.WidgetHTML))
	digest := hex.EncodeToString(sum[:])
	if !s.claimNibDecisionWidgetKey(ctx, key, meta.WidgetHTML, digest) {
		return
	}
	meta.WidgetBlobKey = key
	meta.WidgetSHA256 = digest
	meta.HasWidget = true
	meta.WidgetHTML = ""
	raw, err := json.Marshal(meta)
	if err != nil {
		return
	}
	req.Metadata = raw
}

// claimNibDecisionWidgetKey ensures an outcome rejected by nib can never replace bytes referenced
// by an already persisted card. Existing matching content is reused; conflicting content keeps the
// request on its inline widget fallback so the stored blob stays intact.
func (s *Server) claimNibDecisionWidgetKey(ctx context.Context, key, html, digest string) bool {
	existing, err := s.cfg.BlobStore.Stat(ctx, key)
	switch {
	case err == nil:
		return existing.SHA256 == digest
	case !errors.Is(err, blob.ErrNotFound):
		return false
	}
	_, err = s.cfg.BlobStore.Put(ctx, key, strings.NewReader(html), digest)
	return err == nil
}

func (s *Server) publishNibDecisionRequested(
	ctx context.Context,
	event task.TaskEvent,
	req nibclient.CreateDecisionRequest,
	saved *nibclient.Decision,
) {
	if s == nil {
		return
	}
	cardID := strings.TrimSpace(req.ID)
	if cardID == "" {
		return
	}
	runID := strings.TrimSpace(event.RunID)
	if runID == "" {
		runID = strings.TrimSpace(req.OwnerRef.ID)
	}
	nodeAddr := strings.TrimSpace(event.NodeAddr)
	if nodeAddr == "" {
		nodeAddr = strings.TrimSpace(req.OwnerRef.SubID)
	}
	summary := summarizeNibDecisionMetadata(req.Metadata)
	deepLink := fmt.Sprintf(
		"/decisions/%s?run=%s&node=%s",
		url.PathEscape(cardID),
		url.QueryEscape(runID),
		url.QueryEscape(nodeAddr),
	)
	payload, err := json.Marshal(struct {
		Kind         string   `json:"kind"`
		CardID       string   `json:"card_id"`
		RunID        string   `json:"run_id"`
		NodeAddr     string   `json:"node_addr"`
		Namespace    string   `json:"namespace,omitempty"`
		Epoch        uint64   `json:"epoch,omitempty"`
		TaskID       string   `json:"task_id,omitempty"`
		DecisionKind string   `json:"decision_kind,omitempty"`
		Category     string   `json:"category,omitempty"`
		Tags         []string `json:"tags,omitempty"`
		HasWidget    bool     `json:"has_widget"`
		DeepLink     string   `json:"deeplink"`
	}{
		Kind:         "decision_requested",
		CardID:       cardID,
		RunID:        runID,
		NodeAddr:     nodeAddr,
		Namespace:    strings.TrimSpace(req.OwnerRef.Namespace),
		Epoch:        event.Epoch,
		TaskID:       strings.TrimSpace(req.TaskID),
		DecisionKind: string(summary.Kind),
		Category:     string(summary.Category),
		Tags:         slices.Clone(summary.Tags),
		HasWidget:    summary.HasWidget,
		DeepLink:     deepLink,
	})
	if err != nil {
		return
	}
	if s.hub != nil {
		s.hub.Publish(WSEvent{
			Topic:     run.DefaultRunEventsTopic,
			Type:      "decision_requested",
			RunID:     runID,
			NodeAddr:  nodeAddr,
			Epoch:     event.Epoch,
			Timestamp: taskEventTimestamp(event),
			Payload:   payload,
		})
	}
	s.observeNibDecisionForEvents(ctx, event, req, saved)
}

func (s *Server) observeNibDecisionForEvents(
	ctx context.Context,
	event task.TaskEvent,
	req nibclient.CreateDecisionRequest,
	saved *nibclient.Decision,
) {
	if s == nil || s.mcpEvents == nil {
		return
	}
	runID := strings.TrimSpace(event.RunID)
	if runID == "" {
		runID = strings.TrimSpace(req.OwnerRef.ID)
	}
	if runID == "" {
		return
	}
	raw, err := json.Marshal(struct {
		RunID string `json:"run_id"`
	}{RunID: runID})
	if err != nil {
		return
	}
	obs, err := s.runObservation(ctx, raw)
	if err != nil {
		obs, err = s.nibDecisionRunObservation(ctx, runID)
		if err != nil {
			// Never feed an invented snapshot to the ingestor: without authoritative run state the
			// projection would be overwritten and phantom transitions emitted. Skipping the journal
			// observation keeps the last known run/node projection intact.
			return
		}
	}
	card := nibDecisionObservation(saved, req)
	if card.CardID == "" {
		return
	}
	base := obs
	base.Decisions = slices.DeleteFunc(slices.Clone(obs.Decisions), func(existing mcpserver.DecisionObservation) bool {
		return existing.CardID == card.CardID
	})
	// Seed the baseline on the first-ever observation so the newly created card is a transition,
	// not part of the swallowed first snapshot.
	_ = s.mcpEvents.ObserveRun(ctx, base)
	next := base
	next.Decisions = append(slices.Clone(base.Decisions), card)
	_ = s.mcpEvents.ObserveRun(ctx, next)
}

// nibDecisionRunObservation builds an authoritative run projection straight from the run state
// when runObservation cannot read the supplemental legacy decision listing. The namespace, status,
// plan SHA and nodes still come from the control plane so the ingestor diffs no phantom run or
// node transitions; the saved nib card supplies the decision transition itself.
func (s *Server) nibDecisionRunObservation(ctx context.Context, runID string) (mcpserver.RunObservation, error) {
	if s == nil || s.cfg.Backend == nil {
		return mcpserver.RunObservation{}, errRunObservationUnavailable
	}
	state, err := s.cfg.Backend.GetRunState(ctx, runID)
	if err != nil || state == nil {
		return mcpserver.RunObservation{}, errRunObservationUnavailable
	}
	obs := mcpserver.RunObservation{
		RunID:     runID,
		Namespace: state.Namespace,
		Status:    string(state.Status),
		PlanSHA:   state.PlanSHA256,
	}
	for _, nodeState := range state.Nodes {
		addr := strings.TrimSpace(nodeState.CanonicalAddress)
		if addr == "" {
			addr = strings.TrimSpace(nodeState.Address)
		}
		obs.Nodes = append(obs.Nodes, mcpserver.NodeObservation{
			NodeAddr:     addr,
			NodeKind:     nodeState.Kind,
			Status:       string(nodeState.Status),
			Epoch:        nodeState.CurrentEpoch,
			WorkBranch:   nodeState.WorkBranch,
			ErrorMessage: nodeState.ErrorMessage,
			ReworkCount:  clampEpochToInt(nodeState.CurrentEpoch) - 1,
		})
	}
	return obs, nil
}

func nibDecisionObservation(saved *nibclient.Decision, req nibclient.CreateDecisionRequest) mcpserver.DecisionObservation {
	var decision nibclient.Decision
	if saved != nil {
		decision = *saved
	} else {
		decision = nibclient.Decision{
			ID:         req.ID,
			OwnerRef:   req.OwnerRef,
			TaskID:     req.TaskID,
			Generation: req.Generation,
			Status:     string(run.DecisionStatusPending),
			Prompt:     req.Prompt,
			Metadata:   req.Metadata,
		}
	}
	card := decisionCardFromNib(decision)
	cardID := strings.TrimSpace(card.CardID)
	if cardID == "" {
		cardID = strings.TrimSpace(req.ID)
	}
	status := strings.TrimSpace(string(card.Status))
	if status == "" {
		status = string(run.DecisionStatusPending)
	}
	nodeAddr := strings.TrimSpace(card.NodeAddr)
	if nodeAddr == "" {
		nodeAddr = strings.TrimSpace(req.OwnerRef.SubID)
	}
	return mcpserver.DecisionObservation{
		CardID:    cardID,
		NodeAddr:  nodeAddr,
		Kind:      string(card.Kind),
		Category:  string(card.Category),
		Tags:      slices.Clone(card.Tags),
		HasWidget: card.HasWidget || card.WidgetBlobKey != "" || card.WidgetHTML != "",
		Status:    status,
	}
}

func summarizeNibDecisionMetadata(raw json.RawMessage) nibWorkerDecisionMetadata {
	var meta nibWorkerDecisionMetadata
	if len(bytes.TrimSpace(raw)) == 0 {
		return meta
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nibWorkerDecisionMetadata{}
	}
	return meta
}

func buildWorkerDecisionCreateRequest(event task.TaskEvent, payload nibWorkerOutcomePayload) (nibclient.CreateDecisionRequest, bool) {
	taskID := strings.TrimSpace(event.TaskID)
	if taskID == "" {
		taskID = strings.TrimSpace(payload.TaskID)
	}
	generation := event.Generation
	if generation == 0 {
		generation = payload.Generation
	}
	attempt := event.Attempt
	if attempt == 0 {
		attempt = payload.Attempt
	}
	runID := strings.TrimSpace(event.RunID)
	nodeAddr := strings.TrimSpace(event.NodeAddr)
	if taskID == "" || runID == "" || nodeAddr == "" {
		return nibclient.CreateDecisionRequest{}, false
	}

	meta := nibWorkerDecisionMetadata{
		Epoch: event.Epoch,
	}
	question := ""

	switch {
	case payload.ArbitrationDecision != nil:
		question = populateNibArbitrationMetadata(&meta, payload)
	case payload.DecisionRequest != nil:
		req := payload.DecisionRequest
		meta.Kind = run.DecisionKindRequestDecision
		question = strings.TrimSpace(req.Question)
		meta.Options = slices.Clone(req.Options)
		meta.Recommended = strings.TrimSpace(req.Recommended)
		meta.RecommendedReason = strings.TrimSpace(req.RecommendedReason)
		meta.OptionHints = maps.Clone(req.OptionHints)
		meta.Context = strings.TrimSpace(req.Context)
		meta.Category = req.Category
		meta.Tags = slices.Clone(req.Tags)
		meta.RequestedWritablePaths = slices.Clone(req.RequestedWritablePaths)
		meta.Questions = slices.Clone(req.Questions)
		if req.WidgetHTML != "" {
			meta.WidgetHTML = req.WidgetHTML
			meta.HasWidget = true
		}
		meta.PauseReason = strings.TrimSpace(payload.PauseReason)
	default:
		meta.Kind = run.DecisionKindPauseForHuman
		meta.PauseReason = strings.TrimSpace(payload.PauseReason)
		if meta.PauseReason == "" {
			meta.PauseReason = strings.TrimSpace(payload.FailureReason)
		}
		if meta.PauseReason == "" {
			meta.PauseReason = "paused for human input"
		}
		question = meta.PauseReason
	}

	rawMeta, err := json.Marshal(meta)
	if err != nil {
		return nibclient.CreateDecisionRequest{}, false
	}

	return nibclient.CreateDecisionRequest{
		ID: deterministicWorkerDecisionID(taskID, generation, attempt),
		OwnerRef: model.OwnerRef{
			Namespace:     nibDecisionOwnerNamespace,
			Kind:          nibDecisionOwnerKind,
			ID:            runID,
			SubID:         nodeAddr,
			CorrelationID: fmt.Sprintf("worker-epoch:%d", event.Epoch),
		},
		TaskID:     taskID,
		Generation: generation,
		Prompt:     question,
		Metadata:   rawMeta,
	}, true
}

func populateNibArbitrationMetadata(meta *nibWorkerDecisionMetadata, payload nibWorkerOutcomePayload) string {
	arb := payload.ArbitrationDecision
	meta.Kind = run.DecisionKindArbitration
	meta.Category = session.DecisionCategoryReleaseGate
	meta.Tags = []string{"qc", "duo-review"}
	meta.PauseReason = strings.TrimSpace(payload.PauseReason)
	if meta.PauseReason == "" {
		meta.PauseReason = "duo_review arbitration requires a human decision"
	}
	ctxObj := &run.ArbitrationDecisionContext{
		TriggerRound:      arb.TriggerRound,
		RouteReason:       arb.RouteReason,
		SplitReason:       arb.SplitReason,
		FailedCriteria:    slices.Clone(arb.FailedCriteria),
		QCSummary:         arb.QCSummary,
		Expert1:           cloneSessionArbitratorOpinion(arb.Expert1),
		Expert2:           cloneSessionArbitratorOpinion(arb.Expert2),
		IsOverrideConfirm: arb.IsOverrideConfirm,
		IsBudgetExhausted: arb.IsBudgetExhausted,
		ArbitrationsUsed:  arb.ArbitrationsUsed,
		MaxArbitrations:   arb.MaxArbitrations,
		ResultJSON:        append([]byte(nil), arb.ResultJSON...),
		CheckpointSeq:     arb.CheckpointSeq,
		FinalSHA:          arb.FinalSHA,
		HasArtifacts:      arb.HasArtifacts,
		ArtifactsSHA256:   arb.ArtifactsSHA256,
	}
	meta.Arbitration = ctxObj
	meta.Context = formatNibArbitrationContext(ctxObj)

	switch {
	case arb.IsBudgetExhausted:
		meta.Options = []string{
			string(runner.ArbitrationDirectiveApproveE2),
			string(runner.ArbitrationDirectiveClarifyAndRework),
			string(runner.ArbitrationDirectiveFail),
		}
		return fmt.Sprintf(
			"Duo-review arbitration budget exhausted (%d/%d). Approve the current work, provide a directive and rework, or fail the node?",
			arb.ArbitrationsUsed, arb.MaxArbitrations,
		)
	case arb.IsOverrideConfirm:
		meta.Options = []string{
			string(runner.ArbitrationDirectiveApproveE2),
			string(runner.ArbitrationDirectiveClarifyAndRework),
		}
		meta.Recommended = string(runner.ArbitrationDirectiveApproveE2)
		return "Duo-review experts agree that QC was wrong. Approve e2 as-is, or clarify and rework?"
	default:
		meta.Options = []string{
			string(runner.ArbitrationDirectiveApproveE2),
			string(runner.ArbitrationDirectiveAdoptExpert1),
			string(runner.ArbitrationDirectiveAdoptExpert2),
			string(runner.ArbitrationDirectiveClarifyAndRework),
		}
		return "Duo-review experts disagree. Approve e2, adopt one expert remediation plan, or clarify and rework?"
	}
}

func cloneSessionArbitratorOpinion(in *internalsession.ArbitratorOpinion) *internalsession.ArbitratorOpinion {
	if in == nil {
		return nil
	}
	cp := *in
	cp.FailedCriteria = slices.Clone(in.FailedCriteria)
	return &cp
}

func formatNibArbitrationContext(arb *run.ArbitrationDecisionContext) string {
	if arb == nil {
		return ""
	}
	parts := []string{fmt.Sprintf("duo_review round %d", arb.TriggerRound)}
	if arb.IsBudgetExhausted {
		parts = append(parts, fmt.Sprintf("arbitration budget exhausted (%d/%d)", arb.ArbitrationsUsed, arb.MaxArbitrations))
	} else if arb.ArbitrationsUsed > 0 || arb.MaxArbitrations > 0 {
		parts = append(parts, fmt.Sprintf("arbitrations used %d/%d", arb.ArbitrationsUsed, arb.MaxArbitrations))
	}
	if route := strings.TrimSpace(arb.RouteReason); route != "" {
		parts = append(parts, "route="+route)
	}
	if split := strings.TrimSpace(arb.SplitReason); split != "" {
		parts = append(parts, "split="+split)
	}
	if len(arb.FailedCriteria) > 0 {
		parts = append(parts, "failed_criteria="+strings.Join(arb.FailedCriteria, ", "))
	}
	if summary := strings.TrimSpace(arb.QCSummary); summary != "" {
		parts = append(parts, "QC: "+summary)
	}
	return strings.Join(parts, " · ")
}

func applyNibDecisionMetadata(card *run.DecisionCard, raw json.RawMessage) {
	if card == nil || len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	var meta nibWorkerDecisionMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		return
	}
	if meta.Kind != "" {
		card.Kind = meta.Kind
	}
	if meta.Epoch > 0 && card.Epoch == 0 {
		card.Epoch = meta.Epoch
	}
	if len(meta.Options) > 0 {
		card.Options = slices.Clone(meta.Options)
	}
	if meta.Recommended != "" {
		card.Recommended = meta.Recommended
	}
	if meta.RecommendedReason != "" {
		card.RecommendedReason = meta.RecommendedReason
	}
	if len(meta.OptionHints) > 0 {
		card.OptionHints = maps.Clone(meta.OptionHints)
	}
	if meta.Context != "" {
		card.Context = meta.Context
	}
	if meta.Category != "" {
		card.Category = meta.Category
	}
	if len(meta.Tags) > 0 {
		card.Tags = slices.Clone(meta.Tags)
	}
	if meta.PauseReason != "" {
		card.PauseReason = meta.PauseReason
	}
	if len(meta.Questions) > 0 {
		card.Questions = slices.Clone(meta.Questions)
	}
	if len(meta.RequestedWritablePaths) > 0 {
		card.RequestedWritablePaths = slices.Clone(meta.RequestedWritablePaths)
	}
	if meta.Arbitration != nil {
		card.Arbitration = meta.Arbitration
	}
	if meta.WidgetBlobKey != "" {
		card.WidgetBlobKey = meta.WidgetBlobKey
	}
	if meta.WidgetSHA256 != "" {
		card.WidgetSHA256 = meta.WidgetSHA256
	}
	if meta.WidgetHTML != "" {
		card.WidgetHTML = meta.WidgetHTML
	}
	if meta.HasWidget || card.WidgetBlobKey != "" || card.WidgetHTML != "" {
		card.HasWidget = true
	}
}

func buildNibArbitrationDirective(card run.DecisionCard, req RespondDecisionRequest) (*runner.ArbitrationResumeDirective, error) {
	if card.Kind != run.DecisionKindArbitration {
		return nil, nil
	}
	selected := strings.TrimSpace(req.SelectedOption)
	answer := strings.TrimSpace(req.AnswerText)
	if len(card.Options) > 0 && !slices.Contains(card.Options, selected) {
		return nil, fmt.Errorf("invalid arbitration option %q", selected)
	}
	arb := card.Arbitration
	if arb == nil {
		return nil, nil
	}
	directive := &runner.ArbitrationResumeDirective{
		Action:        runner.ArbitrationDirectiveAction(selected),
		HumanFeedback: answer,
		TriggerRound:  arb.TriggerRound,
	}
	switch directive.Action {
	case runner.ArbitrationDirectiveApproveE2:
		directive.ResultJSON = append([]byte(nil), arb.ResultJSON...)
		directive.CheckpointSeq = arb.CheckpointSeq
		directive.FinalSHA = arb.FinalSHA
		directive.HasArtifacts = arb.HasArtifacts
		directive.ArtifactsSHA256 = arb.ArtifactsSHA256
		if err := directive.ValidateApproveE2Fingerprint(); err != nil {
			return nil, fmt.Errorf("arbitration card %q cannot approve e2: %w", card.CardID, err)
		}
	case runner.ArbitrationDirectiveAdoptExpert1:
		if arb.Expert1 == nil {
			return nil, fmt.Errorf("arbitration card %q is missing expert1 opinion", card.CardID)
		}
		directive.SelectedExpertRole = "expert1"
		directive.SelectedPlan = arb.Expert1.RemediationPlan
	case runner.ArbitrationDirectiveAdoptExpert2:
		if arb.Expert2 == nil {
			return nil, fmt.Errorf("arbitration card %q is missing expert2 opinion", card.CardID)
		}
		directive.SelectedExpertRole = "expert2"
		directive.SelectedPlan = arb.Expert2.RemediationPlan
	case runner.ArbitrationDirectiveClarifyAndRework:
		if answer == "" {
			return nil, errors.New("clarify_and_rework requires non-empty answer_text")
		}
	case runner.ArbitrationDirectiveFail:
	default:
		return nil, fmt.Errorf("invalid arbitration option %q", selected)
	}
	return directive, nil
}

func (p *nibProxy) resumeTaskAfterDecision(ctx context.Context, taskID string, generation uint64, decisionID string) (bool, model.TaskStatus) {
	if p == nil || p.client == nil || strings.TrimSpace(taskID) == "" || strings.TrimSpace(decisionID) == "" {
		return false, ""
	}
	resumer, ok := p.client.(nibTaskResumer)
	if !ok {
		return false, ""
	}
	var nextVersion uint64 = 1
	if taskResp, apiErr := p.getTask(ctx, taskID, generation); apiErr == nil && taskResp != nil && taskResp.Found {
		nextVersion = taskResp.ControlVersion + 1
	}
	resp, err := resumer.ResumeTask(ctx, task.ResumeTaskReq{
		TaskID:         taskID,
		Generation:     generation,
		ControlVersion: nextVersion,
		DecisionID:     decisionID,
	})
	if err != nil || resp == nil || !resp.Accepted {
		return false, ""
	}
	return true, resp.Status
}
