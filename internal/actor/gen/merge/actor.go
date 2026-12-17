package merge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/google/uuid"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	gendomain "github.com/lonegunmanb/sofa/internal/actor/gen/merge/domain"
	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	mergedomain "github.com/lonegunmanb/sofa/internal/actor/merge/domain"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// Options carries the injected boundaries of the generated MergeActor. The
// task-oriented fields drive production; the legacy slot/dispatcher fields are
// retained only so existing hosts and build-tagged integration tests compile.
type Options struct {
	TaskClient        mergetypes.MergeTaskClient
	ArtifactPinner    mergetypes.ArtifactPinner
	TaskEndpoint      string
	TaskToken         string
	HTTPClient        *http.Client
	ClientProvider    func() daprclient.Client
	ConfigResolver    mergetypes.ConfigResolver
	SlotManager       any
	WorkerDispatcher  any
	RunNotifier       mergetypes.RunMergeNotifier
	ReminderScheduler mergetypes.ReminderScheduler
	BlobStore         blob.Store
	Clock             func() time.Time
	SlotRetryInterval time.Duration
	ReminderName      string
	RelayPublisher    relay.Publisher
	BaseContext       func() context.Context
}

// NewMergeActor constructs the generated MergeActor state machine.
func NewMergeActor(opts Options) *MergeActor {
	clock := opts.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	interval := opts.SlotRetryInterval
	if interval <= 0 {
		interval = DefaultSlotRetryInterval
	}
	remName := strings.TrimSpace(opts.ReminderName)
	if remName == "" {
		remName = DefaultSlotRetryReminderName
	}
	taskClient := opts.TaskClient
	if taskClient == nil && strings.TrimSpace(opts.TaskEndpoint) != "" {
		taskClient = mergetypes.NewNibTaskClient(opts.TaskEndpoint, opts.TaskToken, opts.HTTPClient)
	}
	a := &MergeActor{}
	deps := &mergeEffects{
		actor:             a,
		held:              newStaging(),
		taskClient:        taskClient,
		artifactPinner:    opts.ArtifactPinner,
		configResolver:    opts.ConfigResolver,
		runNotifier:       opts.RunNotifier,
		reminderScheduler: opts.ReminderScheduler,
		blobStore:         opts.BlobStore,
		clock:             clock,
		slotRetryInterval: interval,
		slotReminderName:  remName,
		relayPublisher:    opts.RelayPublisher,
		baseContext:       opts.BaseContext,
	}
	wireDaprAdapters(deps, opts.ClientProvider)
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
		BeforeSave:        deps.beforeSave,
	}
	if deps.reminderScheduler != nil {
		cfg.ReminderScheduler = &reminderAdapter{deps: deps, inner: deps.reminderScheduler}
	}
	a.rt = actorrt.NewRuntime[MergeCtrl, MergeDomain]("", cfg)
	return a
}

func wireDaprAdapters(deps *mergeEffects, provider func() daprclient.Client) {
	if provider == nil {
		return
	}
	deps.clientProvider = provider
	if deps.configResolver == nil {
		deps.configResolver = &daprConfigResolver{clientProvider: provider}
	}
	if deps.runNotifier == nil {
		deps.runNotifier = &daprRunMergeNotifier{clientProvider: provider}
	}
	if deps.reminderScheduler == nil {
		deps.reminderScheduler = &daprReminderScheduler{clientProvider: provider}
	}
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
	dom = normalizeDomainMaps(dom)
	return ctrl, dom, nil
}

func normalizeDomainMaps(dom MergeDomain) MergeDomain {
	if dom.Tickets == nil {
		dom.Tickets = make(map[string]gendomain.Ticket)
	}
	if dom.Queue == nil {
		dom.Queue = make([]string, 0)
	}
	if dom.RegisteredMergeBranches == nil {
		dom.RegisteredMergeBranches = make(map[string]bool)
	}
	if dom.AckObligations == nil {
		dom.AckObligations = make(map[string]gendomain.AckObligation)
	}
	if dom.ArtifactPins == nil {
		dom.ArtifactPins = make(map[string]gendomain.ArtifactPin)
	}
	return dom
}

