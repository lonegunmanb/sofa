package domain

import (
	"slices"
	"strings"

	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	mergedomain "github.com/lonegunmanb/sofa/internal/actor/merge/domain"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

// Admit records a freshly minted ticket and appends it to the rich queue. It
// reports false when the ticket is already tracked, which is the idempotent
// re-admission of a retried enqueue.
func (s State) Admit(ticketID string, candidate mergetypes.CandidateTicket, claimKey string, preRegistered bool) (State, bool) {
	next := s.Clone()
	if next.Tickets == nil {
		next.Tickets = make(map[string]Ticket)
	}
	if _, ok := next.Tickets[ticketID]; ok {
		return next, false
	}
	candidate.RequestID = ticketID
	candidate.Status = mergetypes.TicketStatusPending
	next.Tickets[ticketID] = Ticket{Candidate: candidate, ClaimKey: claimKey}
	next.Queue = append(next.Queue, ticketID)
	if next.RepoURL == "" {
		next.RepoURL = candidate.RepoURL
	}
	if next.TargetBranch == "" {
		next.TargetBranch = candidate.TargetBranch
	}
	if preRegistered {
		// The async host registered the managed branch upward before enqueueing, so
		// the dispatch turn must not repeat the cross-actor registration.
		next.RegisteredMergeBranches[BranchRegKey(candidate.RunID, candidate.MergeNodeAddr, candidate.MergeEpoch)] = true
	}
	return next, true
}

// RegisterBranch marks the candidate branch as owned by this merge target.
func (s State) RegisterBranch(key string) State {
	next := s.Clone()
	next.RegisteredMergeBranches[key] = true
	return next
}

// BranchRegistered reports whether the key was already registered.
func (s State) BranchRegistered(key string) bool {
	return s.RegisteredMergeBranches[key]
}

// Claimed commits the registry grant onto the queued ticket and promotes it to
// the in-flight slot.
func (s State) Claimed(ticketID string, claim Claim, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	ticket.Candidate.Status = mergetypes.TicketStatusInFlight
	ticket.Candidate.Attempt = claim.Attempt
	ticket.Candidate.LeaseID = claim.LeaseID
	ticket.Candidate.LeaseKey = claim.LeaseKey
	ticket.Candidate.WorkerProcessID = claim.ProcessID
	ticket.Candidate.WorkerAppID = claim.AppID
	ticket.Candidate.AllocatedDevices = slices.Clone(claim.Devices)
	ticket.Candidate.ErrorMessage = ""
	ticket.Candidate.UpdatedAt = fromUnixNano(occurredAt)
	ticket.ClaimKey = claim.LeaseKey
	next.Tickets[ticketID] = ticket
	if idx := slices.Index(next.Queue, ticketID); idx >= 0 {
		next.Queue = slices.Delete(next.Queue, idx, idx+1)
	}
	next.InFlight = ticketID
	return next, true
}

// PrepFailed records a preparation failure and returns the notice RunActor owes.
// The ticket never owned a lease, so nothing has to be released.
func (s State) PrepFailed(ticketID string, errMsg string, occurredAt int64) (State, bool) {
	return s.fail(ticketID, errMsg, occurredAt, false)
}

// FailDispatcherUnavailable records a launch failure with no worker dispatcher
// and returns the notice RunActor owes.
func (s State) FailDispatcherUnavailable(ticketID string, occurredAt int64) (State, bool) {
	return s.fail(ticketID, "merge: worker dispatcher unavailable", occurredAt, true)
}

func (s State) fail(ticketID string, errMsg string, occurredAt int64, inFlight bool) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	ticket.Candidate.Status = mergetypes.TicketStatusFailed
	ticket.Candidate.ErrorMessage = errMsg
	ticket.Candidate.UpdatedAt = fromUnixNano(occurredAt)
	next.History = append(next.History, ticket.Candidate)
	next = next.dropTicket(ticketID)
	next = next.appendNotice(ticket.Candidate, errMsg, occurredAt)
	if inFlight && next.InFlight == ticketID {
		next.InFlight = ""
	}
	return next, true
}

// RequeuedAfterLaunchReject returns the rejected ticket to the head of the queue
// and clears the compensated lease. The deterministic claim key is kept: the
// registry treats a re-claim under the same key idempotently, so a retry either
// reuses the lease that is still held or takes a fresh one once the sweep
// released it.
func (s State) RequeuedAfterLaunchReject(ticketID string, claimKey string, errMsg string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	ticket.Candidate.Status = mergetypes.TicketStatusPending
	ticket.Candidate.LeaseID = ""
	ticket.Candidate.LeaseKey = ""
	ticket.Candidate.WorkerProcessID = ""
	ticket.Candidate.WorkerAppID = ""
	ticket.Candidate.AllocatedDevices = nil
	ticket.Candidate.ErrorMessage = errMsg
	ticket.Candidate.UpdatedAt = fromUnixNano(occurredAt)
	if strings.TrimSpace(claimKey) != "" {
		ticket.ClaimKey = claimKey
	}
	next.Tickets[ticketID] = ticket
	if next.InFlight == ticketID {
		next.InFlight = ""
	}
	next.Queue = slices.DeleteFunc(next.Queue, func(id string) bool { return id == ticketID })
	next.Queue = append([]string{ticketID}, next.Queue...)
	return next, true
}

