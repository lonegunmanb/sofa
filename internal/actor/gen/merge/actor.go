package merge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/google/uuid"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	mergedomain "github.com/lonegunmanb/sofa/internal/actor/merge/domain"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// claimReleaseRetryInterval paces the durable retained-release sweep, kept far
// shorter than the registry pending-claim TTL and far longer than the immediate
// release burst inside one sweep step.
const claimReleaseRetryInterval = 2 * time.Second

// Options carries the injected boundaries of the generated MergeActor.
//
// The names and types intentionally match the legacy internal/actor/merge.Options
// so every existing host can be cut over by changing only the constructor.
type Options struct {
	ClientProvider    func() daprclient.Client
	ConfigResolver    mergetypes.ConfigResolver
	SlotManager       mergetypes.SlotManager
	WorkerDispatcher  mergetypes.MergeWorkerDispatcher
	RunNotifier       mergetypes.RunMergeNotifier
	ReminderScheduler mergetypes.ReminderScheduler
	BlobStore         blob.Store
	Clock             func() time.Time
	SlotRetryInterval time.Duration
	ReminderName      string
	RelayPublisher    relay.Publisher
	// BaseContext supplies the context the effect boundary runs under. The frozen
	// generated effect signatures carry no context, so hosts that need request
	// scoping (cancellation, deadlines, tracing) inject one here.
	BaseContext func() context.Context
}

// NewMergeActor constructs the generated MergeActor state machine with the same
// defaults and optional boundary overrides the legacy actor accepted.
func NewMergeActor(opts Options) *MergeActor {
	interval := opts.SlotRetryInterval
	if interval <= 0 {
		interval = DefaultSlotRetryInterval
	}
	remName := strings.TrimSpace(opts.ReminderName)
	if remName == "" {
		remName = DefaultSlotRetryReminderName
	}
	clock := opts.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}

	a := &MergeActor{}
	deps := &mergeEffects{
		actor:             a,
		held:              newStaging(),
		clientProvider:    opts.ClientProvider,
		configResolver:    opts.ConfigResolver,
		slotManager:       opts.SlotManager,
		workerDispatcher:  opts.WorkerDispatcher,
		runNotifier:       opts.RunNotifier,
		reminderScheduler: opts.ReminderScheduler,
		blobStore:         opts.BlobStore,
		clock:             clock,
		slotRetryInterval: interval,
		slotReminderName:  remName,
		relayPublisher:    opts.RelayPublisher,
		baseContext:       opts.BaseContext,
	}
	if deps.clientProvider != nil {
		if deps.configResolver == nil {
			deps.configResolver = &daprConfigResolver{clientProvider: deps.clientProvider}
		}
		if deps.slotManager == nil {
			deps.slotManager = &daprSlotManager{clientProvider: deps.clientProvider}
		}
		if deps.workerDispatcher == nil {
			deps.workerDispatcher = &daprMergeWorkerDispatcher{clientProvider: deps.clientProvider}
		}
		if deps.runNotifier == nil {
			deps.runNotifier = &daprRunMergeNotifier{clientProvider: deps.clientProvider}
		}
		if deps.reminderScheduler == nil {
			deps.reminderScheduler = &daprReminderScheduler{clientProvider: deps.clientProvider}
		}
	}

	a.logic = NewMergeLogicWithClock(deps.held, func() int64 { return clock().UnixNano() })
	a.fx = deps

	cfg := Config{
		ActorType:         ActorType,
		Boundary:          protocol.BoundaryMergeToRun,
		AckReminderName:   DefaultAckRetryReminderName,
		AckRetryPeriod:    protocol.DefaultOutboxRetryPeriod,
		ActorIDFunc:       a.ID,
		RelayPublisher:    deps.relayPublisher,
		HasDaprClient:     deps.clientProvider != nil,
		TransformOutgoing: deps.transformOutgoing,
		Fallback:          actorrt.FallbackHandler{DeliverOutbox: deps.deliverOutbox},
	}
	if deps.reminderScheduler != nil {
		cfg.ReminderScheduler = &reminderAdapter{deps: deps, inner: deps.reminderScheduler}
	}
	a.rt = actorrt.NewRuntime[MergeCtrl, MergeDomain]("", cfg)
	return a
}

// SetStateManager binds state persistence to daprhost.NewActorStateManager when a
// Dapr client is available, while preserving direct StateManagerContext injection
// in unit tests.
func (a *MergeActor) SetStateManager(sm actor.StateManagerContext) {
	if deps := a.deps(); deps != nil && deps.clientProvider != nil {
		if c := deps.clientProvider(); c != nil {
			if bound := daprhost.NewActorStateManager(a.Type(), a.ID(), c); bound != nil {
				a.ServerImplBaseCtx.SetStateManager(bound)
				return
			}
		}
	}
	a.ServerImplBaseCtx.SetStateManager(sm)
}

