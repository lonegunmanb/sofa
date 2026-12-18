package merge

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	gendomain "github.com/lonegunmanb/sofa/internal/actor/gen/merge/domain"
	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	runactor "github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// Recover reconciles a cold actor snapshot with its rich, task-backed domain
// state. All repairs are derived from durable domain/history state, so calling
// Recover twice never duplicates a notice or an acknowledgement.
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
	ctrl, dom, outbox, nextSeq, resp, changed := a.repairTaskEnvelope(env)
	if changed {
		if err := a.saveEnvelope(ctx, a.GetStateManager(), ctrl, dom, outbox, nextSeq); err != nil {
			a.turnMu.Unlock()
			return nil, err
		}
	}
	a.turnMu.Unlock()

	finalCtrl, _, err := a.snapshot(ctx)
	if err != nil {
		return resp, err
	}
	if err := a.recoverTaskObligations(ctx, deps, finalCtrl); err != nil {
		return resp, err
	}
	if err := a.flushOutbox(ctx, a.GetStateManager()); err != nil {
		return resp, err
	}
	return resp, nil
}

func (a *MergeActor) recoverTaskObligations(ctx context.Context, deps *mergeEffects, ctrl MergeCtrl) error {
	for range len(ctrl.PendingAcks) + 1 {
		if len(ctrl.PendingAcks) == 0 {
			break
		}
		before := len(ctrl.PendingAcks)
		_, _ = a.AckTerminal(ctx, AckTerminalRequest{})
		var err error
		ctrl, _, err = a.snapshot(ctx)
		if err != nil {
			return err
		}
		if len(ctrl.PendingAcks) >= before {
			break
		}
	}
	interval := intervalOrDefault(deps.retryInterval())
	if len(ctrl.PendingAcks) > 0 {
		if err := a.armReminder(ctx, TaskAckRetryReminderName, interval); err != nil {
			return err
		}
	}
	if activeValue(ctrl.InFlight) {
		a.resumeTaskFlow(ctx)
		var err error
		ctrl, _, err = a.snapshot(ctx)
		if err != nil {
			return err
		}
		if activeValue(ctrl.InFlight) {
			if err := a.armReminder(ctx, phaseReminder(ctrl.DispatchPhase), interval); err != nil {
				return err
			}
		}
		return a.reconcileQueueReminder(ctx, ctrl, interval)
	}
	if len(ctrl.Queue) > 0 {
		_, _ = a.TryDispatch(ctx, TryDispatchRequest{})
		var err error
		ctrl, _, err = a.snapshot(ctx)
		if err != nil {
			return err
		}
		if len(ctrl.Queue) == 0 {
			return nil
		}
		if err := a.armReminder(ctx, DefaultSlotRetryReminderName, interval); err != nil {
			return err
		}
		return nil
	}
	return a.cancelReminder(ctx, DefaultSlotRetryReminderName)
}

func (a *MergeActor) reconcileQueueReminder(ctx context.Context, ctrl MergeCtrl, interval time.Duration) error {
	if len(ctrl.Queue) > 0 {
		return a.armReminder(ctx, DefaultSlotRetryReminderName, interval)
	}
	return a.cancelReminder(ctx, DefaultSlotRetryReminderName)
}

// ReportCandidateResult is a pre-task compatibility shim. Terminal merge
// outcomes now come exclusively from nib task receipts, so a legacy worker
// report can never mutate task-backed state; it only reports whether the ticket
// already reached a terminal history row.
func (a *MergeActor) ReportCandidateResult(
	ctx context.Context,
	report *runactor.MergeOutcomeReport,
) (*mergetypes.ReportCandidateResultResp, error) {
	if report == nil || strings.TrimSpace(report.RequestID) == "" {
		return &mergetypes.ReportCandidateResultResp{Accepted: false, IgnoredStale: true}, nil
	}
	_, dom, err := a.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	for i := len(dom.History) - 1; i >= 0; i-- {
		history := dom.History[i]
		if history.RequestID != report.RequestID {
			continue
		}
		return &mergetypes.ReportCandidateResultResp{
			Accepted:        true,
			Status:          history.Status,
			LatestTargetSHA: history.LatestTargetSHA,
		}, nil
	}
	if ticket, ok := dom.Ticket(report.RequestID); ok {
		return &mergetypes.ReportCandidateResultResp{
			Accepted:     false,
			IgnoredStale: true,
			Status:       ticket.Candidate.Status,
		}, nil
	}
	return &mergetypes.ReportCandidateResultResp{Accepted: false, IgnoredStale: true}, nil
}

func (e *mergeEffects) retryInterval() time.Duration {
	if e.slotRetryInterval > 0 {
		return e.slotRetryInterval
	}
	return DefaultSlotRetryInterval
}

func intervalOrDefault(interval time.Duration) time.Duration {
	if interval > 0 {
		return interval
	}
	return DefaultSlotRetryInterval
}

func phaseReminder(phase string) string {
	switch phase {
	case "SUBMITTING":
		return SubmitRetryReminderName
	case "ADOPTING":
		return AdoptRetryReminderName
	case "CANCELING":
		return CancelRetryReminderName
	default:
		return PollReminderName
	}
}