// EnqueueCandidate idempotently enqueues a candidate branch and mints the
// deterministic nib task identity that every retry and recovery reuses.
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
	taskID, generation := mergetypes.MergeTaskIdentity(a.effectiveActorID(), ticket.RequestID, ticket)
	deps.held.stageAdmit(ticket.RequestID, ticket, req.BranchPreRegistered)
	_, err = a.AdmitTicket(ctx, AdmitTicketRequest{
		TicketID:       ticket.RequestID,
		RunID:          params.runID,
		TaskID:         taskID,
		TaskGeneration: generation,
		Reason:         "enqueue_candidate",
	})
	if err != nil {
		return nil, err
	}
	return &mergetypes.EnqueueCandidateResp{Accepted: true, Ticket: ticket}, nil
}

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

// CancelByRun cancels matching queued or in-flight merge tickets through nib.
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
	ctrl, dom, err := a.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	resp := &mergetypes.CancelByRunResp{}
	mergeAddr := strings.TrimSpace(req.MergeNodeAddr)
	sourceAddr := strings.TrimSpace(req.SourceNodeAddr)
	reason := defaultMessage(req.Reason, "cancelled by run")
	for _, ticketID := range candidateTicketIDs(ctrl, dom) {
		pending, inFlight, cancelErr := a.cancelOne(ctx, ticketID, runID, mergeAddr, sourceAddr, reason)
		if cancelErr != nil {
			return nil, cancelErr
		}
		if pending {
			resp.CancelledPending++
		}
		if inFlight {
			resp.CancelledInFlight = true
			resp.InFlightRequestID = ticketID
		}
	}
	return resp, nil
}

func (a *MergeActor) cancelOne(
	ctx context.Context,
	ticketID, runID, mergeAddr, sourceAddr, reason string,
) (pending bool, inFlight bool, err error) {
	ctrl, dom, err := a.snapshot(ctx)
	if err != nil {
		return false, false, err
	}
	ticket, ok := dom.Ticket(ticketID)
	if !ok || !matchesCancelFilter(ticket.Candidate, runID, mergeAddr, sourceAddr) {
		return false, false, nil
	}
	if activeValue(ctrl.InFlight) && ctrl.InFlight == ticketID {
		switch ctrl.DispatchPhase {
		case "SUBMITTING", "RUNNING":
			a.deps().rememberCancelReason(ticketID, reason)
			ack, cancelErr := a.RequestCancelInFlight(ctx, CancelTicketRequest{TicketID: ticketID, RunID: runID, Reason: reason})
			return false, ack != nil && ack.CancelledInFlight, cancelErr
		case "CANCELING":
			if ctrl.CancelPending {
				a.deps().rememberCancelReason(ticketID, reason)
				ack, cancelErr := a.RequestCancelInFlight(ctx, CancelTicketRequest{TicketID: ticketID, RunID: runID, Reason: reason})
				return false, ack != nil && ack.CancelledInFlight, cancelErr
			}
			return false, true, nil
		}
	}
	if slices.Contains(ctrl.Queue, ticketID) {
		ack, cancelErr := a.CancelQueuedTicket(ctx, CancelTicketRequest{TicketID: ticketID, RunID: runID, Reason: reason})
		return ack != nil && ack.CancelledPending, false, cancelErr
	}
	return false, false, nil
}

// GetState returns a defensive snapshot of the merge queue, in-flight ticket,
// and delivered target tip.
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
	case TaskAckRetryReminderName:
		_, _ = a.AckTerminal(ctx, AckTerminalRequest{})
		return
	case SubmitRetryReminderName:
		_, _ = a.SubmitTask(ctx, SubmitTaskRequest{})
		return
	case PollReminderName:
		_, _ = a.TrackTask(ctx, TrackTaskRequest{})
		return
	case AdoptRetryReminderName:
		_, _ = a.AdoptTerminal(ctx, AdoptTerminalRequest{})
		return
	case CancelRetryReminderName:
		a.resumeInFlightCancel(ctx)
		return
	}
	if reminderName == deps.slotReminderName || reminderName == DefaultSlotRetryReminderName {
		a.resumeTaskFlow(ctx)
	}
}