// deps exposes the injected boundary of this instance. It is what lets the
// hand-written facades live next to the generated state machine without touching
// the generated struct.
func (a *MergeActor) deps() *mergeEffects {
	if a == nil {
		return nil
	}
	if deps, ok := a.fx.(*mergeEffects); ok {
		return deps
	}
	return nil
}

func (a *MergeActor) effectiveActorID() string {
	if a == nil {
		return ""
	}
	return strings.TrimSpace(a.ID())
}

func (a *MergeActor) isAsyncMode() bool {
	deps := a.deps()
	return deps != nil && deps.relayPublisher != nil
}

func (a *MergeActor) baseContext() context.Context {
	if a == nil {
		return context.Background()
	}
	deps := a.deps()
	if deps != nil && deps.baseContext != nil {
		if ctx := deps.baseContext(); ctx != nil {
			return ctx
		}
	}
	return context.Background()
}

// snapshot reads the persisted control projection and a deep copy of the domain.
func (a *MergeActor) snapshot(ctx context.Context) (MergeCtrl, MergeDomain, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	env, err := a.loadEnvelope(ctx)
	if err != nil {
		return MergeCtrl{}, MergeDomain{}, err
	}
	ctrl := env.Control
	if ctrl.DispatchPhase == "" {
		ctrl = defaultMergeCtrl()
	}
	dom, cloneErr := actorrt.CloneDomain(env.Domain)
	if cloneErr != nil {
		return MergeCtrl{}, MergeDomain{}, cloneErr
	}
	if dom.Tickets == nil {
		dom = NewMergeDomain()
	}
	return ctrl, dom, nil
}

// EnqueueCandidate idempotently enqueues a candidate branch by (run, merge node,
// source node, source epoch) and returns as soon as the ticket is durable.
func (a *MergeActor) EnqueueCandidate(ctx context.Context, req *mergetypes.EnqueueCandidateReq) (*mergetypes.EnqueueCandidateResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	params, err := a.normalizeEnqueueCandidate(req)
	if err != nil {
		return nil, err
	}
	deps := a.deps()
	if deps == nil {
		return nil, errors.New("merge: actor is not initialised")
	}
	_, dom, err := a.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if existing, ok := findActiveOrTerminalTicket(dom, params.runID, params.mergeAddr, params.mergeEpoch, params.sourceAddr, req.SourceEpoch); ok {
		return &mergetypes.EnqueueCandidateResp{Accepted: true, Deduplicated: true, Ticket: existing}, nil
	}

	ticket := newCandidateTicket(params, req, deps.clock())
	actorID := a.effectiveActorID()
	claimKey := mergedomain.ClaimKey(nonEmpty(actorID, "merge"), ticket.RequestID, 0)
	deps.held.stageAdmit(ticket.RequestID, ticket, req.BranchPreRegistered)
	if _, err := a.AdmitTicket(ctx, AdmitTicketRequest{
		TicketID: ticket.RequestID,
		RunID:    params.runID,
		ClaimKey: claimKey,
		Reason:   "enqueue_candidate",
	}); err != nil {
		return nil, err
	}
	// The AdmitTicket turn already fans out the dispatch phase: it publishes a
	// wake in async mode and runs the coalesced TryDispatch loop synchronously
	// otherwise. Enqueueing must never depend on that dispatch succeeding - the
	// candidate is durably queued either way.
	return &mergetypes.EnqueueCandidateResp{Accepted: true, Ticket: ticket}, nil
}

// enqueueCandidateParams is the validated, normalized form of an enqueue request.
type enqueueCandidateParams struct {
	runID              string
	mergeAddr          string
	sourceAddr         string
	repoURL            string
	mergeEpoch         uint64
	candidateBranch    string
	candidateCommitSHA string
	targetBranch       string
	tokenRef           *string
	sshKeyRef          *string
}

func (a *MergeActor) normalizeEnqueueCandidate(req *mergetypes.EnqueueCandidateReq) (enqueueCandidateParams, error) {
	var params enqueueCandidateParams
	if req == nil {
		return params, errors.New("merge: enqueue candidate request is nil")
	}
	params.runID = strings.TrimSpace(req.RunID)
	params.mergeAddr = strings.TrimSpace(req.MergeNodeAddr)
	params.sourceAddr = strings.TrimSpace(req.SourceNodeAddr)
	params.repoURL = strings.TrimSpace(req.RepoURL)
	if params.runID == "" || params.mergeAddr == "" || params.sourceAddr == "" {
		return params, errors.New("merge: run_id, merge_node_addr, and source_node_addr are required")
	}
	if req.SourceEpoch == 0 {
		return params, errors.New("merge: source_epoch must be > 0")
	}
	if params.repoURL == "" {
		return params, errors.New("merge: repo_url is required")
	}
	cleanCandidate, err := git.NormalizeBranchName(req.CandidateBranch)
	if err != nil {
		return params, fmt.Errorf("merge: invalid candidate_branch: %w", err)
	}
	params.candidateBranch = cleanCandidate
	params.candidateCommitSHA = strings.TrimSpace(req.CandidateCommitSHA)
	if params.candidateCommitSHA != "" && !git.IsValidCommitSHA(params.candidateCommitSHA) {
		return params, fmt.Errorf("merge: invalid candidate_commit_sha %q", params.candidateCommitSHA)
	}
	targetBranch, err := mergetypes.EffectiveTargetBranch(params.runID, params.mergeAddr)
	if err != nil {
		return params, err
	}
	params.targetBranch = targetBranch
	// In async mode RunActor owns branch registration before enqueue, so the
	// generated dispatch turn must never call back upward.
	if a.isAsyncMode() && !req.BranchPreRegistered {
		return params, fmt.Errorf("%w: candidate branch must be pre-registered", mergetypes.ErrInvalidTarget)
	}
	params.mergeEpoch = req.MergeEpoch
	if params.mergeEpoch == 0 {
		params.mergeEpoch = 1
	}
	params.tokenRef, params.sshKeyRef = resolveTicketAuthRefs(req)
	if params.tokenRef != nil && params.sshKeyRef != nil {
		return params, errors.New("merge: token_ref and ssh_key_ref are mutually exclusive")
	}
	return params, nil
}

