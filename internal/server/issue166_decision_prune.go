package server

import (
	"context"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/run"
)

const decisionGhostInvalidatedReason = "superseded: node left WAITING_HUMAN"

// decisionCardOwningNode resolves the node summary that owns card, matching either alias or
// canonical address. A missing summary means the projection cannot judge ownership.
func decisionCardOwningNode(st *run.GetRunStateResp, card run.DecisionCard) *run.NodeRunSummary {
	if st == nil {
		return nil
	}
	addr := strings.TrimSpace(card.NodeAddr)
	if addr == "" {
		return nil
	}
	return findNodeSummary(st, addr)
}

// decisionCardIsGhostPending reports whether a persisted PENDING card can no longer be answered:
// its owning node is not WAITING_HUMAN, or the node's current PendingDecisionID names another card.
// Legitimate trap "human" pending cards on WAITING_HUMAN hosts are preserved.
func decisionCardIsGhostPending(st *run.GetRunStateResp, card run.DecisionCard) bool {
	if card.Status != run.DecisionStatusPending {
		return false
	}
	node := decisionCardOwningNode(st, card)
	if node == nil {
		// A projection that carries the current run topology but no node for this card means a
		// cascade rerun removed the child node, so the card can no longer be answered. A
		// projection without node summaries is minimal and keeps the legacy run-status fallback.
		if st != nil && len(st.Nodes) > 0 {
			return true
		}
		// Legacy minimal projections without node summaries: only a terminal run is decisive,
		// while RUNNING/PAUSING remain accepted for backwards compatibility.
		if st == nil {
			return false
		}
		if st.Status == run.RunStatusRunning || st.Status == run.RunStatusPausing {
			return false
		}
		return !runStatusCanOwnPendingDecision(st.Status)
	}
	if isTrapDecisionCardKind(card.Kind) {
		if trapAfterStepWaiting(node, card) {
			return false
		}
		if card.Kind == run.DecisionKindTrapHuman && node.Status == run.StatusWaitingHuman &&
			!isTrapPRClosedCard(card) {
			return false
		}
		return true
	}
	if node.Status != run.StatusWaitingHuman {
		return true
	}
	pendingID := strings.TrimSpace(node.PendingDecisionID)
	return pendingID != "" && pendingID != strings.TrimSpace(card.CardID)
}

func isTrapDecisionCardKind(kind run.DecisionCardKind) bool {
	return kind == run.DecisionKindTrapHuman || kind == run.DecisionKindTrapPRClosed
}

func isTrapPRClosedCard(card run.DecisionCard) bool {
	return card.Kind == run.DecisionKindTrapPRClosed ||
		strings.EqualFold(strings.TrimSpace(card.TrapType), "github_pr")
}

// trapAfterStepWaiting mirrors RunActor's trap ownership rule: a worker host completes before its
// after chain runs, so a trap card stays live while its after step is parked in WAITING_HUMAN.
func trapAfterStepWaiting(node *run.NodeRunSummary, card run.DecisionCard) bool {
	cardID := strings.TrimSpace(card.CardID)
	trapName := strings.TrimSpace(card.TrapName)
	for _, step := range node.AfterSteps {
		if step.Status != run.StatusWaitingHuman {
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

// normalizeDecisionCardForRun projects a stale PENDING card as INVALIDATED while keeping the
// historical card record readable.
func normalizeDecisionCardForRun(st *run.GetRunStateResp, card run.DecisionCard) (run.DecisionCard, bool) {
	return normalizeDecisionCardForRunWithNodeStatus(st, card, "")
}

// decisionCardIsGhostPendingWithNodeStatus refines the run-summary check with the owning
// NodeActor's authoritative status. A RunState node summary can lag the NodeActor (for example a
// WAITING_HUMAN node still projected as RUNNING), so when the run itself is WAITING_HUMAN an
// actively waiting NodeActor keeps its card live. Mismatched PendingDecisionID cards stay ghosts.
func decisionCardIsGhostPendingWithNodeStatus(
	st *run.GetRunStateResp,
	card run.DecisionCard,
	nodeStatus run.NodeStatus,
) bool {
	if !decisionCardIsGhostPending(st, card) {
		return false
	}
	if isTrapDecisionCardKind(card.Kind) {
		// A trap "human" card on a host whose authoritative NodeActor is WAITING_HUMAN stays
		// live even while the RunState node summary still lags in RUNNING. Closed-PR trap cards
		// still require a matching parked after step.
		if card.Kind == run.DecisionKindTrapHuman && !isTrapPRClosedCard(card) &&
			nodeStatus == run.StatusWaitingHuman && st != nil && st.Status == run.RunStatusWaitingHuman {
			return false
		}
		return true
	}
	if nodeStatus != run.StatusWaitingHuman || st == nil || st.Status != run.RunStatusWaitingHuman {
		return true
	}
	node := decisionCardOwningNode(st, card)
	return node == nil || node.Status == run.StatusWaitingHuman
}

func normalizeDecisionCardForRunWithNodeStatus(
	st *run.GetRunStateResp,
	card run.DecisionCard,
	nodeStatus run.NodeStatus,
) (run.DecisionCard, bool) {
	if !decisionCardIsGhostPendingWithNodeStatus(st, card, nodeStatus) {
		return card, false
	}
	return markDecisionCardInvalidated(card), true
}

// decisionCardNodeStateStatus lazily resolves the owning NodeActor's status for cards whose
// RunState node summary looks stale, caching per node within one listing.
func (s *Server) decisionCardNodeStateStatus(
	ctx context.Context,
	runID string,
	st *run.GetRunStateResp,
	card run.DecisionCard,
	cache map[string]run.NodeStatus,
) run.NodeStatus {
	if st == nil || st.Status != run.RunStatusWaitingHuman {
		return ""
	}
	node := decisionCardOwningNode(st, card)
	if node == nil || node.Status == run.StatusWaitingHuman {
		return ""
	}
	addr := strings.TrimSpace(node.CanonicalAddress)
	if addr == "" {
		addr = strings.TrimSpace(node.Address)
	}
	if addr == "" {
		addr = strings.TrimSpace(card.NodeAddr)
	}
	if addr == "" {
		return ""
	}
	if status, ok := cache[addr]; ok {
		return status
	}
	if s.cfg.Backend == nil {
		cache[addr] = ""
		return ""
	}
	ns, err := s.cfg.Backend.GetNodeState(ctx, runID, addr)
	if err != nil || ns == nil {
		cache[addr] = ""
		return ""
	}
	cache[addr] = ns.Status
	return ns.Status
}
