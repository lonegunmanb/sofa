package run

import (
	"strings"
	"time"
)

const decisionSupersededNodeLeftWaitingHuman = "superseded: node left WAITING_HUMAN"

// invalidatePendingTrapCardsForNodeLocked marks RunActor-owned PENDING trap cards for nodeAddr
// as INVALIDATED so ghost cards disappear once the owning host leaves WAITING_HUMAN.
func invalidatePendingTrapCardsForNodeLocked(st *persistedRunState, nodeAddr, reason string, now time.Time) bool {
	if st == nil || nodeAddr == "" {
		return false
	}
	changed := false
	for i := range st.TrapDecisions {
		if invalidatePendingDecisionCard(st, &st.TrapDecisions[i], nodeAddr, reason, now) {
			changed = true
		}
	}
	for i := range st.NibTrapDecisions {
		if invalidatePendingDecisionCard(st, &st.NibTrapDecisions[i], nodeAddr, reason, now) {
			changed = true
		}
	}
	return changed
}

func findNodeRecord(st *persistedRunState, nodeAddr string) *nodeStateRecord {
	if st == nil || nodeAddr == "" {
		return nil
	}
	if rec := st.Nodes[nodeAddr]; rec != nil {
		return rec
	}
	for _, key := range sortedMapKeys(st.Nodes) {
		rec := st.Nodes[key]
		if rec != nil && (rec.Address == nodeAddr || rec.CanonicalAddress == nodeAddr) {
			return rec
		}
	}
	return nil
}

func trapCardBelongsToNode(st *persistedRunState, cardNodeAddr, nodeAddr string) bool {
	if strings.TrimSpace(cardNodeAddr) == strings.TrimSpace(nodeAddr) {
		return true
	}
	rec := findNodeRecord(st, cardNodeAddr)
	if rec == nil {
		return false
	}
	return strings.TrimSpace(rec.CanonicalAddress) == strings.TrimSpace(nodeAddr) ||
		strings.TrimSpace(rec.Address) == strings.TrimSpace(nodeAddr)
}

func invalidatePendingDecisionCard(st *persistedRunState, card *DecisionCard, nodeAddr, reason string, now time.Time) bool {
	if card == nil || card.Status != DecisionStatusPending ||
		!trapCardBelongsToNode(st, card.NodeAddr, nodeAddr) {
		return false
	}
	card.Status = DecisionStatusInvalidated
	card.InvalidatedReason = reason
	if !now.IsZero() {
		card.UpdatedAt = now
	}
	return true
}

// convergeNodeLeftWaitingHumanLocked invalidates stale pending cards and clears the node's
// pending-decision bookkeeping after it stops waiting for a human. keepAnswered preserves an
// already-answered PendingDecisionID so the resume path can still consume it (issue #162).
func convergeNodeLeftWaitingHumanLocked(st *persistedRunState, rec *nodeStateRecord, now time.Time, keepAnswered bool) {
	if st == nil || rec == nil {
		return
	}
	invalidatePendingTrapCardsForNodeLocked(st, rec.CanonicalAddress, decisionSupersededNodeLeftWaitingHuman, now)
	if keepAnswered && rec.DecisionAnswered {
		return
	}
	rec.PendingDecisionID = ""
	rec.DecisionAnswered = false
}

// trapStepWaiting reports whether rec has an after-chain trap step parked in WAITING_HUMAN for
// card. A worker node completes before its after chain runs, so trap cards legitimately stay
// live while the node itself is SUCCEEDED. `trap "human"` steps bind by TrapCardID, while
// closed-PR trap cards carry the step address in TrapName instead.
func trapStepWaiting(rec *nodeStateRecord, card DecisionCard) bool {
	if rec == nil || trapCardEpochSuperseded(rec, card) {
		return false
	}
	cardID := strings.TrimSpace(card.CardID)
	trapName := strings.TrimSpace(card.TrapName)
	for _, step := range rec.AfterSteps {
		if step.Status != StatusWaitingHuman {
			continue
		}
		if cardID != "" && strings.TrimSpace(step.TrapCardID) == cardID {
			return true
		}
		if trapName != "" && strings.TrimSpace(step.Address) == trapName {
			return true
		}
	}
	return false
}