// Settled applies one worker outcome and returns the notice RunActor owes. A
// ticket that is not the in-flight one is stale and changes nothing.
func (s State) Settled(ticketID string, report Report, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok || next.InFlight != ticketID {
		return next, false
	}
	candidate := ticket.Candidate
	candidate.LeaseID = ""
	candidate.LeaseKey = ""
	candidate.WorkerProcessID = ""
	candidate.WorkerAppID = ""
	candidate.AllocatedDevices = nil
	candidate.UpdatedAt = fromUnixNano(occurredAt)

	errMsg := strings.TrimSpace(report.ErrMessage)
	var noticeErr string
	switch {
	case report.Aborted:
		candidate.Status = mergetypes.TicketStatusCancelled
		candidate.ErrorMessage = defaultString(errMsg, "merge candidate aborted")
		next.History = append(next.History, candidate)
		next = next.dropTicket(ticketID)
		return next, false
	case errMsg != "":
		candidate.Status = mergetypes.TicketStatusFailed
		candidate.ErrorMessage = errMsg
		noticeErr = errMsg
	case report.Result.Status == runner.MergeStatusSucceeded:
		mergedSHA := defaultString(strings.TrimSpace(report.Result.MergedCommitSHA), strings.TrimSpace(report.Result.LatestTargetSHA))
		next.LatestTargetEpoch, next.LatestTargetSHA = mergedomain.AdvanceLatestTarget(
			next.LatestTargetEpoch, next.LatestTargetSHA, candidate.MergeEpoch, mergedSHA)
		candidate.Status = mergetypes.TicketStatusCompleted
		candidate.MergedCommitSHA = report.Result.MergedCommitSHA
		candidate.LatestTargetSHA = defaultString(strings.TrimSpace(report.Result.LatestTargetSHA), next.LatestTargetSHA)
		candidate.ErrorMessage = ""
	case report.Result.Status == runner.MergeStatusReworkSource:
		next.LatestTargetEpoch, next.LatestTargetSHA = mergedomain.AdvanceLatestTarget(
			next.LatestTargetEpoch, next.LatestTargetSHA, candidate.MergeEpoch,
			strings.TrimSpace(report.Result.LatestTargetSHA))
		candidate.Status = mergetypes.TicketStatusReworkRequired
		candidate.LatestTargetSHA = defaultString(strings.TrimSpace(report.Result.LatestTargetSHA), next.LatestTargetSHA)
		candidate.ErrorMessage = report.Result.FailureReport
		noticeErr = report.Result.FailureReport
	default:
		candidate.Status = mergetypes.TicketStatusFailed
		candidate.ErrorMessage = "unexpected merge status " + quote(report.Result.Status)
		noticeErr = candidate.ErrorMessage
	}
	next.History = append(next.History, candidate)
	next = next.dropTicket(ticketID)
	next = next.appendNotice(candidate, noticeErr, occurredAt)
	return next, true
}

// Cancelled removes the ticket from the queue or the in-flight slot and returns
// the claim key the caller has to compensate.
func (s State) Cancelled(ticketID string, reason string, occurredAt int64) (State, string, bool, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, "", false, false
	}
	inFlight := next.InFlight == ticketID
	if !inFlight && !slices.Contains(next.Queue, ticketID) {
		return next, "", false, false
	}
	candidate := ticket.Candidate
	candidate.Status = mergetypes.TicketStatusCancelled
	candidate.ErrorMessage = defaultString(strings.TrimSpace(reason), "cancelled by run")
	candidate.LeaseID = ""
	candidate.LeaseKey = ""
	candidate.WorkerProcessID = ""
	candidate.WorkerAppID = ""
	candidate.UpdatedAt = fromUnixNano(occurredAt)
	next.History = append(next.History, candidate)
	claimKey := ticket.ClaimKey
	next = next.dropTicket(ticketID)
	if inFlight {
		next.InFlight = ""
	}
	return next, claimKey, inFlight, true
}

