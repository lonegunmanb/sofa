package merge

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	mergedomain "github.com/lonegunmanb/sofa/internal/actor/gen/merge/domain"
	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// Recover reconciles a cold actor snapshot with its rich domain state. It is the
// startup self-heal of Issue #57: a process may die after the domain settled a
// ticket but before the control projection, the release obligation or the
// acknowledgement outbox caught up, and no reminder, enqueue or worker report
// will ever arrive again.
//
// The turn is idempotent. Every repair is derived from durable domain/history
// state, so calling Recover twice never duplicates an acknowledgement.
func (a *MergeActor) Recover(ctx context.Context, _ *mergetypes.RecoverReq) (*mergetypes.RecoverResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	deps := a.deps()
	if deps == nil {
		return nil, errors.New("merge: actor is not initialised")
	}
	a.turnMu.Lock()
	env, err := a.loadEnvelope(ctx)
	if err != nil {
		a.turnMu.Unlock()
		return nil, err
	}
	ctrl, dom, outbox, nextSeq, resp, changed := a.repairRecoveredEnvelope(env)
	if changed {
		if err := a.saveEnvelope(ctx, a.GetStateManager(), ctrl, dom, outbox, nextSeq); err != nil {
			a.turnMu.Unlock()
			return nil, err
		}
	}
	a.turnMu.Unlock()

	// A torn settlement parks the old claim in PendingReleases. The generated
	// sweep owns the registry release, its durable retry reminder and the final
	// outbox flush, so recovery reuses it instead of duplicating that logic.
	swept := len(ctrl.PendingReleases) > 0
	if swept {
		if _, sweepErr := a.SweepReleases(ctx, SweepReleasesRequest{}); sweepErr != nil {
			return resp, sweepErr
		}
	}

	finalCtrl, finalDom, err := a.snapshot(ctx)
	if err != nil {
		return resp, err
	}

	if len(finalCtrl.PendingReleases) > 0 {
		_ = a.armReminder(ctx, DefaultClaimReleaseRetryReminderName, claimReleaseRetryInterval)
	}
	switch {
	case finalCtrl.DispatchPhase == "CLAIMED" && finalCtrl.InFlight != "" && finalCtrl.InFlight != noneValue:
		_ = a.armReminder(ctx, deps.slotReminderName, deps.slotRetryInterval)
		a.publishWake(ctx, "LaunchClaimed", "cold_recover")
	case finalCtrl.InFlight != "" && finalCtrl.InFlight != noneValue:
		_ = a.armReminder(ctx, deps.slotReminderName, deps.slotRetryInterval)
	case len(finalCtrl.Queue) > 0 || finalDom.PendingCount() > 0:
		_ = a.armReminder(ctx, deps.slotReminderName, deps.slotRetryInterval)
		a.publishWake(ctx, "TryDispatch", "cold_recover")
	}

	if !swept {
		if err := a.flushOutbox(ctx, a.GetStateManager()); err != nil {
			return resp, err
		}
	}
	return resp, nil
}

// repairRecoveredEnvelope rebuilds the control projection from the domain and
// restores only the obligations the torn snapshot can still prove are owed.
func (a *MergeActor) repairRecoveredEnvelope(
	env actorrt.PersistedEnvelope[MergeCtrl, MergeDomain],
) (MergeCtrl, MergeDomain, []protocol.OutboxEnvelope, uint64, *mergetypes.RecoverResp, bool) {
	oldCtrl := env.Control
	dom := normalizeRecoveredDomain(env.Domain)
	outbox := slices.Clone(env.Outbox)
	nextSeq := env.NextOutboxSeq
	resp := &mergetypes.RecoverResp{}

	liveClaims := liveClaimSet(dom)
	torn := tornTickets(oldCtrl, dom)
	pending := pendingReleases(a.effectiveActorID(), oldCtrl, dom, torn, liveClaims)
	newCtrl := rebuildRecoveredCtrl(a.effectiveActorID(), oldCtrl, dom, pending)
	resp.ReleasedClaims = len(pending)
	resp.RequeuedTickets = len(newCtrl.Queue)
	changed := !mergeCtrlEqual(oldCtrl, newCtrl)

	dom, outbox, nextSeq, restored, noticesChanged := restoreTornNotices(a, dom, outbox, nextSeq, torn, oldCtrl)
	resp.RestoredNotices += restored
	changed = changed || noticesChanged
	resp.Repaired = changed
	return newCtrl, dom, outbox, nextSeq, resp, changed
}