func (a *MergeActor) repairTaskEnvelope(
	env actorrt.PersistedEnvelope[MergeCtrl, MergeDomain],
) (MergeCtrl, MergeDomain, []protocol.OutboxEnvelope, uint64, *mergetypes.RecoverResp, bool) {
	oldCtrl := env.Control
	if oldCtrl.DispatchPhase == "" {
		oldCtrl = defaultMergeCtrl()
	}
	dom := normalizeDomainMaps(env.Domain)
	outbox := slices.Clone(env.Outbox)
	nextSeq := env.NextOutboxSeq
	resp := &mergetypes.RecoverResp{}

	newCtrl := rebuildTaskCtrl(oldCtrl, dom)
	resp.RequeuedTickets = len(newCtrl.Queue)
	changed := !taskCtrlEqual(oldCtrl, newCtrl)

	dom, outbox, nextSeq, restored, noticesChanged := restoreTerminalNotices(a, dom, outbox, nextSeq, oldCtrl)
	resp.RestoredNotices += restored
	changed = changed || noticesChanged
	resp.Repaired = changed
	return newCtrl, dom, outbox, nextSeq, resp, changed
}

func rebuildTaskCtrl(oldCtrl MergeCtrl, dom MergeDomain) MergeCtrl {
	newCtrl := MergeCtrl{
		Queue:       append([]string(nil), dom.Queue...),
		TicketRuns:  make(map[string]string, len(dom.Tickets)+1),
		InFlight:    noneValue,
		PendingAcks: dom.PendingAckTicketIDs(),
		LatestEpoch: dom.LatestEpoch(oldCtrl.LatestEpoch),
	}
	for _, id := range newCtrl.Queue {
		if ticket, ok := dom.Ticket(id); ok {
			newCtrl.TicketRuns[id] = ticket.Candidate.RunID
		}
	}
	if id := strings.TrimSpace(dom.InFlight); activeValue(id) {
		if ticket, ok := dom.Ticket(id); ok {
			newCtrl.InFlight = id
			newCtrl.TicketRuns[id] = ticket.Candidate.RunID
			newCtrl.CancelPending = ticket.CancelPending
		}
	}
	newCtrl.DispatchPhase = dispatchPhaseOf(dom, newCtrl.InFlight)
	return newCtrl
}

func dispatchPhaseOf(dom MergeDomain, inFlight string) string {
	if !activeValue(inFlight) {
		return "IDLE"
	}
	ticket, ok := dom.Ticket(inFlight)
	if !ok {
		return "IDLE"
	}
	switch {
	case ticket.CancelPending || ticket.CancelRequested || ticket.SubmissionState == gendomain.SubmissionCancelled:
		return "CANCELING"
	case ticket.SubmissionState == gendomain.SubmissionAdopted:
		return "ADOPTING"
	case ticket.SubmissionState == gendomain.SubmissionSubmitted:
		return "RUNNING"
	case ticket.SubmissionState == gendomain.SubmissionSubmitting:
		return "SUBMITTING"
	case ticket.TaskStatus.IsTerminal():
		return "ADOPTING"
	default:
		return "SUBMITTING"
	}
}

func restoreTerminalNotices(
	a *MergeActor,
	dom MergeDomain,
	outbox []protocol.OutboxEnvelope,
	nextSeq uint64,
	oldCtrl MergeCtrl,
) (MergeDomain, []protocol.OutboxEnvelope, uint64, int, bool) {
	restored := 0
	changed := false
	for _, ticketID := range tornTaskTickets(oldCtrl, dom) {
		history, ok := latestTaskHistory(dom, ticketID)
		if !ok {
			continue
		}
		if history.Status != mergetypes.TicketStatusCompleted &&
			history.Status != mergetypes.TicketStatusReworkRequired &&
			history.Status != mergetypes.TicketStatusFailed {
			continue
		}
		restoredHere := false
		if ensured, noticeChanged := dom.EnsureNotice(history.RequestID); noticeChanged {
			dom = ensured
			restoredHere = true
			changed = true
		}
		if !hasNoticeOutbox(outbox, history.RequestID) {
			nextSeq++
			outbox = append(outbox, protocol.OutboxEnvelope{
				MessageID:       fmt.Sprintf("%s|%s|%d", a.Type(), a.ID(), nextSeq),
				Boundary:        protocol.BoundaryMergeToRun,
				SenderActorType: a.Type(),
				SenderActorID:   a.ID(),
				TargetActorType: "RunActor",
				TargetActorID:   nonEmpty(history.RunID, oldCtrl.TicketRuns[history.RequestID]),
				TargetMethod:    "OnMergeCandidateResult",
				CorrelationID:   history.RequestID,
				CreatedAt:       time.Now().UTC(),
			})
			restoredHere = true
			changed = true
		}
		if restoredHere {
			restored++
		}
	}
	return dom, outbox, nextSeq, restored, changed
}

func tornTaskTickets(oldCtrl MergeCtrl, dom MergeDomain) []string {
	seen := make(map[string]bool)
	add := func(id string) {
		id = strings.TrimSpace(id)
		if !activeValue(id) || seen[id] {
			return
		}
		if _, ok := dom.Ticket(id); ok {
			return
		}
		seen[id] = true
	}
	add(oldCtrl.InFlight)
	for _, id := range oldCtrl.Queue {
		add(id)
	}
	for id, runID := range oldCtrl.TicketRuns {
		if activeValue(runID) {
			add(id)
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func latestTaskHistory(dom MergeDomain, ticketID string) (mergetypes.CandidateTicket, bool) {
	for i := len(dom.History) - 1; i >= 0; i-- {
		if dom.History[i].RequestID == ticketID {
			return dom.History[i], true
		}
	}
	return mergetypes.CandidateTicket{}, false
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

func taskCtrlEqual(a, b MergeCtrl) bool {
	return slices.Equal(a.Queue, b.Queue) &&
		maps.Equal(a.TicketRuns, b.TicketRuns) &&
		a.DispatchPhase == b.DispatchPhase &&
		a.CancelPending == b.CancelPending &&
		a.InFlight == b.InFlight &&
		slices.Equal(a.PendingAcks, b.PendingAcks) &&
		a.LatestEpoch == b.LatestEpoch
}