func resolveTicketAuthRefs(req *mergetypes.EnqueueCandidateReq) (*string, *string) {
	tokenRef := cloneStrPtr(req.TokenRef)
	sshKeyRef := cloneStrPtr(req.SSHKeyRef)
	if tokenRef == nil && req.Auth.TokenRef != nil {
		tokenRef = cloneStrPtr(req.Auth.TokenRef)
	}
	if sshKeyRef == nil && req.Auth.SSHKeyRef != nil {
		sshKeyRef = cloneStrPtr(req.Auth.SSHKeyRef)
	}
	return tokenRef, sshKeyRef
}

func newCandidateTicket(params enqueueCandidateParams, req *mergetypes.EnqueueCandidateReq, now time.Time) mergetypes.CandidateTicket {
	return mergetypes.CandidateTicket{
		RequestID:          uuid.NewString(),
		RunID:              params.runID,
		MergeNodeAddr:      params.mergeAddr,
		MergeEpoch:         params.mergeEpoch,
		SourceNodeAddr:     params.sourceAddr,
		SourceEpoch:        req.SourceEpoch,
		RepoURL:            params.repoURL,
		BasedSource:        strings.TrimSpace(req.BasedSource),
		BaseSHA:            strings.TrimSpace(req.BaseSHA),
		TargetBranch:       params.targetBranch,
		CandidateBranch:    params.candidateBranch,
		CandidateCommitSHA: params.candidateCommitSHA,
		Strategy:           string(git.NormalizeMergeStrategy(req.Strategy)),
		Namespace:          strings.TrimSpace(req.Namespace),
		RunOverrides:       maps.Clone(req.RunOverrides),
		RequiredEnvKeys:    slices.Clone(req.RequiredEnvKeys),
		TokenRef:           params.tokenRef,
		SSHKeyRef:          params.sshKeyRef,
		Auth: git.AuthConfig{
			TokenRef:  cloneStrPtr(params.tokenRef),
			SSHKeyRef: cloneStrPtr(params.sshKeyRef),
		},
		RequiredArch: strings.TrimSpace(req.RequiredArch),
		Sandbox:      req.Sandbox,
		Gatekeepers:  cloneGatekeepers(req.Gatekeepers),
		Tolerations:  slices.Clone(req.Tolerations),
		PlanBlobKey:  req.PlanBlobKey,
		PlanSHA256:   req.PlanSHA256,
		BundlePath:   req.BundlePath,
		ImportsDir:   req.ImportsDir,
		Status:       mergetypes.TicketStatusPending,
		EnqueuedAt:   now,
		UpdatedAt:    now,
	}
}

