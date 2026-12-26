package run

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	nibTrapDecisionNamespace  = "sofa"
	nibTrapDecisionOwnerKind  = "sofa.node"
	nibTrapCorrelationPrefix  = "trap-human:"
	nibDecisionStatusAnswered = "answered"
)

// NibDecisionClient is the narrow Decision Center surface used by taskless human traps. A
// *client.Client satisfies it directly.
type NibDecisionClient interface {
	CreateDecision(ctx context.Context, req client.CreateDecisionRequest) (*client.Decision, error)
	ListDecisions(ctx context.Context, filters ...client.DecisionFilter) (*client.ListDecisionsResponse, error)
}

// nibDecisionCreateAction is a taskless Decision Center record to create after the actor lock is
// released. It carries no TaskID or slot lease by construction.
type nibDecisionCreateAction struct {
	owner model.OwnerRef
	req   *RaiseTrapDecisionReq
}

// nibTrapDecisionOwner binds a taskless Decision Center record to one parked human trap step.
func nibTrapDecisionOwner(runID, hostCanon string, stepIndex int, epoch uint64) model.OwnerRef {
	return model.OwnerRef{
		Namespace:     nibTrapDecisionNamespace,
		Kind:          nibTrapDecisionOwnerKind,
		ID:            runID,
		SubID:         hostCanon,
		CorrelationID: fmt.Sprintf("%s%d:%d", nibTrapCorrelationPrefix, stepIndex, epoch),
	}
}

// nibTrapDecisionID builds the globally unique Decision Center id of one run's parked human
// trap. The Decision Center store is shared across runs, so the id MUST include the run id;
// otherwise two runs with the same node address would collide in the global decision store.
func nibTrapDecisionID(runID, hostCanon string, stepIndex int, epoch uint64) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(runID) + "\x00" + strings.TrimSpace(hostCanon)))
	return "trap-human-" + hex.EncodeToString(sum[:16]) + "-" +
		strconv.Itoa(stepIndex) + "-" + strconv.FormatUint(epoch, 10)
}

// nibTrapDecisionIDForAttempt keeps the first card id stable while giving every rotated card
// issued after an invalid answer a globally unique id.
func nibTrapDecisionIDForAttempt(runID, hostCanon string, stepIndex int, epoch uint64, attempt int) string {
	base := nibTrapDecisionID(runID, hostCanon, stepIndex, epoch)
	if attempt <= 0 {
		return base
	}
	return base + "-r" + strconv.Itoa(attempt)
}

func isNibHumanTrapDecision(d client.Decision) bool {
	owner := d.OwnerRef
	return strings.TrimSpace(d.TaskID) == "" &&
		owner.Namespace == nibTrapDecisionNamespace &&
		owner.Kind == nibTrapDecisionOwnerKind &&
		strings.HasPrefix(owner.CorrelationID, nibTrapCorrelationPrefix)
}

func (a *RunActor) ensureNibTrapDecision(ctx context.Context, act nibDecisionCreateAction) {
	if a.opts.DecisionClient == nil || act.req == nil || strings.TrimSpace(act.req.CardID) == "" {
		return
	}
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	defer cancel()
	_, err := a.opts.DecisionClient.CreateDecision(stepCtx, client.CreateDecisionRequest{
		ID:       act.req.CardID,
		OwnerRef: act.owner,
		Prompt:   act.req.Prompt,
	})
	if err == nil || isNibDecisionConflict(err) {
		return
	}
	slog.Warn("run: create nib trap decision failed",
		"run_id", act.owner.ID,
		"node", act.owner.SubID,
		"decision_id", act.req.CardID,
		"error", err)
}

func isNibDecisionConflict(err error) bool {
	var apiErr *client.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict
}

func (a *RunActor) listNibDecisions(ctx context.Context, runID string) (*client.ListDecisionsResponse, error) {
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	defer cancel()
	return a.opts.DecisionClient.ListDecisions(stepCtx, client.DecisionFilter{
		OwnerNamespace: nibTrapDecisionNamespace,
		OwnerKind:      nibTrapDecisionOwnerKind,
		OwnerID:        runID,
	})
}

