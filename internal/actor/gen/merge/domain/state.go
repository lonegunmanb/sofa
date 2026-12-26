// Package domain is the pure decision core of the generated MergeActor.
//
// It holds no locks, no clocks and no transport: every exported function is a
// total function over values, so the TLA+ model under verification/tla/generated
// and the production state machine share one semantics.
package domain

import (
	"maps"
	"slices"
	"strings"
	"time"

	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/model"
)

// noneValue is the control-projection sentinel for "unset".
const noneValue = "none"

// SubmissionState is the durable lifecycle of one merge ticket's nib task.
type SubmissionState string

// Durable task submission states persisted with a ticket.
const (
	SubmissionPending    SubmissionState = "PENDING"
	SubmissionSubmitting SubmissionState = "SUBMITTING"
	SubmissionSubmitted  SubmissionState = "SUBMITTED"
	SubmissionAdopted    SubmissionState = "ADOPTED"
	SubmissionRejected   SubmissionState = "REJECTED"
	SubmissionCancelled  SubmissionState = "CANCELLED"
)

// ArtifactPin is the merge actor's own durable artifact lock. It is persisted
// with the adopted terminal result before AckTaskTerminal is sent to nib.
type ArtifactPin struct {
	Holder     string              `json:"holder"`
	TaskID     string              `json:"task_id"`
	Generation uint64              `json:"generation"`
	Refs       []model.ArtifactRef `json:"refs,omitempty"`
	PinnedAt   int64               `json:"pinned_at,omitempty"`
}

// Clone returns a deep copy of the pin.
func (p ArtifactPin) Clone() ArtifactPin {
	p.Refs = slices.Clone(p.Refs)
	return p
}

func cloneArtifactPin(pin *ArtifactPin) *ArtifactPin {
	if pin == nil {
		return nil
	}
	out := pin.Clone()
	return &out
}

// TerminalResult is the adopted merge task result. It is reconstructed from the
// nib terminal receipt and the merge checkpoint blob.
type TerminalResult struct {
	TaskID             string           `json:"task_id,omitempty"`
	Generation         uint64           `json:"generation,omitempty"`
	Status             model.TaskStatus `json:"status,omitempty"`
	OutcomeDigest      string           `json:"outcome_digest,omitempty"`
	MergeStatus        string           `json:"merge_status,omitempty"`
	TargetBranch       string           `json:"target_branch,omitempty"`
	LatestTargetSHA    string           `json:"latest_target_sha,omitempty"`
	MergedCommitSHA    string           `json:"merged_commit_sha,omitempty"`
	CandidateBranch    string           `json:"candidate_branch,omitempty"`
	CandidateCommitSHA string           `json:"candidate_commit_sha,omitempty"`
	ConflictFiles      []string         `json:"conflict_files,omitempty"` //nolint:tmgocheck // persisted merge domain state field; optional and omitted when no conflict
	GatekeeperFailure  string           `json:"gatekeeper_failure,omitempty"`
	FailureReport      string           `json:"failure_report,omitempty"`
	Error              string           `json:"error,omitempty"`
	FinishedAt         int64            `json:"finished_at,omitempty"`
	AdoptedAt          int64            `json:"adopted_at,omitempty"`
}

// Clone returns a deep copy of the terminal result.
func (r TerminalResult) Clone() TerminalResult {
	r.ConflictFiles = slices.Clone(r.ConflictFiles)
	return r
}

func cloneTerminalResult(r *TerminalResult) *TerminalResult {
	if r == nil {
		return nil
	}
	out := r.Clone()
	return &out
}

// AckObligation is one adopted terminal receipt still owed an AckTaskTerminal.
// It survives after the ticket leaves the active map so a crash between adoption
// and acknowledgement retries the ACK without ever re-submitting the task.
type AckObligation struct {
	TicketID      string           `json:"ticket_id"`
	RunID         string           `json:"run_id"`
	TaskID        string           `json:"task_id"`
	Generation    uint64           `json:"generation"`
	Status        model.TaskStatus `json:"status"`
	AdoptedAt     int64            `json:"adopted_at,omitempty"`
	LastAttemptAt int64            `json:"last_attempt_at,omitempty"`
	Attempts      uint64           `json:"attempts,omitempty"`
	LastError     string           `json:"last_error,omitempty"`
}

// Adoption is the rich result an effect stages for one terminal adoption.
type Adoption struct {
	TaskID            string
	Generation        uint64
	CheckpointBlobKey string
	Terminal          *TerminalResult
	ArtifactPin       *ArtifactPin
	Cancelled         bool
}

