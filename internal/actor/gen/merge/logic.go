package merge

import (
	"errors"
	"strings"
	"sync"
	"time"

	mergedomain "github.com/lonegunmanb/sofa/internal/actor/gen/merge/domain"
	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/nib/actorrt"
)

// MergeDomain is the rich persisted decision core of the generated actor. It is
// the same value the pure internal/actor/gen/merge/domain package reasons about,
// so the generated turn never has to know about tickets or leases.
type MergeDomain = mergedomain.State

// ActorType is the Dapr actor type served by the generated state machine. It has
// to match the //sofa:actor directive in contracts/actors/merge_spec.go, because
// the shared protocol DTOs and every host keep addressing "MergeActor".
const ActorType = "MergeActor"

// Reminder names. They have to match the reminder clauses of the specification:
// a reminder named differently here would never resume its action.
const (
	DefaultSlotRetryReminderName         = "merge-slot-retry"
	DefaultAckRetryReminderName          = "merge-ack-retry"
	DefaultClaimReleaseRetryReminderName = "merge-claim-release-retry"
)

// DefaultSlotRetryInterval paces a saturated worker slot retry.
const DefaultSlotRetryInterval = time.Second

// noneValue is the sentinel the control projection uses for "unset". It must
// never enter a durable set or map value.
const noneValue = "none"

// Config is the runtime configuration specialised to this actor's states.
type Config = actorrt.Config[MergeCtrl, MergeDomain]

// NewMergeDomain returns an empty merge domain.
func NewMergeDomain() MergeDomain {
	return mergedomain.NewState()
}

var (
	// ErrNilRequest rejects an empty request on a facade that needs one.
	ErrNilRequest = errors.New("merge: request is nil")
	// ErrStagedTicketMissing means the admit facade never staged the rich ticket
	// the generated turn was asked to queue. That is a programming error, so it
	// surfaces instead of silently queueing empty coordinates.
	ErrStagedTicketMissing = errors.New("merge: staged ticket missing for AdmitTicket")
)

// MergeLogic is the hand-written decision boundary of the generated actor. Every
// mutation delegates the real bookkeeping to the pure domain package and then
// maps the domain verdict onto the generated outcome enum, which is what makes
// the TLA+ model and production share one semantics.
//
// The staging table carries the values the frozen request DTOs cannot: their
// fields are part of the TLA+ model, so a rich CandidateTicket or a worker report
// is staged there by the facade and consumed inside the very same turn.
type MergeLogic struct {
	now  func() int64
	held *staging
}

var _ MergeDomainLogic = (*MergeLogic)(nil)

// NewMergeLogic returns the production logic wired to the wall clock.
func NewMergeLogic(st *staging) *MergeLogic {
	return NewMergeLogicWithClock(st, nil)
}

// NewMergeLogicWithClock returns logic with an injected clock so tests stay
// deterministic.
func NewMergeLogicWithClock(st *staging, now func() int64) *MergeLogic {
	if st == nil {
		st = newStaging()
	}
	if now == nil {
		now = func() int64 { return time.Now().UnixNano() }
	}
	return &MergeLogic{now: now, held: st}
}

// IsActorDomainLogic marks the type as generated-actor domain logic.
func (l *MergeLogic) IsActorDomainLogic() {}

func (l *MergeLogic) clock() int64 {
	if l == nil || l.now == nil {
		return 0
	}
	return l.now()
}

// ClassifyEnqueue admits the staged ticket and reports whether it was queued.
func (l *MergeLogic) ClassifyEnqueue(ctrl MergeCtrl, dom MergeDomain, req AdmitTicketRequest) (MergeDomain, MergeEnqueueOutcome, *AdmitTicketAck, error) {
	stage, ok := l.held.takeAdmit(req.TicketID)
	if !ok {
		return dom, MergeEnqueueAccepted, nil, ErrStagedTicketMissing
	}
	next, admitted := dom.Admit(req.TicketID, stage.candidate, req.ClaimKey, stage.preRegistered)
	if !admitted {
		return next, MergeEnqueueRejected, &AdmitTicketAck{Queued: false}, nil
	}
	return next, MergeEnqueueAccepted, &AdmitTicketAck{Queued: true}, nil
}

// PrepFault records the claim-preparation failure of the queue head.
func (l *MergeLogic) PrepFault(ctrl MergeCtrl, dom MergeDomain, req TryDispatchRequest) (MergeDomain, *TryDispatchAck, error) {
	ticketID, ok := headTicket(ctrl)
	if !ok {
		return dom, &TryDispatchAck{}, nil
	}
	errMsg := l.held.takePrepFault(ticketID)
	next, _ := dom.PrepFailed(ticketID, errMsg, l.clock())
	return next, &TryDispatchAck{}, nil
}