func (a *RunActor) listNibHumanTrapDecisionCards(
	ctx context.Context,
	runID string,
	metadata []DecisionCard,
) ([]DecisionCard, error) {
	if a.opts.DecisionClient == nil {
		return nil, nil
	}
	resp, err := a.listNibDecisions(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("run: list nib trap decisions: %w", err)
	}
	if resp == nil {
		return nil, nil
	}
	metaByID := make(map[string]DecisionCard, len(metadata))
	for _, card := range metadata {
		metaByID[card.CardID] = card
	}
	cards := make([]DecisionCard, 0, len(resp.Decisions))
	for _, decision := range resp.Decisions {
		if !isNibHumanTrapDecision(decision) {
			continue
		}
		var meta *DecisionCard
		if card, ok := metaByID[decision.ID]; ok {
			meta = &card
		}
		cards = append(cards, nibDecisionToCard(runID, decision, meta))
	}
	return cards, nil
}

// buildNibTrapMetadataCard snapshots the evaluated trap card fields the Decision Center does not
// persist (options, labels, required-feedback flags, trap identity and review context).
func buildNibTrapMetadataCard(
	st *persistedRunState,
	canon string,
	rec *nodeStateRecord,
	req *RaiseTrapDecisionReq,
	now time.Time,
) DecisionCard {
	options := slices.Clone(req.TrapOptions)
	optionIDs := make([]string, 0, len(options))
	for _, option := range options {
		optionIDs = append(optionIDs, option.ID)
	}
	artifactIDs := slices.Clone(req.ArtifactIDs)
	if len(artifactIDs) == 0 {
		for _, art := range req.Artifacts {
			artifactIDs = append(artifactIDs, art.ID)
		}
	}
	return DecisionCard{
		CardID:      req.CardID,
		RunID:       st.RunID,
		NodeAddr:    canon,
		Epoch:       trapExecutionEpoch(rec),
		Kind:        DecisionKindTrapHuman,
		Status:      DecisionStatusPending,
		Question:    req.Prompt,
		Context:     req.Context,
		Options:     optionIDs,
		TrapOptions: options,
		TrapType:    req.TrapType,
		TrapName:    req.TrapName,
		CommitSHA:   req.CommitSHA,
		Artifacts:   slices.Clone(req.Artifacts),
		ArtifactIDs: artifactIDs,
		Category:    session.DecisionCategoryReleaseGate,
		Snapshot: &DecisionContextSnapshot{
			NodeKind:   rec.Kind,
			WorkBranch: rec.WorkBranch,
			CommitSHA:  req.CommitSHA,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
}

func upsertNibTrapCardMetadata(st *persistedRunState, card DecisionCard) {
	for i := range st.NibTrapDecisions {
		if st.NibTrapDecisions[i].CardID == card.CardID {
			st.NibTrapDecisions[i] = card
			return
		}
	}
	st.NibTrapDecisions = append(st.NibTrapDecisions, card)
}

func cloneNibTrapCard(in DecisionCard) DecisionCard {
	out := in
	out.Options = slices.Clone(in.Options)
	out.TrapOptions = slices.Clone(in.TrapOptions)
	out.ArtifactIDs = slices.Clone(in.ArtifactIDs)
	out.Artifacts = slices.Clone(in.Artifacts)
	if in.Snapshot != nil {
		snapshot := *in.Snapshot
		out.Snapshot = &snapshot
	}
	return out
}

func nibDecisionToCard(runID string, decision client.Decision, meta *DecisionCard) DecisionCard {
	var card DecisionCard
	if meta != nil {
		card = cloneNibTrapCard(*meta)
	} else {
		card = DecisionCard{
			CardID:    decision.ID,
			RunID:     runID,
			NodeAddr:  decision.OwnerRef.SubID,
			Kind:      DecisionKindTrapHuman,
			Question:  decision.Prompt,
			Epoch:     nibDecisionEpoch(decision.OwnerRef.CorrelationID),
			CreatedAt: decision.CreatedAt,
			UpdatedAt: decision.CreatedAt,
		}
	}
	card.CardID = decision.ID
	if card.RunID == "" {
		card.RunID = runID
	}
	if card.NodeAddr == "" {
		card.NodeAddr = decision.OwnerRef.SubID
	}
	if decision.Prompt != "" {
		card.Question = decision.Prompt
	}
	if card.Epoch == 0 {
		card.Epoch = nibDecisionEpoch(decision.OwnerRef.CorrelationID)
	}
	if strings.EqualFold(strings.TrimSpace(decision.Status), nibDecisionStatusAnswered) {
		selected, feedback, _ := decodeNibDecisionAnswer(decision.Answer)
		card.Status = DecisionStatusAnswered
		card.SelectedOption = selected
		card.AnswerText = feedback
		card.ResultJSON = decision.Answer
		card.AnsweredAt = &decision.AnsweredAt
		card.UpdatedAt = decision.AnsweredAt
		return card
	}
	// The Decision Center has no update API, so a RunActor-invalidated metadata card must win
	// over the immutable PENDING record there; otherwise ghost cards resurrect on projection.
	if card.Status == "" {
		card.Status = DecisionStatusPending
	}
	return card
}

func nibDecisionEpoch(correlationID string) uint64 {
	rest := strings.TrimPrefix(correlationID, nibTrapCorrelationPrefix)
	parts := strings.Split(rest, ":")
	if len(parts) != 2 {
		return 0
	}
	epoch, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return 0
	}
	return epoch
}

type nibTrapAnswerPayload struct {
	SelectedOption string `json:"selected_option"`
	AnswerText     string `json:"answer_text"`
	Outcome        string `json:"outcome"`
	Feedback       string `json:"feedback"`
}

func decodeNibDecisionAnswer(raw json.RawMessage) (selected, feedback, outcome string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", "", ""
	}
	var plain string
	if err := json.Unmarshal(trimmed, &plain); err == nil {
		plain = strings.TrimSpace(plain)
		return plain, "", plain
	}
	var payload nibTrapAnswerPayload
	if err := json.Unmarshal(trimmed, &payload); err == nil {
		selected = strings.TrimSpace(payload.SelectedOption)
		feedback = strings.TrimSpace(payload.AnswerText)
		if feedback == "" {
			feedback = strings.TrimSpace(payload.Feedback)
		}
		outcome = strings.TrimSpace(payload.Outcome)
		if outcome == "" {
			outcome = selected
		}
		if selected != "" || feedback != "" || outcome != "" {
			return selected, feedback, outcome
		}
	}
	plain = strings.TrimSpace(string(trimmed))
	return plain, "", plain
}

