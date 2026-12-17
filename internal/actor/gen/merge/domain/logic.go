package domain

import (
	"slices"
	"strings"
	"time"

	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	mergedomain "github.com/lonegunmanb/sofa/internal/actor/merge/domain"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// ResultUnknownAt reports whether a missing nib task must be surfaced as
// RESULT_UNKNOWN instead of a retryable or ordinary failure. The cutoff keeps
// two clock-skew margins inside nib's seven-day unacknowledged receipt window.
func ResultUnknownAt(issuedAt, occurredAt int64) bool {
	if issuedAt <= 0 || occurredAt <= 0 || occurredAt <= issuedAt {
		return false
	}
	cutoff := tasktypes.UnackedTerminalRetention - 2*tasktypes.MaxClockSkew
	return time.Duration(occurredAt-issuedAt) >= cutoff
}

// ResultUnknownMessage renders the RESULT_UNKNOWN failure report surfaced when
// a missing merge task can no longer be reconciled inside nib's retention window.
func ResultUnknownMessage(reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return "RESULT_UNKNOWN: merge task result is no longer knowable"
	}
	return "RESULT_UNKNOWN: " + reason
}

// Admit records a freshly minted ticket and appends it to the rich queue. It
// reports false when the ticket is already tracked, which is the idempotent
// re-admission of a retried enqueue.
func (s State) Admit(ticketID, runID, taskID string, taskGeneration uint64, candidate mergetypes.CandidateTicket, preRegistered bool, occurredAt int64) (State, bool) {
	next := s.Clone()
	if next.Tickets == nil {
		next.Tickets = make(map[string]Ticket)
	}
	if _, ok := next.Tickets[ticketID]; ok {
		return next, false
	}
	if hasHistoryTicket(next.History, ticketID) {
		return next, false
	}
	candidate.RequestID = ticketID
	candidate.RunID = defaultString(candidate.RunID, runID)
	candidate.Status = mergetypes.TicketStatusPending
	if candidate.UpdatedAt.IsZero() && occurredAt != 0 {
		candidate.UpdatedAt = fromUnixNano(occurredAt)
	}
	next.Tickets[ticketID] = Ticket{
		Candidate:       candidate,
		TaskID:          strings.TrimSpace(taskID),
		TaskGeneration:  taskGeneration,
		SubmissionState: SubmissionPending,
	}
	next.Queue = append(next.Queue, ticketID)
	if next.RepoURL == "" {
		next.RepoURL = candidate.RepoURL
	}
	if next.TargetBranch == "" {
		next.TargetBranch = candidate.TargetBranch
	}
	if preRegistered {
		next.RegisteredMergeBranches[BranchRegKey(candidate.RunID, candidate.MergeNodeAddr, candidate.MergeEpoch)] = true
	}
	return next, true
}

// BeginSubmit promotes the queue head into the durable SUBMITTING slot and
// persists the deterministic task identity timestamp before any SubmitTask RPC.
func (s State) BeginSubmit(ticketID string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	next.Queue = slices.DeleteFunc(next.Queue, func(id string) bool { return id == ticketID })
	ticket.Candidate = applySerialIntegrationBase(next, ticket.Candidate)
	ticket.SubmissionState = SubmissionSubmitting
	if ticket.TaskIssuedAt == 0 {
		ticket.TaskIssuedAt = occurredAt
	}
	ticket.SubmitAttempts++
	ticket.Candidate.Status = mergetypes.TicketStatusInFlight
	if ticket.Candidate.Attempt == 0 {
		ticket.Candidate.Attempt = 1
	}
	ticket.Candidate.UpdatedAt = fromUnixNano(occurredAt)
	next.Tickets[ticketID] = ticket
	next.InFlight = ticketID
	return next, true
}

// SubmitAccepted records that nib accepted the deterministic task submission.
func (s State) SubmitAccepted(ticketID string, taskStatus model.TaskStatus, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	ticket.SubmissionState = SubmissionSubmitted
	ticket.TaskStatus = defaultTaskStatus(taskStatus, model.TaskStatusQueued)
	ticket.LastError = ""
	ticket.Candidate.UpdatedAt = fromUnixNano(occurredAt)
	next.Tickets[ticketID] = ticket
	return next, true
}

