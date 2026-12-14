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
)

// noneValue is the control-projection sentinel for "unset". It must never be
// shadowed by a real claim key, because the durable release queue treats it as a
// no-op.
const noneValue = "none"

// Claim is the registry grant that turns a queued ticket into the in-flight one.
type Claim struct {
	LeaseID    string
	LeaseKey   string
	ProcessID  string
	AppID      string
	Devices    []string
	Attempt    uint64
	OccurredAt int64
}

// ClaimIssuance is the durable identity of one acquisition attempt. Root is the
// stable control token a ticket was admitted under; Key is the exact acquisition
// key of the current attempt (Root plus any retry suffix), Seq is the bounded
// retry sequence, and IssuedAt is the first issuance bound to Key. GrantedKey is
// the exact key the registry granted for this attempt once it is committed.
type ClaimIssuance struct {
	Root       string
	Key        string
	Seq        uint64
	IssuedAt   int64
	GrantedKey string
}

// Report is the pure projection of one worker outcome report.
type Report struct {
	Aborted    bool
	ErrMessage string
	Result     runner.MergeCandidateResult
}

// Ticket is one candidate branch tracked by the merge domain.
type Ticket struct {
	Candidate mergetypes.CandidateTicket
	// ClaimRoot is the stable control token a ticket was admitted under. The
	// control projection keeps this token in ctrl.TicketClaims so a lost or
	// retried acquisition can always be found again from durable domain state.
	ClaimRoot string
	// ClaimKey is the exact registry claim key the current attempt owns. It is
	// Root for the first attempt and Root+"/retry" (then a longer deterministic
	// suffix) after a launch rejection. It is the only key ClaimSlot may send.
	ClaimKey string
	// ClaimSeq is the bounded retry sequence of the current acquisition. It is
	// persisted with the key so a restart can never mistake a retry for the first
	// attempt, and it advances only when a genuinely new key is allocated.
	ClaimSeq uint64
	// ClaimIssuedAt is the first IssuedAt bound to ClaimKey. It is persisted by
	// BeginClaim before the ClaimSlot RPC leaves the producer, so a dropped or
	// retried request keeps the same immutable deadline and a restart cannot
	// launder it into a fresh admission. RequeuedAfterLaunchReject clears it when
	// the ticket moves to a genuinely new acquisition key.
	ClaimIssuedAt int64
	// ClaimGrantedKey is the exact key the registry granted for the current or
	// most recent attempt. Settlement and cancellation resolve their release
	// through this field, so a stale control-projection token can never release a
	// different retry lease.
	ClaimGrantedKey string
}

// Issuance returns the durable claim identity of this ticket, if it has begun an
// acquisition.
func (t Ticket) Issuance() (ClaimIssuance, bool) {
	root := t.ClaimRoot
	if root == "" {
		root = t.ClaimKey
	}
	key := t.ClaimKey
	if key == "" {
		key = root
	}
	if key == "" {
		return ClaimIssuance{}, false
	}
	return ClaimIssuance{
		Root:       root,
		Key:        key,
		Seq:        t.ClaimSeq,
		IssuedAt:   t.ClaimIssuedAt,
		GrantedKey: t.ClaimGrantedKey,
	}, true
}

// ReleaseKey returns the exact key a settlement or cancellation has to release.
// It prefers the granted key, falls back to the lease key recorded on the
// candidate (which survives a restart before the grant is mirrored), and only
// then to the current acquisition key.
func (t Ticket) ReleaseKey() string {
	if key := strings.TrimSpace(t.ClaimGrantedKey); key != "" && key != noneValue {
		return key
	}
	if key := strings.TrimSpace(t.Candidate.LeaseKey); key != "" && key != noneValue {
		return key
	}
	if key := strings.TrimSpace(t.ClaimKey); key != "" && key != noneValue {
		return key
	}
	return strings.TrimSpace(t.ClaimRoot)
}