// reconcileNibHumanTrapAnswers polls the Decision Center for answered human traps and folds them
// into the run state before the normal Reconcile planning pass.
func (a *RunActor) reconcileNibHumanTrapAnswers(ctx context.Context) {
	if a.opts.DecisionClient == nil {
		return
	}
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	a.mu.Unlock()
	if err != nil || !exists || st.ManualPaused || !runCanAdvanceHumanTrap(st.Status) || !hasWaitingNibHumanTrap(&st) {
		return
	}
	resp, err := a.listNibDecisions(ctx, st.RunID)
	if err != nil {
		slog.Warn("run: list nib trap decisions failed", "run_id", st.RunID, "error", err)
		return
	}
	if resp == nil {
		return
	}
	for _, decision := range resp.Decisions {
		if !isNibHumanTrapDecision(decision) ||
			!strings.EqualFold(strings.TrimSpace(decision.Status), nibDecisionStatusAnswered) {
			continue
		}
		a.applyNibHumanTrapDecision(ctx, st.RunID, decision)
	}
}

func runCanAdvanceHumanTrap(status RunStatus) bool {
	return !isTerminalRunStatus(status) && status != RunStatusPaused && status != RunStatusDeleting
}

func hasWaitingNibHumanTrap(st *persistedRunState) bool {
	for _, rec := range st.Nodes {
		if rec == nil {
			continue
		}
		for _, step := range rec.AfterSteps {
			if step.Status == StatusWaitingHuman && strings.TrimSpace(step.TrapCardID) != "" {
				return true
			}
		}
	}
	return false
}

func findNibTrapHost(st *persistedRunState, decision client.Decision) (string, *nodeStateRecord) {
	if canon := strings.TrimSpace(decision.OwnerRef.SubID); canon != "" {
		if rec := st.Nodes[canon]; rec != nil {
			return canon, rec
		}
	}
	for _, canon := range sortedMapKeys(st.Nodes) {
		rec := st.Nodes[canon]
		if rec == nil {
			continue
		}
		for _, step := range rec.AfterSteps {
			if step.TrapCardID == decision.ID {
				return canon, rec
			}
		}
	}
	return "", nil
}

func findWaitingTrapStepIndex(rec *nodeStateRecord, cardID string) int {
	for i, step := range rec.AfterSteps {
		if step.TrapCardID == cardID && step.Status == StatusWaitingHuman {
			return i
		}
	}
	return -1
}