// SubmitRetry records a transient submission failure without minting a new task.
func (s State) SubmitRetry(ticketID, errMsg string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	ticket.SubmitAttempts++
	ticket.LastError = strings.TrimSpace(errMsg)
	ticket.Candidate.UpdatedAt = fromUnixNano(occurredAt)
	next.Tickets[ticketID] = ticket
	return next, true
}

// SubmitRejected fails a ticket whose task submission was permanently rejected.
func (s State) SubmitRejected(ticketID, errMsg string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	ticket.SubmissionState = SubmissionRejected
	ticket.LastError = strings.TrimSpace(errMsg)
	next.Tickets[ticketID] = ticket
	return next.finishTicket(ticketID, mergetypes.TicketStatusFailed, defaultString(ticket.LastError, "merge task submission rejected"), occurredAt, true)
}

// TaskPending records one non-terminal nib task snapshot.
func (s State) TaskPending(ticketID string, taskStatus model.TaskStatus, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	ticket.PollAttempts++
	ticket.TaskStatus = defaultTaskStatus(taskStatus, model.TaskStatusQueued)
	ticket.LastError = ""
	ticket.Candidate.UpdatedAt = fromUnixNano(occurredAt)
	next.Tickets[ticketID] = ticket
	return next, true
}

// TaskTerminal records a terminal nib snapshot so the next turn can adopt it.
func (s State) TaskTerminal(ticketID string, taskStatus model.TaskStatus, checkpointBlobKey string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	ticket.PollAttempts++
	ticket.TaskStatus = defaultTaskStatus(taskStatus, model.TaskStatusFailed)
	ticket.CheckpointBlobKey = strings.TrimSpace(checkpointBlobKey)
	ticket.LastError = ""
	ticket.Candidate.UpdatedAt = fromUnixNano(occurredAt)
	next.Tickets[ticketID] = ticket
	return next, true
}

// TaskRetry records a transient GetTask failure.
func (s State) TaskRetry(ticketID, errMsg string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	ticket.PollAttempts++
	ticket.LastError = strings.TrimSpace(errMsg)
	ticket.Candidate.UpdatedAt = fromUnixNano(occurredAt)
	next.Tickets[ticketID] = ticket
	return next, true
}

// TaskMissing fails a ticket whose nib task disappeared before a terminal receipt.
func (s State) TaskMissing(ticketID string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	errMsg := "merge task missing in nib"
	if ResultUnknownAt(ticket.TaskIssuedAt, occurredAt) {
		errMsg = ResultUnknownMessage("merge task missing after the seven-day retention window")
	}
	ticket.LastError = errMsg
	next.Tickets[ticketID] = ticket
	return next.finishTicket(ticketID, mergetypes.TicketStatusFailed, errMsg, occurredAt, true)
}

// TaskCancelMissing drops a cancelling ticket whose nib task does not exist.
// Once the original issuance is beyond nib's unacknowledged receipt window the
// missing result is ambiguous, so the ticket fails closed as RESULT_UNKNOWN and
// keeps its history row and durable notice instead of becoming a replayable
// cancellation.
func (s State) TaskCancelMissing(ticketID string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	if ResultUnknownAt(ticket.TaskIssuedAt, occurredAt) {
		errMsg := ResultUnknownMessage("merge task missing after the seven-day retention window")
		ticket.LastError = errMsg
		next.Tickets[ticketID] = ticket
		return next.finishTicket(ticketID, mergetypes.TicketStatusFailed, errMsg, occurredAt, true)
	}
	return next.finishTicket(ticketID, mergetypes.TicketStatusCancelled, "merge task missing in nib", occurredAt, false)
}

// AdoptCompleted persists the adopted terminal result, its own artifact pin, the
// history row and the durable acknowledgement obligation. The generated actor
// saves this state before it wakes AckTerminal.
func (s State) AdoptCompleted(ticketID string, adoption Adoption, occurredAt int64) (State, bool) {
	return s.adoptTerminal(ticketID, adoption, occurredAt, false)
}

// AdoptCancelled persists an adopted CANCELED terminal receipt without notifying RunActor.
func (s State) AdoptCancelled(ticketID string, adoption Adoption, occurredAt int64) (State, bool) {
	return s.adoptTerminal(ticketID, adoption, occurredAt, true)
}

// AdoptRetry records a transient adoption failure; the ticket remains ADOPTING.
func (s State) AdoptRetry(ticketID, errMsg string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	ticket.AdoptAttempts++
	ticket.LastError = strings.TrimSpace(errMsg)
	ticket.Candidate.UpdatedAt = fromUnixNano(occurredAt)
	next.Tickets[ticketID] = ticket
	return next, true
}