// Clone returns a deep copy so a chained turn can never alias a snapshot.
func (t Ticket) Clone() Ticket {
	out := t
	out.Candidate = cloneCandidate(t.Candidate)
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
// later still carries the tip the consumer must check out.
func (n Notice) Notification(latestTargetSHA string, latestTargetEpoch uint64) mergetypes.MergeCandidateNotification {
	result := n.Result
	if n.TargetBranch != "" {
		result.TargetBranch = n.TargetBranch
	}
	if result.Status == runner.MergeStatusSucceeded && n.MergeEpoch == latestTargetEpoch && latestTargetSHA != "" {
		result.LatestTargetSHA = latestTargetSHA
	}
	return mergetypes.MergeCandidateNotification{
		RequestID:       n.RequestID,
		RunID:           n.RunID,
		MergeNodeAddr:   n.MergeNodeAddr,
		MergeEpoch:      n.MergeEpoch,
		SourceNodeAddr:  n.SourceNodeAddr,
		SourceEpoch:     n.SourceEpoch,
		CandidateBranch: n.CandidateBranch,
		TargetBranch:    result.TargetBranch,
		Result:          result,
		ErrorMessage:    n.ErrorMessage,
		OccurredAt:      time.Unix(0, n.OccurredAt).UTC(),
	}
}

// maxRetainedNotices bounds the undelivered notice ring. Durable outbox rows are
// acknowledged in publication order, so a notice older than this window can only
// belong to a row that was already settled.
const maxRetainedNotices = 64

// State is the persisted merge domain: the rich tickets, the delivered-target
// tip and the durable notices still owed to RunActor.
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
}

// NewState returns an empty merge domain.
func NewState() State {
	return State{
		Tickets:                 make(map[string]Ticket),
		Queue:                   make([]string, 0),
		RegisteredMergeBranches: make(map[string]bool),
	}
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
	out.Notices = slices.Clone(s.Notices)
	out.RegisteredMergeBranches = maps.Clone(s.RegisteredMergeBranches)
	if out.RegisteredMergeBranches == nil {
		out.RegisteredMergeBranches = make(map[string]bool)
	}
	return out
}

// Ticket returns the tracked ticket with the given id.
func (s State) Ticket(ticketID string) (Ticket, bool) {
	t, ok := s.Tickets[ticketID]
	return t, ok
}

// TicketByClaimKey returns the tracked ticket that owns claimKey.
func (s State) TicketByClaimKey(claimKey string) (Ticket, bool) {
	claimKey = strings.TrimSpace(claimKey)
	if claimKey == "" || claimKey == noneValue {
		return Ticket{}, false
	}
	for _, id := range s.queueOrder() {
		if t, ok := s.Tickets[id]; ok && t.ownsClaim(claimKey) {
			return t, true
		}
	}
	for _, id := range slices.Sorted(maps.Keys(s.Tickets)) {
		if t := s.Tickets[id]; t.ownsClaim(claimKey) {
			return t, true
		}
	}
	return Ticket{}, false
}

// ReleaseKeyForTicket resolves the exact registry key a release obligation for
// ticketID must target. Live tickets prefer the acquired grant; terminal history
// keeps the same LeaseKey after the ticket leaves the tracked map, so a retry
// lease is never released under its stale base key.
func (s State) ReleaseKeyForTicket(ticketID string) (string, bool) {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" || ticketID == noneValue {
		return "", false
	}
	if t, ok := s.Tickets[ticketID]; ok {
		if key := t.ReleaseKey(); key != "" {
			return key, true
		}
	}
	for i := len(s.History) - 1; i >= 0; i-- {
		row := s.History[i]
		if row.RequestID != ticketID {
			continue
		}
		if key := strings.TrimSpace(row.LeaseKey); key != "" && key != noneValue {
			return key, true
		}
		return "", false
	}
	return "", false
}

func (t Ticket) ownsClaim(key string) bool {
	return t.ClaimKey == key || t.ClaimRoot == key || t.ClaimGrantedKey == key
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
	next.appendNoticeValue(notice)
	return next, true
}

func (s State) queueOrder() []string {
	out := make([]string, 0, len(s.Queue)+1)
	if s.InFlight != "" {
		out = append(out, s.InFlight)
	}
	return append(out, s.Queue...)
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

func clonePtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