func normalizeRecoveredDomain(dom MergeDomain) MergeDomain {
	if dom.Tickets == nil {
		// An empty ticket map is omitted by the JSON encoding, so a nil map is
		// normal after a restart. Preserve History/Notices: they are the durable
		// evidence a cold recovery repairs from.
		dom.Tickets = make(map[string]mergedomain.Ticket)
	}
	return dom
}

func liveClaimSet(dom MergeDomain) map[string]bool {
	liveClaims := make(map[string]bool, len(dom.Tickets)+1)
	for _, ticket := range dom.Tickets {
		if key := strings.TrimSpace(ticket.ClaimKey); key != "" && key != noneValue {
			liveClaims[key] = true
		}
	}
	return liveClaims
}

func tornTickets(oldCtrl MergeCtrl, dom MergeDomain) map[string]bool {
	// Torn tickets are the ones the control projection still marks active while
	// the domain no longer tracks them. Terminal history rows alone are not
	// enough: a settled ticket whose acknowledgement was already acknowledged is
	// still in History, and must never be notified twice.
	torn := make(map[string]bool)
	if id := strings.TrimSpace(oldCtrl.InFlight); id != "" && id != noneValue {
		if _, ok := dom.Ticket(id); !ok {
			torn[id] = true
		}
	}
	for id, key := range oldCtrl.TicketClaims {
		if _, ok := dom.Ticket(id); !ok && activeValue(key) {
			torn[id] = true
		}
	}
	for id, runID := range oldCtrl.TicketRuns {
		if _, ok := dom.Ticket(id); !ok && activeValue(runID) {
			torn[id] = true
		}
	}
	for _, id := range oldCtrl.Queue {
		if _, ok := dom.Ticket(id); !ok && strings.TrimSpace(id) != "" {
			torn[id] = true
		}
	}
	return torn
}

func pendingReleases(actorID string, oldCtrl MergeCtrl, dom MergeDomain, torn, liveClaims map[string]bool) []string {
	pending := make([]string, 0, len(oldCtrl.PendingReleases)+len(torn))
	seenPending := make(map[string]bool, cap(pending))
	addPending := func(key string) {
		key = strings.TrimSpace(key)
		if key == "" || key == noneValue || seenPending[key] || liveClaims[key] {
			return
		}
		seenPending[key] = true
		pending = append(pending, key)
	}
	for _, key := range oldCtrl.PendingReleases {
		addPending(key)
	}
	for id := range torn {
		if key := strings.TrimSpace(oldCtrl.TicketClaims[id]); activeValue(key) {
			addPending(key)
		}
		if id == strings.TrimSpace(oldCtrl.InFlight) {
			addPending(oldCtrl.InFlightClaim)
		}
		if history, ok := latestHistory(dom, id); ok {
			key := strings.TrimSpace(history.LeaseKey)
			if !activeValue(key) {
				key = mergedomain.ClaimKey(nonEmpty(actorID, "merge"), id, history.Attempt)
			}
			addPending(key)
		}
	}
	slices.Sort(pending)
	return pending
}

func rebuildRecoveredCtrl(actorID string, oldCtrl MergeCtrl, dom MergeDomain, pending []string) MergeCtrl {
	newCtrl := cloneMergeCtrl(oldCtrl)
	newCtrl.Queue = make([]string, 0, len(dom.Queue))
	newCtrl.TicketClaims = make(map[string]string, len(dom.Tickets)+1)
	newCtrl.TicketRuns = make(map[string]string, len(dom.Tickets)+1)
	for _, id := range dom.Queue {
		ticket, ok := dom.Ticket(id)
		if !ok {
			continue
		}
		newCtrl.Queue = append(newCtrl.Queue, id)
		newCtrl.TicketClaims[id] = recoveredClaimKey(actorID, id, ticket, oldCtrl)
		newCtrl.TicketRuns[id] = ticket.Candidate.RunID
	}
	newCtrl.InFlight = noneValue
	newCtrl.InFlightClaim = noneValue
	newCtrl.DispatchPhase = "IDLE"
	if id := strings.TrimSpace(dom.InFlight); id != "" {
		if ticket, ok := dom.Ticket(id); ok {
			newCtrl.InFlight = id
			newCtrl.InFlightClaim = recoveredClaimKey(actorID, id, ticket, oldCtrl)
			newCtrl.TicketClaims[id] = newCtrl.InFlightClaim
			newCtrl.TicketRuns[id] = ticket.Candidate.RunID
			switch {
			case oldCtrl.InFlight == id && oldCtrl.DispatchPhase == "CLAIMED" &&
				(oldCtrl.InFlightClaim == "" || oldCtrl.InFlightClaim == noneValue || oldCtrl.InFlightClaim == newCtrl.InFlightClaim):
				newCtrl.DispatchPhase = "CLAIMED"
			case oldCtrl.InFlight == id && oldCtrl.DispatchPhase == "RUNNING":
				newCtrl.DispatchPhase = "RUNNING"
			default:
				// The domain promoted the ticket, so the launch cut is still owed.
				newCtrl.DispatchPhase = "CLAIMED"
			}
		}
	}
	newCtrl.PendingReleases = pending
	if dom.LatestTargetEpoch > newCtrl.LatestEpoch {
		newCtrl.LatestEpoch = dom.LatestTargetEpoch
	}
	return newCtrl
}