// ReportCandidateResult applies one worker outcome for the in-flight ticket.
func (a *MergeActor) ReportCandidateResult(ctx context.Context, report *daemon.MergeOutcomeReport) (*mergetypes.ReportCandidateResultResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if report == nil {
		return nil, errors.New("merge: candidate result report is nil")
	}
	deps := a.deps()
	if deps == nil {
		return nil, errors.New("merge: actor is not initialised")
	}
	ctrl, dom, err := a.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	ticket, ok := dom.Ticket(report.RequestID)
	if !ok || ctrl.InFlight != report.RequestID || ctrl.DispatchPhase != "RUNNING" {
		return &mergetypes.ReportCandidateResultResp{IgnoredStale: true, LatestTargetSHA: dom.LatestTargetSHA}, nil
	}
	if ticket.Candidate.LeaseID != "" && strings.TrimSpace(report.LeaseID) != "" &&
		strings.TrimSpace(report.LeaseID) != ticket.Candidate.LeaseID {
		return &mergetypes.ReportCandidateResultResp{IgnoredStale: true, LatestTargetSHA: dom.LatestTargetSHA}, nil
	}

	if report.Aborted {
		// An aborted candidate is a cancellation: the ticket leaves the queue, its
		// claim is parked for compensation and RunActor receives no merge notice.
		if _, cancelErr := a.CancelTicket(ctx, CancelTicketRequest{
			TicketID: report.RequestID,
			RunID:    report.RunID,
			Reason:   nonEmpty(report.ErrMessage, "merge candidate aborted"),
		}); cancelErr != nil {
			return nil, cancelErr
		}
		return &mergetypes.ReportCandidateResultResp{
			IgnoredStale:    true,
			Status:          mergetypes.TicketStatusCancelled,
			LatestTargetSHA: dom.LatestTargetSHA,
		}, nil
	}

	deps.held.stageReport(*report)
	ack, err := a.ReportOutcome(ctx, ReportOutcomeRequest{TicketID: report.RequestID, RunID: report.RunID})
	if err != nil {
		return nil, err
	}
	if ack == nil || !ack.Accepted {
		return &mergetypes.ReportCandidateResultResp{IgnoredStale: true, LatestTargetSHA: dom.LatestTargetSHA}, nil
	}
	_, after, err := a.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	return &mergetypes.ReportCandidateResultResp{
		Accepted:        true,
		Status:          settledStatus(after, report.RequestID),
		LatestTargetSHA: after.LatestTargetSHA,
	}, nil
}

// CancelByRun cancels every ticket the filter matches and aborts the worker that
// owns the matching in-flight candidate.
func (a *MergeActor) CancelByRun(ctx context.Context, req *mergetypes.CancelByRunReq) (*mergetypes.CancelByRunResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("merge: cancel by run request is nil")
	}
	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		return nil, errors.New("merge: run_id is required")
	}
	mergeAddr := strings.TrimSpace(req.MergeNodeAddr)
	sourceAddr := strings.TrimSpace(req.SourceNodeAddr)
	reason := nonEmpty(req.Reason, "cancelled by run")

	ctrl, dom, err := a.snapshot(ctx)
	if err != nil {
		return nil, err
	}

	resp := &mergetypes.CancelByRunResp{}
	var abortAppID, abortReqID string
	if inFlight, ok := dom.Ticket(ctrl.InFlight); ok && matchesCancelFilter(inFlight.Candidate, runID, mergeAddr, sourceAddr) {
		abortReqID = inFlight.Candidate.RequestID
		abortAppID = strings.TrimSpace(inFlight.Candidate.WorkerAppID)
	}
	for _, ticketID := range candidateTicketIDs(ctrl, dom) {
		ticket, ok := dom.Ticket(ticketID)
		if !ok || !matchesCancelFilter(ticket.Candidate, runID, mergeAddr, sourceAddr) {
			continue
		}
		ack, cancelErr := a.CancelTicket(ctx, CancelTicketRequest{TicketID: ticketID, RunID: runID, Reason: reason})
		if cancelErr != nil {
			return nil, cancelErr
		}
		switch {
		case ack != nil && ack.CancelledInFlight:
			resp.CancelledInFlight = true
		case ack != nil && ack.CancelledPending:
			resp.CancelledPending++
		}
	}

	deps := a.deps()
	if abortAppID != "" && deps != nil && deps.workerDispatcher != nil {
		if abortResp, abortErr := deps.workerDispatcher.AbortMergeCandidate(ctx, abortAppID, daemon.AbortMergeRequest{RequestID: abortReqID}); abortErr == nil && abortResp.Aborted {
			resp.AbortedWorker = true
		}
	}
	resp.InFlightRequestID = abortReqID
	return resp, nil
}

// OnWorkerDead requeues the in-flight ticket when the notification names the
// lease or the process the ticket is running under.
func (a *MergeActor) OnWorkerDead(ctx context.Context, notice *registry.WorkerDeadNotification) (*mergetypes.OnWorkerDeadResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if notice == nil {
		return nil, errors.New("merge: worker dead notification is nil")
	}
	deps := a.deps()
	if deps == nil {
		return nil, errors.New("merge: actor is not initialised")
	}
	ctrl, dom, err := a.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	inFlight, ok := dom.Ticket(ctrl.InFlight)
	if !ok {
		return &mergetypes.OnWorkerDeadResp{}, nil
	}
	matchesLease := (strings.TrimSpace(notice.LeaseID) != "" && notice.LeaseID == inFlight.Candidate.LeaseID) ||
		(strings.TrimSpace(notice.LeaseID) == "" && strings.TrimSpace(notice.ProcessID) != "" && notice.ProcessID == inFlight.Candidate.WorkerProcessID)
	if !matchesLease {
		return &mergetypes.OnWorkerDeadResp{RequestID: inFlight.Candidate.RequestID}, nil
	}
	deps.held.stageWorkerDead(inFlight.Candidate.RequestID, notice.Reason)
	ack, err := a.WorkerDeadTicket(ctx, WorkerDeadTicketRequest{TicketID: inFlight.Candidate.RequestID})
	if err != nil {
		return nil, err
	}
	if ack == nil || !ack.Requeued {
		return &mergetypes.OnWorkerDeadResp{}, nil
	}
	return &mergetypes.OnWorkerDeadResp{Handled: true, RequestID: inFlight.Candidate.RequestID}, nil
}