func (a *RunActor) applyNibHumanTrapDecision(ctx context.Context, runID string, decision client.Decision) {
	a.mu.Lock()
	st, exists, err := a.loadStateLocked(ctx)
	a.mu.Unlock()
	if err != nil || !exists {
		return
	}
	loaded, err := a.ensureArchiveLoaded(ctx, st)
	if err != nil {
		slog.Warn("run: load plan archive for nib trap failed", "run_id", runID, "error", err)
		return
	}

	a.mu.Lock()
	cur, exists, err := a.loadStateLocked(ctx)
	if err != nil || !exists || cur.ManualPaused || !runCanAdvanceHumanTrap(cur.Status) {
		a.mu.Unlock()
		return
	}
	canon, rec := findNibTrapHost(&cur, decision)
	stepIndex := -1
	if rec != nil {
		stepIndex = findWaitingTrapStepIndex(rec, decision.ID)
	}
	if rec == nil || stepIndex < 0 {
		a.mu.Unlock()
		return
	}
	selected, feedback, outcome := decodeNibDecisionAnswer(decision.Answer)
	notice := &NodeEventNotification{
		RunID:    cur.RunID,
		NodeAddr: canon,
		Epoch:    trapExecutionEpoch(rec),
		TrapAnswer: &TrapAnswer{
			CardID:         decision.ID,
			SelectedOption: selected,
			AnswerText:     feedback,
			Outcome:        outcome,
			Epoch:          trapExecutionEpoch(rec),
			AnsweredAt:     decision.AnsweredAt,
		},
	}
	act, err := applyTrapAnswerLocked(&cur, loaded, rec, notice, a.opts.NodeController == nil)
	if err != nil {
		if errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrInvalidDecision) {
			createAct, rotated, rotateErr := a.rotateNibTrapCardLocked(ctx, &cur, loaded, canon, rec, stepIndex, decision.ID)
			if rotateErr != nil || !rotated {
				a.mu.Unlock()
				slog.Warn("run: rotate invalid nib trap decision failed", "run_id", runID, "decision_id", decision.ID, "error", rotateErr)
				return
			}
			a.mu.Unlock()
			slog.Warn("run: invalid nib trap answer; issued fresh taskless card",
				"run_id", runID, "decision_id", decision.ID, "new_decision_id", createAct.req.CardID, "error", err)
			a.ensureNibTrapDecision(ctx, createAct)
			return
		}
		a.mu.Unlock()
		slog.Warn("run: apply nib trap decision failed", "run_id", runID, "decision_id", decision.ID, "error", err)
		return
	}
	if err := a.saveStateLocked(ctx, cur); err != nil {
		a.mu.Unlock()
		slog.Warn("run: persist nib trap decision failed", "run_id", runID, "decision_id", decision.ID, "error", err)
		return
	}
	a.mu.Unlock()
	a.executeTrapAnswerActions(ctx, cur.RunID, canon, act, false)
}

// rotateNibTrapCardLocked durably replaces an unanswerable card with a fresh taskless card id
// after its stored answer failed validation. The Decision Center record is immutable once
// answered, so recovery requires a new id rather than retrying the same already-answered card.
func (a *RunActor) rotateNibTrapCardLocked(
	ctx context.Context,
	st *persistedRunState,
	loaded *plan.LoadedArchive,
	canon string,
	rec *nodeStateRecord,
	stepIndex int,
	oldCardID string,
) (nibDecisionCreateAction, bool, error) {
	if stepIndex < 0 || stepIndex >= len(rec.AfterSteps) {
		return nibDecisionCreateAction{}, false, nil
	}
	step := &rec.AfterSteps[stepIndex]
	if step.TrapCardID != oldCardID || step.Status != StatusWaitingHuman {
		return nibDecisionCreateAction{}, false, nil
	}
	step.TrapCardAttempt++
	newCardID := nibTrapDecisionIDForAttempt(st.RunID, canon, stepIndex, trapExecutionEpoch(rec), step.TrapCardAttempt)
	req, err := a.buildTrapHumanCardRequest(st, loaded, canon, rec, stepIndex)
	if err != nil {
		return nibDecisionCreateAction{}, false, err
	}
	req.CardID = newCardID
	step.TrapCardID = newCardID
	upsertNibTrapCardMetadata(st, buildNibTrapMetadataCard(st, canon, rec, req, a.opts.Clock().UTC()))
	if err := a.saveStateLocked(ctx, *st); err != nil {
		return nibDecisionCreateAction{}, false, err
	}
	return nibDecisionCreateAction{
		owner: nibTrapDecisionOwner(st.RunID, canon, stepIndex, trapExecutionEpoch(rec)),
		req:   req,
	}, true, nil
}