func restoreTornNotices(
	a *MergeActor,
	dom MergeDomain,
	outbox []protocol.OutboxEnvelope,
	nextSeq uint64,
	torn map[string]bool,
	oldCtrl MergeCtrl,
) (MergeDomain, []protocol.OutboxEnvelope, uint64, int, bool) {
	restored := 0
	changed := false
	for id := range torn {
		history, ok := latestHistory(dom, id)
		if !ok || history.Status == mergetypes.TicketStatusCancelled {
			continue
		}
		if ensured, noticeChanged := dom.EnsureNotice(id); noticeChanged {
			dom = ensured
			restored++
			changed = true
		}
		if hasNoticeOutbox(outbox, id) {
			continue
		}
		nextSeq++
		outbox = append(outbox, protocol.OutboxEnvelope{
			MessageID:       fmt.Sprintf("%s|%s|%d", a.Type(), a.ID(), nextSeq),
			Boundary:        protocol.BoundaryMergeToRun,
			SenderActorType: a.Type(),
			SenderActorID:   a.ID(),
			TargetActorType: "RunActor",
			TargetActorID:   nonEmpty(strings.TrimSpace(history.RunID), strings.TrimSpace(oldCtrl.TicketRuns[id])),
			TargetMethod:    "OnMergeCandidateResult",
			CorrelationID:   id,
			CreatedAt:       time.Now().UTC(),
		})
		restored++
		changed = true
	}
	return dom, outbox, nextSeq, restored, changed
}

func activeValue(value string) bool {
	trimmed := strings.TrimSpace(value)
	return trimmed != "" && trimmed != noneValue
}

func latestHistory(dom MergeDomain, ticketID string) (mergetypes.CandidateTicket, bool) {
	for i := len(dom.History) - 1; i >= 0; i-- {
		if dom.History[i].RequestID == ticketID {
			return dom.History[i], true
		}
	}
	return mergetypes.CandidateTicket{}, false
}

func recoveredClaimKey(actorID, ticketID string, ticket mergedomain.Ticket, oldCtrl MergeCtrl) string {
	if key := strings.TrimSpace(ticket.ClaimKey); activeValue(key) {
		return key
	}
	if key := strings.TrimSpace(oldCtrl.TicketClaims[ticketID]); activeValue(key) {
		return key
	}
	return mergedomain.ClaimKey(nonEmpty(actorID, "merge"), ticketID, ticket.Candidate.Attempt)
}

func hasNoticeOutbox(outbox []protocol.OutboxEnvelope, ticketID string) bool {
	for _, row := range outbox {
		if strings.TrimSpace(row.CorrelationID) != ticketID {
			continue
		}
		if strings.TrimSpace(row.TargetMethod) == "OnMergeCandidateResult" || row.Boundary == protocol.BoundaryMergeToRun {
			return true
		}
	}
	return false
}

func mergeCtrlEqual(a, b MergeCtrl) bool {
	return slices.Equal(a.Queue, b.Queue) &&
		maps.Equal(a.TicketClaims, b.TicketClaims) &&
		maps.Equal(a.TicketRuns, b.TicketRuns) &&
		a.DispatchPhase == b.DispatchPhase &&
		a.InFlight == b.InFlight &&
		a.InFlightClaim == b.InFlightClaim &&
		a.LatestEpoch == b.LatestEpoch &&
		slices.Equal(a.PendingReleases, b.PendingReleases)
}