// GetState returns a defensive snapshot of the merge queue, the in-flight ticket
// and the delivered target tip.
func (a *MergeActor) GetState(ctx context.Context, _ *mergetypes.GetMergeStateReq) (*mergetypes.GetMergeStateResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	_, dom, err := a.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	resp := dom.Project()
	return &resp, nil
}

// ReminderCall resumes one durable reminder turn.
func (a *MergeActor) ReminderCall(reminderName string, _ []byte, _ string, _ string) {
	ctx := context.Background()
	deps := a.deps()
	if deps == nil {
		return
	}
	switch reminderName {
	case DefaultAckRetryReminderName:
		_ = a.flushOutbox(ctx, a.GetStateManager())
		return
	case DefaultClaimReleaseRetryReminderName:
		_, _ = a.SweepReleases(ctx, SweepReleasesRequest{})
		return
	}
	if reminderName != deps.slotReminderName && reminderName != DefaultSlotRetryReminderName {
		return
	}
	// A turn that parked on a granted claim but never dispatched it (process exit
	// between the commit and the launch) is resumed here; the guard inside the
	// generated action makes this a no-op for every other phase.
	_, _ = a.LaunchClaimed(ctx, LaunchClaimedRequest{})
	ctrl, dom, err := a.snapshot(ctx)
	if err != nil {
		return
	}
	if ctrl.InFlight != "none" && ctrl.InFlight != "" {
		return
	}
	if len(ctrl.Queue) == 0 || dom.PendingCount() == 0 {
		// Releasing the reminder needs exactly one durable turn; leaving it armed
		// after the queue drained would keep firing forever.
		_, _ = a.SweepReleases(ctx, SweepReleasesRequest{})
		return
	}
	_, _ = a.TryDispatch(ctx, TryDispatchRequest{})
}

// transformOutgoing rebuilds the payload of the outgoing head from the freshest
// domain, so a retried notice still carries the authoritative target tip and the
// row the producer persisted stays byte-identical.
func (e *mergeEffects) transformOutgoing(ctrl MergeCtrl, dom MergeDomain, env protocol.OutboxEnvelope) protocol.OutboxEnvelope {
	if len(env.Payload) > 0 {
		return env
	}
	notice, ok := dom.Notice(env.CorrelationID)
	if !ok {
		return env
	}
	raw, err := json.Marshal(notice.Notification(dom.LatestTargetSHA, dom.LatestTargetEpoch))
	if err != nil {
		return env
	}
	env.Payload = raw
	if env.TargetActorID == "" || env.TargetActorID == noneValue {
		env.TargetActorID = notice.RunID
	}
	env.SenderActorType = ActorType
	env.SenderActorID = e.actorID()
	env.TargetActorType = "RunActor"
	env.TargetMethod = "OnMergeCandidateResult"
	return env
}

// deliverOutbox is the in-process loopback used when no relay publisher and no
// Dapr client are configured. It runs outside the turn mutex, so it never holds
// up another turn while RunActor answers.
func (e *mergeEffects) deliverOutbox(ctx context.Context, env protocol.OutboxEnvelope) protocol.AckVerdict {
	if e.runNotifier == nil {
		return protocol.AckRetryableError
	}
	var notice mergetypes.MergeCandidateNotification
	if len(env.Payload) == 0 {
		return protocol.AckRetryableError
	}
	if err := json.Unmarshal(env.Payload, &notice); err != nil {
		return protocol.AckRetryableError
	}
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	resp, err := e.runNotifier.OnMergeCandidateResult(stepCtx, notice)
	cancel()
	return mergetypes.ClassifyMergeAck(resp, err)
}

// reminderAdapter maps the generated runtime's reminder contract onto the legacy
// MergeActor reminder boundary while keeping the configured intervals.
type reminderAdapter struct {
	deps  *mergeEffects
	inner mergetypes.ReminderScheduler
}

func (r *reminderAdapter) RegisterReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	due, per := r.periods(reminderName, dueTime, period)
	return r.inner.RegisterSlotRetryReminder(ctx, actorType, actorID, reminderName, due, per)
}

func (r *reminderAdapter) UnregisterReminder(ctx context.Context, actorType, actorID, reminderName string) error {
	return r.inner.UnregisterSlotRetryReminder(ctx, actorType, actorID, reminderName)
}

func (r *reminderAdapter) periods(reminderName string, dueTime, period time.Duration) (time.Duration, time.Duration) {
	switch reminderName {
	case DefaultClaimReleaseRetryReminderName:
		return claimReleaseRetryInterval, claimReleaseRetryInterval
	case DefaultSlotRetryReminderName:
		if r.deps != nil && r.deps.slotRetryInterval > 0 {
			return r.deps.slotRetryInterval, r.deps.slotRetryInterval
		}
	}
	return dueTime, period
}