// AckAccepted clears the acknowledgement obligation after nib accepted the ACK.
func (s State) AckAccepted(ticketID string, occurredAt int64) (State, bool) {
	return s.clearAckObligation(ticketID)
}

// AckAbsent clears an acknowledgement obligation whose terminal receipt is gone.
func (s State) AckAbsent(ticketID string, occurredAt int64) (State, bool) {
	return s.clearAckObligation(ticketID)
}

// AckRetry records a transient AckTaskTerminal failure while retaining the obligation.
func (s State) AckRetry(ticketID, errMsg string, occurredAt int64) (State, bool) {
	next := s.Clone()
	obligation, ok := next.AckObligations[ticketID]
	if !ok {
		return next, false
	}
	obligation.Attempts++
	obligation.LastAttemptAt = occurredAt
	obligation.LastError = strings.TrimSpace(errMsg)
	next.AckObligations[ticketID] = obligation
	if ticket, exists := next.Tickets[ticketID]; exists {
		ticket.LastError = obligation.LastError
		next.Tickets[ticketID] = ticket
	}
	return next, true
}

// CancelledPending removes a never-submitted queued ticket locally.
func (s State) CancelledPending(ticketID, reason string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	ticket.Candidate.Status = mergetypes.TicketStatusCancelled
	ticket.Candidate.ErrorMessage = defaultString(strings.TrimSpace(reason), "cancelled by run")
	ticket.SubmissionState = SubmissionCancelled
	next.Tickets[ticketID] = ticket
	return next.finishTicket(ticketID, mergetypes.TicketStatusCancelled, ticket.Candidate.ErrorMessage, occurredAt, false)
}

// CancelIntent durably records that nib CancelTask must be invoked for the
// in-flight ticket. Once nib has accepted the cancellation, only the terminal
// receipt remains, so a repeated intent is rejected instead of re-issuing it.
func (s State) CancelIntent(ticketID string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	if ticket.CancelRequested && !ticket.CancelPending {
		return next, false
	}
	ticket.CancelPending = true
	ticket.Candidate.UpdatedAt = fromUnixNano(occurredAt)
	next.Tickets[ticketID] = ticket
	return next, true
}

// CancelRequested records that nib accepted CancelTask for the in-flight ticket.
func (s State) CancelRequested(ticketID string, controlVersion uint64, reason string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	ticket.CancelRequested = true
	ticket.CancelPending = false
	ticket.CancelReason = defaultString(strings.TrimSpace(reason), "cancelled by run")
	if controlVersion > ticket.TaskControlVersion {
		ticket.TaskControlVersion = controlVersion
	}
	ticket.CancelAttempts++
	ticket.LastError = ""
	ticket.Candidate.UpdatedAt = fromUnixNano(occurredAt)
	next.Tickets[ticketID] = ticket
	return next, true
}

// CancelRetry records a transient CancelTask failure.
func (s State) CancelRetry(ticketID string, controlVersion uint64, errMsg string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	ticket.CancelRequested = true
	ticket.CancelPending = true
	if controlVersion > ticket.TaskControlVersion {
		ticket.TaskControlVersion = controlVersion
	}
	ticket.CancelAttempts++
	ticket.LastError = strings.TrimSpace(errMsg)
	ticket.Candidate.UpdatedAt = fromUnixNano(occurredAt)
	next.Tickets[ticketID] = ticket
	return next, true
}

// CancelMissing fails-closed a cancelling ticket whose nib task does not exist.
// An unproven outcome beyond the original issuance retention cutoff is
// surfaced as RESULT_UNKNOWN so the ticket stays deduplicated and observable.
func (s State) CancelMissing(ticketID, reason string, occurredAt int64) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	if ResultUnknownAt(ticket.TaskIssuedAt, occurredAt) {
		errMsg := ResultUnknownMessage("merge task missing after the seven-day retention window")
		ticket.LastError = errMsg
		next.Tickets[ticketID] = ticket
		return next.finishTicket(ticketID, mergetypes.TicketStatusFailed, errMsg, occurredAt, true)
	}
	return next.finishTicket(ticketID, mergetypes.TicketStatusCancelled, defaultString(strings.TrimSpace(reason), "cancelled by run"), occurredAt, false)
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