func (a *MergeActor) resumeTaskFlow(ctx context.Context) {
	ctrl, _, err := a.snapshot(ctx)
	if err != nil {
		return
	}
	switch ctrl.DispatchPhase {
	case "SUBMITTING":
		_, _ = a.SubmitTask(ctx, SubmitTaskRequest{})
	case "RUNNING":
		_, _ = a.TrackTask(ctx, TrackTaskRequest{})
	case "ADOPTING":
		_, _ = a.AdoptTerminal(ctx, AdoptTerminalRequest{})
	case "CANCELING":
		a.resumeInFlightCancel(ctx)
	default:
		a.resumeIdleFlow(ctx, ctrl)
	}
}

func (a *MergeActor) resumeInFlightCancel(ctx context.Context) {
	ctrl, dom, err := a.snapshot(ctx)
	if err != nil || !activeValue(ctrl.InFlight) {
		return
	}
	ticket, ok := dom.Ticket(ctrl.InFlight)
	if !ok {
		return
	}
	if ctrl.CancelPending {
		_, _ = a.CancelInFlightTask(ctx, CancelTicketRequest{
			TicketID: ctrl.InFlight,
			RunID:    ticket.Candidate.RunID,
			Reason:   defaultMessage(ticket.CancelReason, "cancelled by run"),
		})
		return
	}
	_, _ = a.TrackTask(ctx, TrackTaskRequest{})
}

func (a *MergeActor) resumeIdleFlow(ctx context.Context, ctrl MergeCtrl) {
	if len(ctrl.Queue) > 0 {
		_, _ = a.TryDispatch(ctx, TryDispatchRequest{})
		return
	}
	if len(ctrl.PendingAcks) > 0 {
		_, _ = a.AckTerminal(ctx, AckTerminalRequest{})
		return
	}
	_ = a.flushOutbox(ctx, a.GetStateManager())
}

type reminderAdapter struct {
	deps  *mergeEffects
	inner mergetypes.ReminderScheduler
}

func (r *reminderAdapter) RegisterReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	due, per := r.periods(reminderName, dueTime, period)
	return r.inner.RegisterSlotRetryReminder(ctx, actorType, actorID, reminderName, due, per)
}

func (r *reminderAdapter) UnregisterReminder(ctx context.Context, actorType, actorID, reminderName string) error {
	if r.deps == nil || r.deps.actor == nil || reminderName == DefaultAckRetryReminderName {
		return r.inner.UnregisterSlotRetryReminder(ctx, actorType, actorID, reminderName)
	}
	a := r.deps.actor
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	sm := a.GetStateManager()
	if sm == nil {
		return nil
	}
	env, err := a.rt.LoadEnvelope(ctx, sm)
	if err != nil {
		return err
	}
	if mergeReminderRequired(env.Control, env.Domain, len(env.Outbox) > 0, reminderName) {
		return nil
	}
	return r.inner.UnregisterSlotRetryReminder(ctx, actorType, actorID, reminderName)
}

func (r *reminderAdapter) periods(reminderName string, dueTime, period time.Duration) (time.Duration, time.Duration) {
	if reminderName == DefaultSlotRetryReminderName && r.deps != nil && r.deps.slotRetryInterval > 0 {
		return r.deps.slotRetryInterval, r.deps.slotRetryInterval
	}
	return dueTime, period
}

func candidateTicketIDs(ctrl MergeCtrl, dom MergeDomain) []string {
	seen := make(map[string]struct{}, len(ctrl.Queue)+len(dom.Tickets)+1)
	out := make([]string, 0, len(ctrl.Queue)+len(dom.Tickets)+1)
	add := func(id string) {
		if !activeValue(id) {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for _, id := range ctrl.Queue {
		add(id)
	}
	add(ctrl.InFlight)
	for id, runID := range ctrl.TicketRuns {
		if activeValue(runID) {
			add(id)
		}
	}
	for id := range dom.Tickets {
		add(id)
	}
	sort.Strings(out)
	return out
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

func activeValue(value string) bool {
	trimmed := strings.TrimSpace(value)
	return trimmed != "" && trimmed != noneValue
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