// CommitClaimed stores the granted lease on the queue head and promotes it to the
// in-flight ticket.
func (l *MergeLogic) CommitClaimed(ctrl MergeCtrl, dom MergeDomain, req TryDispatchRequest) (MergeDomain, *TryDispatchAck, error) {
	ticketID, ok := headTicket(ctrl)
	if !ok {
		return dom, &TryDispatchAck{}, nil
	}
	staged, ok := l.held.peekClaim(ticketID)
	claim := mergedomain.Claim{
		LeaseID:   staged.leaseID,
		LeaseKey:  staged.leaseKey,
		ProcessID: staged.processID,
		AppID:     staged.appID,
		Devices:   staged.devices,
		Attempt:   staged.attempt,
	}
	if !ok {
		// A restart between the grant and the commit loses only the in-memory
		// grant: the deterministic lease key still names the lease the registry
		// handed out, so the ticket is committed under that key.
		claim.LeaseKey = strings.TrimSpace(ctrl.TicketClaims[ticketID])
	}
	next, committed := dom.Claimed(ticketID, claim, l.clock())
	if !committed {
		return next, &TryDispatchAck{}, nil
	}
	return next, &TryDispatchAck{Dispatched: true}, nil
}

// BeginClaim persists the first IssuedAt of the queue head's current
// acquisition key before ClaimSlot crosses the actor boundary. A retried or
// dropped claim then reuses that timestamp instead of extending the registry's
// immutable first-admission deadline.
func (l *MergeLogic) BeginClaim(ctrl MergeCtrl, dom MergeDomain, req TryDispatchRequest) (MergeDomain, *TryDispatchAck, error) {
	ticketID, ok := headTicket(ctrl)
	if !ok {
		return dom, &TryDispatchAck{}, nil
	}
	next, _ := dom.BeginClaim(ticketID, strings.TrimSpace(ctrl.TicketClaims[ticketID]), l.clock())
	return next, &TryDispatchAck{}, nil
}

// RequeueAfterLaunchReject returns the rejected ticket to the head of the queue
// so the next dispatch claims it again.
func (l *MergeLogic) RequeueAfterLaunchReject(ctrl MergeCtrl, dom MergeDomain, req LaunchClaimedRequest) (MergeDomain, *LaunchClaimedAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &LaunchClaimedAck{}, nil
	}
	errMsg := l.held.takeLaunchFault(ticketID)
	next, _ := dom.RequeuedAfterLaunchReject(ticketID, strings.TrimSpace(ctrl.InFlightClaim), errMsg, l.clock())
	return next, &LaunchClaimedAck{Launched: false}, nil
}

// FailDispatcherUnavailable records a launch that found no worker dispatcher.
func (l *MergeLogic) FailDispatcherUnavailable(ctrl MergeCtrl, dom MergeDomain, req LaunchClaimedRequest) (MergeDomain, *LaunchClaimedAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &LaunchClaimedAck{}, nil
	}
	next, _ := dom.FailDispatcherUnavailable(ticketID, l.clock())
	return next, &LaunchClaimedAck{Launched: false}, nil
}

// ClassifyReport applies one worker outcome and reports whether it settled the
// in-flight ticket.
func (l *MergeLogic) ClassifyReport(ctrl MergeCtrl, dom MergeDomain, req ReportOutcomeRequest) (MergeDomain, MergeReportOutcome, *ReportOutcomeAck, error) {
	report, ok := l.held.takeReport(req.TicketID)
	if !ok {
		return dom, MergeReportStale, &ReportOutcomeAck{Accepted: false}, nil
	}
	next, settled := dom.Settled(req.TicketID, mergedomain.Report{
		Aborted:    report.Aborted,
		ErrMessage: report.ErrMessage,
		Result:     report.Result,
	}, l.clock())
	if !settled {
		return next, MergeReportStale, &ReportOutcomeAck{Accepted: false}, nil
	}
	l.held.forget(req.TicketID)
	return next, MergeReportSettled, &ReportOutcomeAck{Accepted: !report.Aborted}, nil
}

// ClassifyCancel cancels one queued or in-flight ticket.
func (l *MergeLogic) ClassifyCancel(ctrl MergeCtrl, dom MergeDomain, req CancelTicketRequest) (MergeDomain, MergeCancelOutcome, *CancelTicketAck, error) {
	next, _, inFlight, ok := dom.Cancelled(req.TicketID, req.Reason, l.clock())
	switch {
	case !ok:
		return next, MergeCancelAbsent, &CancelTicketAck{}, nil
	case inFlight:
		l.held.forget(req.TicketID)
		return next, MergeCancelInFlight, &CancelTicketAck{CancelledInFlight: true}, nil
	default:
		l.held.forget(req.TicketID)
		return next, MergeCancelQueued, &CancelTicketAck{CancelledPending: true}, nil
	}
}

// ClassifyWorkerDead requeues the in-flight ticket whose worker was reported dead.
func (l *MergeLogic) ClassifyWorkerDead(ctrl MergeCtrl, dom MergeDomain, req WorkerDeadTicketRequest) (MergeDomain, MergeWorkerDeadOutcome, *WorkerDeadTicketAck, error) {
	next, _, requeued := dom.WorkerDead(req.TicketID, l.held.takeWorkerDead(req.TicketID), l.clock())
	if !requeued {
		return next, MergeWorkerDeadIgnored, &WorkerDeadTicketAck{}, nil
	}
	l.held.forget(req.TicketID)
	return next, MergeWorkerDeadRequeued, &WorkerDeadTicketAck{Requeued: true}, nil
}