// ---------------------------------------------------------------------------
// shared helpers
// ---------------------------------------------------------------------------

func settledStatus(dom MergeDomain, ticketID string) mergetypes.TicketStatus {
	for i := len(dom.History) - 1; i >= 0; i-- {
		if dom.History[i].RequestID == ticketID {
			return dom.History[i].Status
		}
	}
	return ""
}

func findActiveOrTerminalTicket(dom MergeDomain, runID, mergeAddr string, mergeEpoch uint64, sourceAddr string, sourceEpoch uint64) (mergetypes.CandidateTicket, bool) {
	wanted := mergedomain.NormalizeKey(mergedomain.TicketKey{
		RunID:          runID,
		MergeNodeAddr:  mergeAddr,
		MergeEpoch:     mergeEpoch,
		SourceNodeAddr: sourceAddr,
		SourceEpoch:    sourceEpoch,
	})
	matches := func(t mergetypes.CandidateTicket) bool {
		return wanted.Matches(ticketKeyOf(t))
	}
	if inFlight, ok := dom.Ticket(dom.InFlight); ok && matches(inFlight.Candidate) {
		return cloneCandidateTicket(inFlight.Candidate), true
	}
	for _, ticketID := range dom.Queue {
		if ticket, ok := dom.Ticket(ticketID); ok && matches(ticket.Candidate) {
			return cloneCandidateTicket(ticket.Candidate), true
		}
	}
	for i := len(dom.History) - 1; i >= 0; i-- {
		t := dom.History[i]
		if (t.Status == mergetypes.TicketStatusCompleted || t.Status == mergetypes.TicketStatusReworkRequired ||
			t.Status == mergetypes.TicketStatusFailed) && matches(t) {
			return cloneCandidateTicket(t), true
		}
	}
	return mergetypes.CandidateTicket{}, false
}

func matchesCancelFilter(t mergetypes.CandidateTicket, runID, mergeAddr, sourceAddr string) bool {
	filter := mergedomain.CancelFilter{RunID: runID, MergeNodeAddr: mergeAddr, SourceNodeAddr: sourceAddr}
	return filter.Matches(ticketKeyOf(t))
}

func ticketKeyOf(t mergetypes.CandidateTicket) mergedomain.TicketKey {
	return mergedomain.TicketKey{
		RunID:          t.RunID,
		MergeNodeAddr:  t.MergeNodeAddr,
		MergeEpoch:     t.MergeEpoch,
		SourceNodeAddr: t.SourceNodeAddr,
		SourceEpoch:    t.SourceEpoch,
	}
}