// Ticket is one candidate branch tracked by the merge domain.
type Ticket struct {
	Candidate          mergetypes.CandidateTicket `json:"candidate"`
	TaskID             string                     `json:"task_id,omitempty"`
	TaskGeneration     uint64                     `json:"task_generation,omitempty"`
	TaskIssuedAt       int64                      `json:"task_issued_at,omitempty"`
	TaskControlVersion uint64                     `json:"task_control_version,omitempty"`
	SubmissionState    SubmissionState            `json:"submission_state,omitempty"`
	TaskStatus         model.TaskStatus           `json:"task_status,omitempty"`
	CheckpointBlobKey  string                     `json:"checkpoint_blob_key,omitempty"`
	Terminal           *TerminalResult            `json:"terminal,omitempty"`
	ArtifactPin        *ArtifactPin               `json:"artifact_pin,omitempty"`
	Acked              bool                       `json:"acked,omitempty"`
	CancelPending      bool                       `json:"cancel_pending,omitempty"`
	CancelRequested    bool                       `json:"cancel_requested,omitempty"`
	CancelReason       string                     `json:"cancel_reason,omitempty"`
	SubmitAttempts     uint64                     `json:"submit_attempts,omitempty"`
	PollAttempts       uint64                     `json:"poll_attempts,omitempty"`
	AdoptAttempts      uint64                     `json:"adopt_attempts,omitempty"`
	CancelAttempts     uint64                     `json:"cancel_attempts,omitempty"`
	LastError          string                     `json:"last_error,omitempty"`
}

// Clone returns a deep copy so a chained turn can never alias a snapshot.
func (t Ticket) Clone() Ticket {
	out := t
	out.Candidate = cloneCandidate(t.Candidate)
	out.Terminal = cloneTerminalResult(t.Terminal)
	out.ArtifactPin = cloneArtifactPin(t.ArtifactPin)
	return out
}

// Notice is one MergeCandidateNotification the actor still owes RunActor.
type Notice struct {
	RequestID       string
	RunID           string
	MergeNodeAddr   string
	SourceNodeAddr  string
	CandidateBranch string
	TargetBranch    string
	MergeEpoch      uint64
	SourceEpoch     uint64
	Result          runner.MergeCandidateResult
	ErrorMessage    string
	OccurredAt      int64
}

// Notification renders the wire notice, refreshed with the authoritative target
// tip of the given epoch. MergeActor owns LatestTargetSHA, so a notice published
// later still carries the newest same-epoch tip.
func (n Notice) Notification(latestTargetSHA string, latestTargetEpoch uint64) mergetypes.MergeCandidateNotification {
	notice := mergetypes.MergeCandidateNotification{
		RequestID:       n.RequestID,
		RunID:           n.RunID,
		MergeNodeAddr:   n.MergeNodeAddr,
		SourceNodeAddr:  n.SourceNodeAddr,
		CandidateBranch: n.CandidateBranch,
		TargetBranch:    n.TargetBranch,
		MergeEpoch:      n.MergeEpoch,
		SourceEpoch:     n.SourceEpoch,
		Result:          n.Result,
		ErrorMessage:    n.ErrorMessage,
	}
	if n.OccurredAt != 0 {
		notice.OccurredAt = time.Unix(0, n.OccurredAt).UTC()
	}
	if notice.Result.Status == runner.MergeStatusSucceeded &&
		strings.TrimSpace(latestTargetSHA) != "" && notice.MergeEpoch == latestTargetEpoch {
		notice.Result.LatestTargetSHA = latestTargetSHA
	}
	return notice
}

// State is the rich persisted merge domain.
type State struct {
	RepoURL                 string                       `json:"repo_url,omitempty"`
	TargetBranch            string                       `json:"target_branch,omitempty"`
	LatestTargetSHA         string                       `json:"latest_target_sha,omitempty"`
	LatestTargetEpoch       uint64                       `json:"latest_target_epoch,omitempty"`
	Tickets                 map[string]Ticket            `json:"tickets,omitempty"`
	Queue                   []string                     `json:"queue,omitempty"`
	InFlight                string                       `json:"in_flight,omitempty"`
	History                 []mergetypes.CandidateTicket `json:"history,omitempty"`
	Notices                 []Notice                     `json:"notices,omitempty"`
	RegisteredMergeBranches map[string]bool              `json:"registered_merge_branches,omitempty"`
	AckObligations          map[string]AckObligation     `json:"ack_obligations,omitempty"`
	ArtifactPins            map[string]ArtifactPin       `json:"artifact_pins,omitempty"`
}

// Clone returns a deep copy of the domain.
func (s State) Clone() State {
	out := s
	out.Tickets = make(map[string]Ticket, len(s.Tickets))
	for k, v := range s.Tickets {
		out.Tickets[k] = v.Clone()
	}
	out.Queue = slices.Clone(s.Queue)
	out.History = make([]mergetypes.CandidateTicket, len(s.History))
	for i := range s.History {
		out.History[i] = cloneCandidate(s.History[i])
	}
	out.Notices = cloneNotices(s.Notices)
	out.RegisteredMergeBranches = maps.Clone(s.RegisteredMergeBranches)
	if out.RegisteredMergeBranches == nil {
		out.RegisteredMergeBranches = make(map[string]bool)
	}
	out.AckObligations = maps.Clone(s.AckObligations)
	if out.AckObligations == nil {
		out.AckObligations = make(map[string]AckObligation)
	}
	out.ArtifactPins = make(map[string]ArtifactPin, len(s.ArtifactPins))
	for k, v := range s.ArtifactPins {
		pin := v
		pin.Refs = slices.Clone(v.Refs)
		out.ArtifactPins[k] = pin
	}
	return out
}