// QueryProjectState projects the persisted merge state for operators.
func (l *MergeLogic) QueryProjectState(ctrl MergeCtrl, dom MergeDomain, req GetStateRequest) (GetStateResponse, error) {
	resp := GetStateResponse{
		QueuedTickets:   append([]string(nil), ctrl.Queue...),
		InFlight:        ctrl.InFlight,
		InFlightClaim:   ctrl.InFlightClaim,
		DispatchPhase:   ctrl.DispatchPhase,
		PendingReleases: append([]string(nil), ctrl.PendingReleases...),
		LatestEpoch:     ctrl.LatestEpoch,
	}
	return resp, nil
}

func headTicket(ctrl MergeCtrl) (string, bool) {
	if len(ctrl.Queue) == 0 {
		return "", false
	}
	id := strings.TrimSpace(ctrl.Queue[0])
	if id == "" || id == noneValue {
		return "", false
	}
	return id, true
}

func inFlightTicket(ctrl MergeCtrl) string {
	id := strings.TrimSpace(ctrl.InFlight)
	if id == "" || id == noneValue {
		return ""
	}
	return id
}

// ---------------------------------------------------------------------------
// staging
// ---------------------------------------------------------------------------

// staging is the concurrency-safe transient hand-off table between the facades,
// the effects adapter and the pure domain logic. It deliberately lives in this
// outer package: the domain stays lock-free and value-only, which is exactly what
// cmd/hookspurity enforces.
type staging struct {
	mu sync.Mutex

	admits   map[string]admitStage
	claims   map[string]registryClaim
	prepFail map[string]string
	launch   map[string]string
	reports  map[string]daemon.MergeOutcomeReport
	dead     map[string]string
}

// registryClaim is one granted registry lease plus everything the launch stage
// needs to rebuild the worker request.
type registryClaim struct {
	leaseID          string
	leaseKey         string
	processID        string
	appID            string
	devices          []string
	allocatedDevices []sandboxspec.AllocatedDevice
	attempt          uint64
	resolvedEnv      map[string]string
	secretKeys       []string
}

func newStaging() *staging {
	return &staging{
		admits:   make(map[string]admitStage),
		claims:   make(map[string]registryClaim),
		prepFail: make(map[string]string),
		launch:   make(map[string]string),
		reports:  make(map[string]daemon.MergeOutcomeReport),
		dead:     make(map[string]string),
	}
}

// admitStage is the rich ticket handed to AdmitTicket plus the branch ownership
// fact the frozen request DTO cannot carry.
type admitStage struct {
	candidate     mergetypes.CandidateTicket
	preRegistered bool
}

func (s *staging) stageAdmit(ticketID string, candidate mergetypes.CandidateTicket, preRegistered bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.admits[ticketID] = admitStage{candidate: candidate, preRegistered: preRegistered}
}

func (s *staging) takeAdmit(ticketID string) (admitStage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stage, ok := s.admits[ticketID]
	delete(s.admits, ticketID)
	return stage, ok
}

func (s *staging) stageClaim(ticketID string, claim registryClaim) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claims[ticketID] = claim
}

func (s *staging) peekClaim(ticketID string) (registryClaim, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	claim, ok := s.claims[ticketID]
	return claim, ok
}

func (s *staging) forgetByLeaseKey(leaseKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ticketID, claim := range s.claims {
		if claim.leaseKey == leaseKey {
			delete(s.claims, ticketID)
		}
	}
}

// forget drops every transient record of a ticket that no longer needs one.
func (s *staging) forget(ticketID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.claims, ticketID)
	delete(s.prepFail, ticketID)
	delete(s.launch, ticketID)
	delete(s.reports, ticketID)
	delete(s.dead, ticketID)
}

func (s *staging) stagePrepFault(ticketID, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prepFail[ticketID] = errMsg
}

func (s *staging) takePrepFault(ticketID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	errMsg, ok := s.prepFail[ticketID]
	if ok {
		delete(s.prepFail, ticketID)
	}
	return errMsg
}

func (s *staging) stageLaunchFault(ticketID, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.launch[ticketID] = errMsg
}

func (s *staging) takeLaunchFault(ticketID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	errMsg, ok := s.launch[ticketID]
	if ok {
		delete(s.launch, ticketID)
	}
	return errMsg
}

func (s *staging) stageReport(report daemon.MergeOutcomeReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reports[report.RequestID] = report
}

func (s *staging) takeReport(ticketID string) (daemon.MergeOutcomeReport, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	report, ok := s.reports[ticketID]
	delete(s.reports, ticketID)
	return report, ok
}

func (s *staging) stageWorkerDead(ticketID, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dead[ticketID] = reason
}

func (s *staging) takeWorkerDead(ticketID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	reason, ok := s.dead[ticketID]
	if ok {
		delete(s.dead, ticketID)
	}
	return reason
}
