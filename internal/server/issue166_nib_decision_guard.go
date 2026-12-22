package server

import (
	"context"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

type nibTaskDecisionState int

const (
	nibTaskDecisionUnknown nibTaskDecisionState = iota
	nibTaskDecisionWaiting
	nibTaskDecisionStale
)

// nibTaskDecisionStateForCard correlates a task-linked nib decision with its authoritative task.
// A task parked in WAITING_HUMAN for the same card and generation proves the decision is live even
// when the RunActor node summary still lags behind in RUNNING/QUEUED_SLOT.
func (s *Server) nibTaskDecisionStateForCard(
	ctx context.Context,
	decision nibclient.Decision,
	cardID string,
) nibTaskDecisionState {
	taskID := strings.TrimSpace(decision.TaskID)
	if taskID == "" {
		return nibTaskDecisionUnknown
	}
	proxy := s.nibProxy()
	if proxy == nil || !proxy.hasClient() {
		return nibTaskDecisionUnknown
	}
	resp, apiErr := proxy.getTask(ctx, taskID, decision.Generation)
	if apiErr != nil || resp == nil {
		return nibTaskDecisionUnknown
	}
	if !resp.Found {
		return nibTaskDecisionStale
	}
	if decision.Generation != 0 && resp.Generation != 0 && decision.Generation != resp.Generation {
		return nibTaskDecisionStale
	}
	if resp.Status != model.TaskStatusWaitingHuman && resp.Status != model.TaskStatusDecisionAnswered {
		return nibTaskDecisionStale
	}
	pendingID := strings.TrimSpace(resp.PendingDecisionID)
	if pendingID != "" && pendingID != strings.TrimSpace(cardID) {
		return nibTaskDecisionStale
	}
	return nibTaskDecisionWaiting
}

// nibTaskOwnershipSuperseded reports whether the RunActor node that owns card has moved past the
// card's historical task identity. RerunNode advances the node generation and clears its TaskID
// before asynchronous effects cancel the old nib task, so a still-parked old task must not keep
// the card live once the node identity moved on. Only positive mismatches supersede: minimal
// projections without node identity fields stay live.
func nibTaskOwnershipSuperseded(
	decision nibclient.Decision,
	st *run.GetRunStateResp,
	card run.DecisionCard,
) bool {
	node := decisionCardOwningNode(st, card)
	if node == nil {
		// A projection that carries the current run topology but no owner for this card means a
		// cascade rerun removed the node (for example a detached dynamic or serialized child), so
		// the historical task snapshot is stale. A projection with no node summaries at all is
		// incomplete and must not supersede a live card.
		return st != nil && len(st.Nodes) > 0
	}
	cardGen, nodeGen := decision.Generation, node.Generation
	if cardGen != 0 && nodeGen != 0 {
		if cardGen < nodeGen {
			return true
		}
		if cardGen > nodeGen {
			// The RunActor summary lags behind the card's newer task; ownership has not moved past it.
			return false
		}
	}
	cardTaskID := strings.TrimSpace(decision.TaskID)
	nodeTaskID := strings.TrimSpace(node.TaskID)
	return cardTaskID != "" && nodeTaskID != "" && cardTaskID != nodeTaskID
}

// nibDecisionCardSuperseded converges both task-linked worker cards and taskless RunActor trap
// cards against the single source of truth: the nib task for workers, and the host's current
// waiting after step plus RunActor metadata for traps.
func (s *Server) nibDecisionCardSuperseded(
	ctx context.Context,
	decision nibclient.Decision,
	card run.DecisionCard,
	st *run.GetRunStateResp,
) bool {
	if card.Status != run.DecisionStatusPending {
		return false
	}
	if strings.TrimSpace(decision.TaskID) != "" {
		switch s.nibTaskDecisionStateForCard(ctx, decision, card.CardID) {
		case nibTaskDecisionWaiting:
			return nibTaskOwnershipSuperseded(decision, st, card)
		case nibTaskDecisionStale:
			return true
		}
	}
	return decisionCardIsGhostPending(st, card)
}

func (s *Server) normalizeNibDecisionCard(
	ctx context.Context,
	decision nibclient.Decision,
	card run.DecisionCard,
	st *run.GetRunStateResp,
) run.DecisionCard {
	if !s.nibDecisionCardSuperseded(ctx, decision, card, st) {
		return card
	}
	return markDecisionCardInvalidated(card)
}

func markDecisionCardInvalidated(card run.DecisionCard) run.DecisionCard {
	card.Status = run.DecisionStatusInvalidated
	card.InvalidatedReason = decisionGhostInvalidatedReason
	if card.UpdatedAt.IsZero() {
		card.UpdatedAt = card.CreatedAt
	}
	return card
}