func collectRequiredKeys(t mergetypes.CandidateTicket) []string {
	seen := make(map[string]struct{}, len(t.RequiredEnvKeys)+2)
	for _, k := range t.RequiredEnvKeys {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			seen[trimmed] = struct{}{}
		}
	}
	if t.TokenRef != nil {
		if trimmed := strings.TrimSpace(*t.TokenRef); trimmed != "" {
			seen[trimmed] = struct{}{}
		}
	}
	if t.SSHKeyRef != nil {
		if trimmed := strings.TrimSpace(*t.SSHKeyRef); trimmed != "" {
			seen[trimmed] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneGatekeepers(src []workerspec.GatekeeperConfig) []workerspec.GatekeeperConfig {
	if len(src) == 0 {
		return nil
	}
	out := make([]workerspec.GatekeeperConfig, len(src))
	for i, gk := range src {
		out[i] = gk.Clone()
	}
	return out
}

func cloneCandidateTicket(t mergetypes.CandidateTicket) mergetypes.CandidateTicket {
	cp := t
	cp.RunOverrides = maps.Clone(t.RunOverrides)
	cp.RequiredEnvKeys = slices.Clone(t.RequiredEnvKeys)
	cp.TokenRef = cloneStrPtr(t.TokenRef)
	cp.SSHKeyRef = cloneStrPtr(t.SSHKeyRef)
	cp.Auth = git.AuthConfig{
		TokenRef:  cloneStrPtr(t.Auth.TokenRef),
		SSHKeyRef: cloneStrPtr(t.Auth.SSHKeyRef),
	}
	cp.Gatekeepers = cloneGatekeepers(t.Gatekeepers)
	cp.Tolerations = slices.Clone(t.Tolerations)
	return cp
}

// buildRunMergeCandidateRequest renders the worker dispatch payload of one claim.
func buildRunMergeCandidateRequest(actorID string, t mergetypes.CandidateTicket, claim registryClaim, resolvedEnv map[string]string, secretKeys []string, presignedGetURLs map[string]string) daemon.RunMergeCandidateRequest {
	return daemon.RunMergeCandidateRequest{
		ProcessID:          claim.processID,
		MergeActorID:       actorID,
		RequestID:          t.RequestID,
		LeaseID:            claim.leaseID,
		LeaseKey:           claim.leaseKey,
		RunID:              t.RunID,
		MergeNodeAddr:      t.MergeNodeAddr,
		Epoch:              t.MergeEpoch,
		RepoURL:            t.RepoURL,
		BasedSource:        t.BasedSource,
		BaseSHA:            t.BaseSHA,
		CandidateBranch:    t.CandidateBranch,
		CandidateCommitSHA: t.CandidateCommitSHA,
		Strategy:           string(git.NormalizeMergeStrategy(t.Strategy)),
		Auth: git.AuthConfig{
			TokenRef:  cloneStrPtr(t.TokenRef),
			SSHKeyRef: cloneStrPtr(t.SSHKeyRef),
		},
		ResolvedEnv:      maps.Clone(resolvedEnv),
		SecretKeys:       slices.Clone(secretKeys),
		Sandbox:          t.Sandbox,
		Gatekeepers:      cloneGatekeepers(t.Gatekeepers),
		AllocatedDevices: slices.Clone(claim.allocatedDevices),
		PlanBlobKey:      t.PlanBlobKey,
		PlanSHA256:       t.PlanSHA256,
		BundlePath:       t.BundlePath,
		ImportsDir:       t.ImportsDir,
		PresignedGetURLs: presignedGetURLs,
	}
}

// presignedGetURLs mints a read URL for the plan artifact when the blob store
// supports presigning. Errors are ignored so a non-presigning store never blocks
// a dispatch.
func (e *mergeEffects) presignedGetURLs(ctx context.Context, planBlobKey string) map[string]string {
	presigner, ok := e.blobStore.(blob.Presigner)
	if !ok || strings.TrimSpace(planBlobKey) == "" {
		return nil
	}
	out, err := presigner.PresignGet(ctx, planBlobKey, blob.DefaultPresignTTL)
	if err != nil || out.URL == "" {
		return nil
	}
	return map[string]string{planBlobKey: out.URL}
}

// ---------------------------------------------------------------------------
// Dapr production boundary implementations
// ---------------------------------------------------------------------------

type daprConfigResolver struct {
	clientProvider func() daprclient.Client
}

func (r *daprConfigResolver) ResolveForNode(ctx context.Context, req *config.ResolveForNodeReq) (*config.ResolveForNodeResp, error) {
	c := r.clientProvider()
	if c == nil {
		return nil, errors.New("merge: dapr client unavailable for ConfigActor")
	}
	return config.NewClientStub(c).ResolveForNode(ctx, req)
}

type daprSlotManager struct {
	clientProvider func() daprclient.Client
}

func (m *daprSlotManager) ClaimSlot(ctx context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	c := m.clientProvider()
	if c == nil {
		return nil, errors.New("merge: dapr client unavailable for ProcessRegistryActor")
	}
	return registry.NewClientStub(c).ClaimSlot(ctx, req)
}

func (m *daprSlotManager) ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	c := m.clientProvider()
	if c == nil {
		return nil, errors.New("merge: dapr client unavailable for ProcessRegistryActor")
	}
	return registry.NewClientStub(c).ReleaseSlot(ctx, req)
}

func (m *daprSlotManager) ReportSuspect(ctx context.Context, req *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	c := m.clientProvider()
	if c == nil {
		return nil, errors.New("merge: dapr client unavailable for ProcessRegistryActor")
	}
	return registry.NewClientStub(c).ReportSuspect(ctx, req)
}

type daprMergeWorkerDispatcher struct {
	clientProvider func() daprclient.Client
}

func (d *daprMergeWorkerDispatcher) RunMergeCandidate(ctx context.Context, appID string, req daemon.RunMergeCandidateRequest) (daemon.RunMergeCandidateResponse, error) {
	c := d.clientProvider()
	if c == nil {
		return daemon.RunMergeCandidateResponse{}, errors.New("merge: dapr client unavailable for Worker run_merge_candidate")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return daemon.RunMergeCandidateResponse{}, err
	}
	raw, err := c.InvokeMethodWithContent(ctx, appID, "run_merge_candidate", "POST", &daprclient.DataContent{
		ContentType: "application/json",
		Data:        payload,
	})
	if err != nil {
		return daemon.RunMergeCandidateResponse{}, err
	}
	var resp daemon.RunMergeCandidateResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return daemon.RunMergeCandidateResponse{}, fmt.Errorf("decode run_merge_candidate response: %w", err)
	}
	return resp, nil
}

func (d *daprMergeWorkerDispatcher) AbortMergeCandidate(ctx context.Context, appID string, req daemon.AbortMergeRequest) (daemon.AbortMergeResponse, error) {
	c := d.clientProvider()
	if c == nil {
		return daemon.AbortMergeResponse{}, errors.New("merge: dapr client unavailable for Worker abort_merge")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return daemon.AbortMergeResponse{}, err
	}
	raw, err := c.InvokeMethodWithContent(ctx, appID, "abort_merge", "POST", &daprclient.DataContent{
		ContentType: "application/json",
		Data:        payload,
	})
	if err != nil {
		return daemon.AbortMergeResponse{}, err
	}
	var resp daemon.AbortMergeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return daemon.AbortMergeResponse{}, fmt.Errorf("decode abort_merge response: %w", err)
	}
	return resp, nil
}