// WorkerDead requeues the in-flight ticket whose worker was reported dead.
func (s State) WorkerDead(ticketID string, reason string, occurredAt int64) (State, string, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok || next.InFlight != ticketID {
		return next, "", false
	}
	candidate := ticket.Candidate
	candidate.Status = mergetypes.TicketStatusPending
	candidate.LeaseID = ""
	candidate.LeaseKey = ""
	candidate.WorkerProcessID = ""
	candidate.WorkerAppID = ""
	candidate.AllocatedDevices = nil
	candidate.ErrorMessage = "worker dead: " + strings.TrimSpace(reason)
	candidate.UpdatedAt = fromUnixNano(occurredAt)
	ticket.Candidate = candidate
	next.Tickets[ticketID] = ticket
	next.InFlight = ""
	next.Queue = slices.DeleteFunc(next.Queue, func(id string) bool { return id == ticketID })
	next.Queue = append([]string{ticketID}, next.Queue...)
	return next, ticket.ClaimKey, true
}

// Project builds the operator-facing snapshot of the merge domain.
func (s State) Project() mergetypes.GetMergeStateResp {
	resp := mergetypes.GetMergeStateResp{
		RepoURL:         s.RepoURL,
		TargetBranch:    s.TargetBranch,
		LatestTargetSHA: s.LatestTargetSHA,
	}
	if inFlight, ok := s.Tickets[s.InFlight]; ok {
		candidate := cloneCandidate(inFlight.Candidate)
		resp.InFlight = &candidate
	}
	for _, id := range s.Queue {
		if ticket, ok := s.Tickets[id]; ok {
			resp.Queue = append(resp.Queue, cloneCandidate(ticket.Candidate))
		}
	}
	for _, h := range s.History {
		resp.History = append(resp.History, cloneCandidate(h))
	}
	return resp
}

// PendingCount reports how many tickets are still queued or in flight.
func (s State) PendingCount() int {
	return len(s.Queue) + boolToInt(s.InFlight != "")
}

func (s State) dropTicket(ticketID string) State {
	delete(s.Tickets, ticketID)
	s.Queue = slices.DeleteFunc(s.Queue, func(id string) bool { return id == ticketID })
	s.InFlight = ""
	return s
}

func (s State) appendNotice(candidate mergetypes.CandidateTicket, errMsg string, occurredAt int64) State {
	return s.appendNoticeValue(noticeForCandidate(candidate, errMsg, occurredAt))
}

func (s State) appendNoticeValue(notice Notice) State {
	for i := range s.Notices {
		if s.Notices[i].RequestID == notice.RequestID {
			s.Notices[i] = notice
			return s
		}
	}
	s.Notices = append(s.Notices, notice)
	if len(s.Notices) > maxRetainedNotices {
		s.Notices = s.Notices[len(s.Notices)-maxRetainedNotices:]
	}
	return s
}

// noticeForCandidate builds the notice a terminal ticket owes RunActor.
func noticeForCandidate(candidate mergetypes.CandidateTicket, errMsg string, occurredAt int64) Notice {
	return Notice{
		RequestID:       candidate.RequestID,
		RunID:           candidate.RunID,
		MergeNodeAddr:   candidate.MergeNodeAddr,
		SourceNodeAddr:  candidate.SourceNodeAddr,
		CandidateBranch: candidate.CandidateBranch,
		TargetBranch:    candidate.TargetBranch,
		MergeEpoch:      candidate.MergeEpoch,
		SourceEpoch:     candidate.SourceEpoch,
		Result:          resultOf(candidate, errMsg),
		ErrorMessage:    errMsg,
		OccurredAt:      occurredAt,
	}
}

func resultOf(candidate mergetypes.CandidateTicket, errMsg string) runner.MergeCandidateResult {
	status := runner.MergeStatusSucceeded
	if errMsg != "" || candidate.Status == mergetypes.TicketStatusFailed {
		status = ""
	}
	if candidate.Status == mergetypes.TicketStatusReworkRequired {
		status = runner.MergeStatusReworkSource
	}
	return runner.MergeCandidateResult{
		Status:          status,
		TargetBranch:    candidate.TargetBranch,
		LatestTargetSHA: candidate.LatestTargetSHA,
		MergedCommitSHA: candidate.MergedCommitSHA,
		FailureReport:   errMsg,
	}
}

// ClaimKey computes the deterministic registry claim key of one attempt. The
// registry treats the key as an idempotent reservation, so a retried claim of the
// same attempt can never hand out a second lease.
func ClaimKey(actorID, ticketID string, attempt uint64) string {
	id := strings.TrimSpace(actorID)
	if id == "" {
		id = "merge"
	}
	return mergedomain.ClaimKey(id, strings.TrimSpace(ticketID), attempt)
}

// BranchRegKey identifies one registered (run, merge node, epoch) managed branch.
func BranchRegKey(runID, mergeNodeAddr string, epoch uint64) string {
	return runID + "|" + mergeNodeAddr + "|" + utoa(epoch)
}