func (s State) adoptTerminal(ticketID string, adoption Adoption, occurredAt int64, cancelled bool) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	terminal := cloneTerminalResult(adoption.Terminal)
	if terminal == nil {
		terminal = &TerminalResult{
			TaskID:     defaultString(adoption.TaskID, ticket.TaskID),
			Generation: adoption.Generation,
			Status:     model.TaskStatusFailed,
		}
	}
	if adoption.TaskID != "" {
		terminal.TaskID = adoption.TaskID
	}
	if adoption.Generation != 0 {
		terminal.Generation = adoption.Generation
	}
	if terminal.Generation == 0 {
		terminal.Generation = ticket.TaskGeneration
	}
	terminal.AdoptedAt = occurredAt
	ticket.SubmissionState = SubmissionAdopted
	ticket.CheckpointBlobKey = strings.TrimSpace(adoption.CheckpointBlobKey)
	ticket.TaskStatus = terminal.Status
	ticket.Terminal = terminal
	ticket.ArtifactPin = cloneArtifactPin(adoption.ArtifactPin)
	if cancelled && ticket.CancelReason != "" && terminal.FailureReport == "" {
		terminal.FailureReport = ticket.CancelReason
	}
	next = next.recordArtifactPin(ticketID, adoption.ArtifactPin)
	candidate := applyTerminalCandidate(ticket.Candidate, terminal, cancelled, occurredAt)
	next, candidate = next.advanceLatestTarget(candidate, terminal)
	ticket.Candidate = candidate
	next.Tickets[ticketID] = ticket
	next = next.recordAckObligation(ticketID, ticket, terminal, occurredAt)
	historyRow := cloneCandidate(candidate)
	next.History = append(next.History, historyRow)
	next = next.dropTicket(ticketID)
	if !cancelled {
		next = next.appendNotice(historyRow, candidate.ErrorMessage, occurredAt)
	}
	return next, true
}

func (s State) recordArtifactPin(ticketID string, pin *ArtifactPin) State {
	if pin == nil || pin.Holder == "" {
		return s
	}
	if s.ArtifactPins == nil {
		s.ArtifactPins = make(map[string]ArtifactPin)
	}
	s.ArtifactPins[ticketID] = pin.Clone()
	return s
}

func (s State) recordAckObligation(ticketID string, ticket Ticket, terminal *TerminalResult, occurredAt int64) State {
	if s.AckObligations == nil {
		s.AckObligations = make(map[string]AckObligation)
	}
	obligation := s.AckObligations[ticketID]
	obligation.TicketID = ticketID
	obligation.RunID = ticket.Candidate.RunID
	obligation.TaskID = defaultString(terminal.TaskID, ticket.TaskID)
	obligation.Generation = terminal.Generation
	if obligation.Generation == 0 {
		obligation.Generation = ticket.TaskGeneration
	}
	obligation.Status = terminal.Status
	obligation.AdoptedAt = occurredAt
	s.AckObligations[ticketID] = obligation
	return s
}

func (s State) advanceLatestTarget(candidate mergetypes.CandidateTicket, terminal *TerminalResult) (State, mergetypes.CandidateTicket) {
	latestTargetSHA := strings.TrimSpace(terminal.LatestTargetSHA)
	switch candidate.Status {
	case mergetypes.TicketStatusCompleted:
		mergedSHA := defaultString(strings.TrimSpace(terminal.MergedCommitSHA), latestTargetSHA)
		s.LatestTargetEpoch, s.LatestTargetSHA = mergedomain.AdvanceLatestTarget(
			s.LatestTargetEpoch, s.LatestTargetSHA, candidate.MergeEpoch, mergedSHA)
		candidate.LatestTargetSHA = defaultString(latestTargetSHA, s.LatestTargetSHA)
	case mergetypes.TicketStatusReworkRequired:
		reworkSHA := defaultString(latestTargetSHA, strings.TrimSpace(terminal.MergedCommitSHA))
		s.LatestTargetEpoch, s.LatestTargetSHA = mergedomain.AdvanceLatestTarget(
			s.LatestTargetEpoch, s.LatestTargetSHA, candidate.MergeEpoch, reworkSHA)
		candidate.LatestTargetSHA = defaultString(reworkSHA, s.LatestTargetSHA)
	}
	return s, candidate
}