// trapCardEpochSuperseded fences a card raised for an older host epoch so it can never bind to
// a later rerun's after-chain step with the same address.
func trapCardEpochSuperseded(rec *nodeStateRecord, card DecisionCard) bool {
	if rec == nil || card.Epoch == 0 {
		return false
	}
	return card.Epoch != trapExecutionEpoch(rec)
}

func isTrapDecisionKind(kind DecisionCardKind) bool {
	return kind == DecisionKindTrapHuman || kind == DecisionKindTrapPRClosed
}

// decisionCardIsStale reports whether a PENDING card can no longer be answered by the owning
// node. Trap host cards stay valid on a WAITING_HUMAN host or while their after-chain trap step
// is waiting; worker cards must also match the node's currently recorded PendingDecisionID when
// one is present.
func decisionCardIsStale(card DecisionCard, rec *nodeStateRecord) bool {
	if rec == nil || card.Status != DecisionStatusPending {
		return false
	}
	if isTrapDecisionKind(card.Kind) {
		if trapStepWaiting(rec, card) {
			return false
		}
		if card.Kind == DecisionKindTrapHuman && rec.Status == StatusWaitingHuman &&
			!isTrapPRClosedCard(card) {
			return trapCardEpochSuperseded(rec, card)
		}
		return true
	}
	if rec.Status != StatusWaitingHuman {
		return true
	}
	pendingID := strings.TrimSpace(rec.PendingDecisionID)
	return pendingID != "" && pendingID != strings.TrimSpace(card.CardID)
}

func isTrapPRClosedCard(card DecisionCard) bool {
	return card.Kind == DecisionKindTrapPRClosed ||
		strings.EqualFold(strings.TrimSpace(card.TrapType), "github_pr")
}

// pendingTrapCardAnswerable reports whether a RunActor-owned pending trap card still belongs to
// the host's current epoch and a parked WAITING_HUMAN after step.
func pendingTrapCardAnswerable(rec *nodeStateRecord, card *DecisionCard) bool {
	if rec == nil || card == nil || card.Status != DecisionStatusPending {
		return false
	}
	if trapCardEpochSuperseded(rec, *card) {
		return false
	}
	if card.Kind == DecisionKindTrapPRClosed {
		_, err := findPRClosedTrapStep(rec, card)
		return err == nil
	}
	if card.Kind != DecisionKindTrapHuman {
		return false
	}
	cardID := strings.TrimSpace(card.CardID)
	for i := range rec.AfterSteps {
		step := &rec.AfterSteps[i]
		if step.Status == StatusWaitingHuman && strings.TrimSpace(step.TrapCardID) == cardID {
			return true
		}
	}
	return rec.Status == StatusWaitingHuman && !isTrapPRClosedCard(*card)
}

// normalizeDecisionCardsForNode aligns a node's persisted cards with run-state ownership. Stale
// PENDING cards are dropped for PENDING-only listings and projected as INVALIDATED for history
// listings so callers never observe a ghost PENDING card.
func normalizeDecisionCardsForNode(cards []DecisionCard, rec *nodeStateRecord, onlyPending bool) []DecisionCard {
	out := make([]DecisionCard, 0, len(cards))
	for _, card := range cards {
		if decisionCardIsStale(card, rec) {
			if onlyPending {
				continue
			}
			card.Status = DecisionStatusInvalidated
			card.InvalidatedReason = decisionSupersededNodeLeftWaitingHuman
			if card.UpdatedAt.IsZero() {
				card.UpdatedAt = card.CreatedAt
			}
		}
		if onlyPending && card.Status != DecisionStatusPending {
			continue
		}
		out = append(out, card)
	}
	return out
}