type daprRunMergeNotifier struct {
	clientProvider func() daprclient.Client
}

func (n *daprRunMergeNotifier) RegisterManagedBranch(ctx context.Context, req mergetypes.RegisterManagedBranchReq) error {
	c := n.clientProvider()
	if c == nil || strings.TrimSpace(req.RunID) == "" {
		return nil
	}
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = c.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: "RunActor",
		ActorID:   req.RunID,
		Method:    "RegisterManagedBranch",
		Data:      data,
	})
	return err
}

func (n *daprRunMergeNotifier) OnMergeCandidateResult(ctx context.Context, notice mergetypes.MergeCandidateNotification) (*mergetypes.MergeAckResult, error) {
	c := n.clientProvider()
	if c == nil || strings.TrimSpace(notice.RunID) == "" {
		return nil, errors.New("merge: dapr client unavailable for RunActor acknowledgement")
	}
	data, err := json.Marshal(notice)
	if err != nil {
		return nil, err
	}
	raw, err := c.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: "RunActor",
		ActorID:   notice.RunID,
		Method:    "OnMergeCandidateResult",
		Data:      data,
	})
	if err != nil {
		return nil, err
	}
	var ack mergetypes.MergeAckResult
	if err := json.Unmarshal(raw.Data, &ack); err != nil {
		return nil, fmt.Errorf("decode RunActor merge acknowledgement: %w", err)
	}
	return &ack, nil
}

type daprReminderScheduler struct {
	clientProvider func() daprclient.Client
}

func (s *daprReminderScheduler) RegisterSlotRetryReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	c := s.clientProvider()
	if c == nil {
		return errors.New("merge: dapr client unavailable for reminder registration")
	}
	return c.RegisterActorReminder(ctx, &daprclient.RegisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
		DueTime:   dueTime.String(),
		Period:    period.String(),
	})
}

func (s *daprReminderScheduler) UnregisterSlotRetryReminder(ctx context.Context, actorType, actorID, reminderName string) error {
	c := s.clientProvider()
	if c == nil {
		return errors.New("merge: dapr client unavailable for reminder unregistration")
	}
	return c.UnregisterActorReminder(ctx, &daprclient.UnregisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
	})
}

// ClientStub provides a type-safe Dapr Actor client wrapper over MergeActor
// populated via daprclient.Client.ImplActorClientStub.
type ClientStub struct {
	ActorID               string
	EnqueueCandidate      func(context.Context, *mergetypes.EnqueueCandidateReq) (*mergetypes.EnqueueCandidateResp, error)
	ReportCandidateResult func(context.Context, *daemon.MergeOutcomeReport) (*mergetypes.ReportCandidateResultResp, error)
	CancelByRun           func(context.Context, *mergetypes.CancelByRunReq) (*mergetypes.CancelByRunResp, error)
	OnWorkerDead          func(context.Context, *registry.WorkerDeadNotification) (*mergetypes.OnWorkerDeadResp, error)
	GetState              func(context.Context, *mergetypes.GetMergeStateReq) (*mergetypes.GetMergeStateResp, error)
	Recover               func(context.Context, *mergetypes.RecoverReq) (*mergetypes.RecoverResp, error)
}

// Type implements actor.Client.
func (c *ClientStub) Type() string { return ActorType }

// ID implements actor.Client.
func (c *ClientStub) ID() string { return c.ActorID }

// NewClientStub constructs a ClientStub for actorID bound to client via ImplActorClientStub.
func NewClientStub(actorID string, client daprclient.Client) *ClientStub {
	stub := &ClientStub{ActorID: actorID}
	if client != nil {
		client.ImplActorClientStub(stub)
	}
	return stub
}

// NewClientStubForTarget resolves the deterministic actor id of a merge target and
// binds a stub to it.
func NewClientStubForTarget(repoURL, effectiveTargetBranch string, client daprclient.Client) (*ClientStub, error) {
	actorID, err := mergetypes.MergeActorID(repoURL, effectiveTargetBranch)
	if err != nil {
		return nil, err
	}
	return NewClientStub(actorID, client), nil
}

// ActorIDForTarget exposes the deterministic actor id of one merge target.
func ActorIDForTarget(repoURL, effectiveTargetBranch string) (string, error) {
	return mergetypes.MergeActorID(repoURL, effectiveTargetBranch)
}

// TargetBranchForNode resolves the managed target branch of a merge node.
func TargetBranchForNode(runID, mergeNodeCanonicalAddr string) (string, error) {
	return mergetypes.EffectiveTargetBranch(runID, mergeNodeCanonicalAddr)
}

// ClaimKey exposes the deterministic registry claim key of one merge attempt.
func ClaimKey(actorID, ticketID string, attempt uint64) string {
	return mergedomain.ClaimKey(actorID, ticketID, attempt)
}