// Ticket returns the tracked ticket with the given id.
func (s State) Ticket(ticketID string) (Ticket, bool) {
	t, ok := s.Tickets[ticketID]
	return t, ok
}

// Notice returns the undelivered notice of one ticket, newest first.
func (s State) Notice(ticketID string) (Notice, bool) {
	for i := len(s.Notices) - 1; i >= 0; i-- {
		if s.Notices[i].RequestID == ticketID {
			return s.Notices[i], true
		}
	}
	return Notice{}, false
}

// NoticeFor returns the notice owed for ticketID, reconstructing it from the
// terminal history when the retained ring no longer holds it. Cancelled tickets
// never owe a notice.
func (s State) NoticeFor(ticketID string) (Notice, bool) {
	if notice, ok := s.Notice(ticketID); ok {
		return notice, true
	}
	for i := len(s.History) - 1; i >= 0; i-- {
		h := s.History[i]
		if h.RequestID != ticketID {
			continue
		}
		switch h.Status {
		case mergetypes.TicketStatusCompleted, mergetypes.TicketStatusReworkRequired, mergetypes.TicketStatusFailed:
			occurredAt := int64(0)
			if !h.UpdatedAt.IsZero() {
				occurredAt = h.UpdatedAt.UnixNano()
			}
			return noticeForCandidate(h, h.ErrorMessage, occurredAt), true
		default:
			return Notice{}, false
		}
	}
	return Notice{}, false
}

// EnsureNotice records the reconstructed notice of a terminal ticket when the
// retained ring no longer holds it. It is idempotent and reports whether the
// domain changed.
func (s State) EnsureNotice(ticketID string) (State, bool) {
	if _, ok := s.Notice(ticketID); ok {
		return s, false
	}
	notice, ok := s.NoticeFor(ticketID)
	if !ok {
		return s, false
	}
	next := s.Clone()
	next = next.appendNoticeValue(notice)
	return next, true
}

// PendingCount reports how many tickets are still queued or in flight.
func (s State) PendingCount() int {
	return len(s.Queue) + boolToInt(strings.TrimSpace(s.InFlight) != "" && s.InFlight != noneValue)
}

// Project builds the operator-facing snapshot of the merge domain.
func (s State) Project() mergetypes.GetMergeStateResp {
	resp := mergetypes.GetMergeStateResp{
		RepoURL:         s.RepoURL,
		TargetBranch:    s.TargetBranch,
		LatestTargetSHA: s.LatestTargetSHA,
		Queue:           make([]mergetypes.CandidateTicket, 0, len(s.Queue)),
		History:         make([]mergetypes.CandidateTicket, 0, len(s.History)),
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

// PendingAckTicketIDs returns the durable ack obligations in deterministic
// order so recovery rebuilds the generated PendingAcks set exactly.
func (s State) PendingAckTicketIDs() []string {
	ids := make([]string, 0, len(s.AckObligations))
	for id := range s.AckObligations {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// LatestEpoch returns the newest merge epoch proven by either the domain or the
// control projection.
func (s State) LatestEpoch(ctrlEpoch uint64) uint64 {
	if s.LatestTargetEpoch > ctrlEpoch {
		return s.LatestTargetEpoch
	}
	return ctrlEpoch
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

// BranchRegKey identifies one registered (run, merge node, epoch) managed branch.
func BranchRegKey(runID, mergeNodeAddr string, epoch uint64) string {
	return runID + "|" + mergeNodeAddr + "|" + utoa(epoch)
}

func cloneCandidate(t mergetypes.CandidateTicket) mergetypes.CandidateTicket {
	out := t
	out.RunOverrides = maps.Clone(t.RunOverrides)
	out.RequiredEnvKeys = slices.Clone(t.RequiredEnvKeys)
	out.TokenRef = clonePtr(t.TokenRef)
	out.SSHKeyRef = clonePtr(t.SSHKeyRef)
	out.Auth.TokenRef = clonePtr(t.Auth.TokenRef)
	out.Auth.SSHKeyRef = clonePtr(t.Auth.SSHKeyRef)
	out.Gatekeepers = slices.Clone(t.Gatekeepers)
	out.AllocatedDevices = slices.Clone(t.AllocatedDevices)
	out.Tolerations = slices.Clone(t.Tolerations)
	return out
}

func cloneNotices(in []Notice) []Notice {
	if in == nil {
		return nil
	}
	out := make([]Notice, len(in))
	for i, n := range in {
		n.Result.ConflictFiles = slices.Clone(n.Result.ConflictFiles)
		if n.Result.GatekeeperFailure != nil {
			gf := *n.Result.GatekeeperFailure
			gf.Command = slices.Clone(gf.Command)
			gf.DirtyFiles = slices.Clone(gf.DirtyFiles)
			n.Result.GatekeeperFailure = &gf
		}
		out[i] = n
	}
	return out
}

func clonePtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func fromUnixNano(nanos int64) time.Time {
	return time.Unix(0, nanos).UTC()
}

func defaultString(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