func (s State) finishTicket(ticketID string, status mergetypes.TicketStatus, errMsg string, occurredAt int64, notify bool) (State, bool) {
	next := s.Clone()
	ticket, ok := next.Tickets[ticketID]
	if !ok {
		return next, false
	}
	candidate := ticket.Candidate
	candidate.Status = status
	candidate.ErrorMessage = strings.TrimSpace(errMsg)
	candidate.UpdatedAt = fromUnixNano(occurredAt)
	next.History = append(next.History, cloneCandidate(candidate))
	next = next.dropTicket(ticketID)
	if notify {
		next = next.appendNotice(candidate, candidate.ErrorMessage, occurredAt)
	}
	return next, true
}

func (s State) clearAckObligation(ticketID string) (State, bool) {
	next := s.Clone()
	if _, ok := next.AckObligations[ticketID]; !ok {
		if ticket, exists := next.Tickets[ticketID]; exists {
			ticket.Acked = true
			next.Tickets[ticketID] = ticket
			return next, true
		}
		return next, false
	}
	delete(next.AckObligations, ticketID)
	if ticket, exists := next.Tickets[ticketID]; exists {
		ticket.Acked = true
		next.Tickets[ticketID] = ticket
	}
	return next, true
}

func (s State) dropTicket(ticketID string) State {
	delete(s.Tickets, ticketID)
	s.Queue = slices.DeleteFunc(s.Queue, func(id string) bool { return id == ticketID })
	if s.InFlight == ticketID {
		s.InFlight = ""
	}
	return s
}

func applySerialIntegrationBase(state State, candidate mergetypes.CandidateTicket) mergetypes.CandidateTicket {
	branch, sha := latestIntegratedBase(state, candidate)
	if branch == "" || sha == "" {
		return candidate
	}
	candidate.BasedSource = branch
	candidate.BaseSHA = sha
	return candidate
}

func latestIntegratedBase(state State, candidate mergetypes.CandidateTicket) (string, string) {
	for i := len(state.History) - 1; i >= 0; i-- {
		history := state.History[i]
		if history.Status != mergetypes.TicketStatusCompleted ||
			history.MergeEpoch != candidate.MergeEpoch ||
			history.RunID != candidate.RunID ||
			history.MergeNodeAddr != candidate.MergeNodeAddr {
			continue
		}
		sha := defaultString(strings.TrimSpace(history.LatestTargetSHA), strings.TrimSpace(history.MergedCommitSHA))
		branch := strings.TrimSpace(history.TargetBranch)
		if sha != "" && branch != "" {
			return branch, sha
		}
	}
	return "", ""
}

func applyTerminalCandidate(candidate mergetypes.CandidateTicket, terminal *TerminalResult, cancelled bool, occurredAt int64) mergetypes.CandidateTicket {
	candidate.UpdatedAt = fromUnixNano(occurredAt)
	if terminal.TargetBranch != "" {
		candidate.TargetBranch = terminal.TargetBranch
	}
	if terminal.LatestTargetSHA != "" {
		candidate.LatestTargetSHA = terminal.LatestTargetSHA
	}
	if terminal.MergedCommitSHA != "" {
		candidate.MergedCommitSHA = terminal.MergedCommitSHA
	}
	if cancelled || terminal.Status == model.TaskStatusCanceled {
		candidate.Status = mergetypes.TicketStatusCancelled
		candidate.ErrorMessage = defaultString(strings.TrimSpace(terminal.FailureReport), "cancelled by run")
		return candidate
	}
	errMsg := terminalErrorMessage(terminal)
	if terminal.MergeStatus == string(runner.MergeStatusReworkSource) {
		candidate.Status = mergetypes.TicketStatusReworkRequired
		candidate.ErrorMessage = errMsg
		return candidate
	}
	if terminal.Status == model.TaskStatusSucceeded && errMsg == "" {
		candidate.Status = mergetypes.TicketStatusCompleted
		candidate.ErrorMessage = ""
		return candidate
	}
	candidate.Status = mergetypes.TicketStatusFailed
	candidate.ErrorMessage = defaultString(errMsg, "merge task failed")
	return candidate
}

func terminalErrorMessage(terminal *TerminalResult) string {
	for _, value := range []string{terminal.FailureReport, terminal.Error, terminal.GatekeeperFailure} {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func hasHistoryTicket(history []mergetypes.CandidateTicket, ticketID string) bool {
	for i := range history {
		if history[i].RequestID == ticketID {
			return true
		}
	}
	return false
}

func defaultTaskStatus(status, fallback model.TaskStatus) model.TaskStatus {
	if status != "" {
		return status
	}
	return fallback
}
