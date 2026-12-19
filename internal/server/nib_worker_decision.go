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
	"slices"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/run"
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
	Kind              run.DecisionCardKind            `json:"kind,omitempty"`
	Epoch             uint64                          `json:"epoch,omitempty"`
	Options           []string                        `json:"options,omitempty"`
	Recommended       string                          `json:"recommended,omitempty"`
	RecommendedReason string                          `json:"recommended_reason,omitempty"`
	OptionHints       map[string]string               `json:"option_hints,omitempty"`
	Context           string                          `json:"context,omitempty"`
	Category          session.DecisionCategory        `json:"category,omitempty"`
	Tags              []string                        `json:"tags,omitempty"`
	PauseReason       string                          `json:"pause_reason,omitempty"`
	Questions         []session.DecisionQuestion      `json:"questions,omitempty"`
	Arbitration       *run.ArbitrationDecisionContext `json:"arbitration,omitempty"`
	WidgetHTML        string                          `json:"widget_html,omitempty"`
	WidgetBlobKey     string                          `json:"widget_blob_key,omitempty"`
	WidgetSHA256      string                          `json:"widget_sha256,omitempty"`
	HasWidget         bool                            `json:"has_widget,omitempty"`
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
	_, apiErr := proxy.createDecision(ctx, req)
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
		s.publishNibDecisionRequested(ctx, event, req)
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
	if _, err := s.cfg.BlobStore.Put(ctx, key, strings.NewReader(meta.WidgetHTML), digest); err != nil {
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

func (s *Server) publishNibDecisionRequested(ctx context.Context, event task.TaskEvent, req nibclient.CreateDecisionRequest) {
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
		DeepLink:     fmt.Sprintf("/decisions/%s?run=%s&node=%s", cardID, runID, nodeAddr),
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
	s.observeForEvents(ctx, run.DefaultRunEventsTopic, payload)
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

func cloneSessionArbitratorOpinion(in *session.ArbitratorOpinion) *session.ArbitratorOpinion {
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
