// Package merge implements the merge actor that coordinates run-level branch merges.
package merge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/internal/actor/merge/domain"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/actor/config"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/protocol"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/lonegunmanb/sofa/nib/worker/daemon"
)

// mergeEnvelopeKey is the single state key MergeActor persists. The control
// projection, the domain blob and the outbox rows travel together in one
// actorrt.PersistedEnvelope so a snapshot can never tear across them.
const mergeEnvelopeKey = actorrt.KeyActorEnvelope

type persistedMergeState struct {
	RepoURL                 string            `json:"repo_url,omitempty"`
	TargetBranch            string            `json:"target_branch,omitempty"`
	LatestTargetSHA         string            `json:"latest_target_sha,omitempty"`
	LatestTargetEpoch       uint64            `json:"latest_target_epoch,omitempty"`
	InFlight                *CandidateTicket  `json:"in_flight,omitempty"`
	Queue                   []CandidateTicket `json:"queue,omitempty"`
	History                 []CandidateTicket `json:"history,omitempty"`
	RegisteredMergeBranches map[string]bool   `json:"registered_merge_branches,omitempty"`
	// PendingAcks is the in-memory projection of the envelope outbox: it is never written to
	// the domain blob, so the durable acknowledgement queue has exactly one source of truth
	// (PersistedEnvelope.Outbox, staged atomically with Control and Domain).
	PendingAcks []MergeCandidateNotification `json:"-"`
	// PendingReleaseKeys keeps registry claim keys whose release kept failing, so a cancelled
	// merge ticket is retried on the next dispatch instead of holding capacity until the TTL.
	PendingReleaseKeys []string `json:"pending_release_keys,omitempty"`
}

func (s *persistedMergeState) ensureDefaults() {
	if s.RegisteredMergeBranches == nil {
		s.RegisteredMergeBranches = make(map[string]bool)
	}
}

func (s persistedMergeState) clone() persistedMergeState {
	out := s
	if s.InFlight != nil {
		cp := cloneCandidateTicket(*s.InFlight)
		out.InFlight = &cp
	}
	out.Queue = cloneCandidateTickets(s.Queue)
	out.History = cloneCandidateTickets(s.History)
	out.PendingAcks = slices.Clone(s.PendingAcks)
	out.RegisteredMergeBranches = maps.Clone(s.RegisteredMergeBranches)
	if out.RegisteredMergeBranches == nil {
		out.RegisteredMergeBranches = make(map[string]bool)
	}
	return out
}

// Options configures a MergeActor's external boundaries, clock, and retry cadence.
type Options struct {
	ClientProvider    func() daprclient.Client
	ConfigResolver    ConfigResolver
	SlotManager       SlotManager
	WorkerDispatcher  MergeWorkerDispatcher
	RunNotifier       RunMergeNotifier
	ReminderScheduler ReminderScheduler
	BlobStore         blob.Store
	Clock             func() time.Time
	SlotRetryInterval time.Duration
	ReminderName      string
	// RelayPublisher, when set, enables the async outbox path and fast intake: the actor
	// publishes only the head pending acknowledgement and never delivers a cross-actor
	// notification inside its own turn. A nil publisher keeps the legacy synchronous path.
	RelayPublisher relay.Publisher
}

// MergeActor manages a persistent FIFO queue and strict single in-flight serial integration
// loop for a single (repo_url, target_branch) pair.
type MergeActor struct {
	actor.ServerImplBaseCtx

	mu                sync.Mutex
	dispatching       bool
	dispatchWake      bool
	clientProvider    func() daprclient.Client
	configResolver    ConfigResolver
	slotManager       SlotManager
	workerDispatcher  MergeWorkerDispatcher
	runNotifier       RunMergeNotifier
	reminderScheduler ReminderScheduler
	blobStore         blob.Store
	clock             func() time.Time
	slotRetryInterval time.Duration
	reminderName      string
	relayPublisher    relay.Publisher
}

// NewMergeActor constructs a MergeActor with defaults and optional test/Dapr boundary overrides.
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

	a := &MergeActor{
		clientProvider:    opts.ClientProvider,
		configResolver:    opts.ConfigResolver,
		slotManager:       opts.SlotManager,
		workerDispatcher:  opts.WorkerDispatcher,
		runNotifier:       opts.RunNotifier,
		reminderScheduler: opts.ReminderScheduler,
		blobStore:         opts.BlobStore,
		clock:             clock,
		slotRetryInterval: interval,
		reminderName:      remName,
		relayPublisher:    opts.RelayPublisher,
	}
	if opts.ClientProvider != nil {
		if a.configResolver == nil {
			a.configResolver = &daprConfigResolver{clientProvider: opts.ClientProvider}
		}
		if a.slotManager == nil {
			a.slotManager = &daprSlotManager{clientProvider: opts.ClientProvider}
		}
		if a.workerDispatcher == nil {
			a.workerDispatcher = &daprMergeWorkerDispatcher{clientProvider: opts.ClientProvider}
		}
		if a.runNotifier == nil {
			a.runNotifier = &daprRunMergeNotifier{clientProvider: opts.ClientProvider}
		}
		if a.reminderScheduler == nil {
			a.reminderScheduler = &daprReminderScheduler{clientProvider: opts.ClientProvider}
		}
	}
	return a
}

// Type implements actor.ServerContext.
func (a *MergeActor) Type() string {
	return ActorType
}

// SetStateManager binds state persistence to daprhost.NewActorStateManager when clientProvider
// supplies a Dapr client, while preserving direct StateManagerContext injection in unit tests.
func (a *MergeActor) SetStateManager(sm actor.StateManagerContext) {
	if a.clientProvider != nil {
		if c := a.clientProvider(); c != nil {
			if bound := daprhost.NewActorStateManager(a.Type(), a.ID(), c); bound != nil {
				a.ServerImplBaseCtx.SetStateManager(bound)
				return
			}
		}
	}
	a.ServerImplBaseCtx.SetStateManager(sm)
}

// EnqueueCandidate idempotently enqueues a candidate branch by (RunID, MergeNodeAddr, SourceNodeAddr, SourceEpoch),
// persists the FIFO queue, triggers non-blocking dispatch if idle, and returns immediately.
func (a *MergeActor) EnqueueCandidate(ctx context.Context, req *EnqueueCandidateReq) (*EnqueueCandidateResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("merge: enqueue candidate request is nil")
	}

	runID := strings.TrimSpace(req.RunID)
	mergeAddr := strings.TrimSpace(req.MergeNodeAddr)
	sourceAddr := strings.TrimSpace(req.SourceNodeAddr)
	repoURL := strings.TrimSpace(req.RepoURL)
	if runID == "" || mergeAddr == "" || sourceAddr == "" {
		return nil, errors.New("merge: run_id, merge_node_addr, and source_node_addr are required")
	}
	if req.SourceEpoch == 0 {
		return nil, errors.New("merge: source_epoch must be > 0")
	}
	if repoURL == "" {
		return nil, errors.New("merge: repo_url is required")
	}
	cleanCandidate, err := git.NormalizeBranchName(req.CandidateBranch)
	if err != nil {
		return nil, fmt.Errorf("merge: invalid candidate_branch: %w", err)
	}
	candidateCommitSHA := strings.TrimSpace(req.CandidateCommitSHA)
	if candidateCommitSHA != "" && !git.IsValidCommitSHA(candidateCommitSHA) {
		return nil, fmt.Errorf("merge: invalid candidate_commit_sha %q", candidateCommitSHA)
	}

	targetBranch, err := EffectiveTargetBranch(runID, mergeAddr)
	if err != nil {
		return nil, err
	}
	// In async mode RunActor owns branch registration before enqueue, so MergeActor must
	// never call back upward from its dispatch turn.
	if a.isAsyncMode() && !req.BranchPreRegistered {
		return nil, fmt.Errorf("%w: candidate branch must be pre-registered", ErrInvalidTarget)
	}

	mergeEpoch := req.MergeEpoch
	if mergeEpoch == 0 {
		mergeEpoch = 1
	}

	tokenRef := cloneStrPtr(req.TokenRef)
	sshKeyRef := cloneStrPtr(req.SSHKeyRef)
	if tokenRef == nil && req.Auth.TokenRef != nil {
		tokenRef = cloneStrPtr(req.Auth.TokenRef)
	}
	if sshKeyRef == nil && req.Auth.SSHKeyRef != nil {
		sshKeyRef = cloneStrPtr(req.Auth.SSHKeyRef)
	}
	if tokenRef != nil && sshKeyRef != nil {
		return nil, errors.New("merge: token_ref and ssh_key_ref are mutually exclusive")
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}

	if existing, ok := findActiveOrTerminalTicket(state, runID, mergeAddr, mergeEpoch, sourceAddr, req.SourceEpoch); ok {
		a.mu.Unlock()
		return &EnqueueCandidateResp{
			Accepted:     true,
			Deduplicated: true,
			Ticket:       existing,
		}, nil
	}

	now := a.clock()
	ticket := CandidateTicket{
		RequestID:          uuid.NewString(),
		RunID:              runID,
		MergeNodeAddr:      mergeAddr,
		MergeEpoch:         mergeEpoch,
		SourceNodeAddr:     sourceAddr,
		SourceEpoch:        req.SourceEpoch,
		RepoURL:            repoURL,
		BasedSource:        strings.TrimSpace(req.BasedSource),
		BaseSHA:            strings.TrimSpace(req.BaseSHA),
		TargetBranch:       targetBranch,
		CandidateBranch:    cleanCandidate,
		CandidateCommitSHA: candidateCommitSHA,
		Strategy:           string(git.NormalizeMergeStrategy(req.Strategy)),
		Namespace:          strings.TrimSpace(req.Namespace),
		RunOverrides:       maps.Clone(req.RunOverrides),
		RequiredEnvKeys:    slices.Clone(req.RequiredEnvKeys),
		TokenRef:           tokenRef,
		SSHKeyRef:          sshKeyRef,
		Auth: git.AuthConfig{
			TokenRef:  cloneStrPtr(tokenRef),
			SSHKeyRef: cloneStrPtr(sshKeyRef),
		},
		RequiredArch: strings.TrimSpace(req.RequiredArch),
		Sandbox:      req.Sandbox,
		Gatekeepers:  cloneGatekeepers(req.Gatekeepers),
		PlanBlobKey:  req.PlanBlobKey,
		PlanSHA256:   req.PlanSHA256,
		BundlePath:   req.BundlePath,
		ImportsDir:   req.ImportsDir,
		Status:       TicketStatusPending,
		EnqueuedAt:   now,
		UpdatedAt:    now,
	}

	if state.RepoURL == "" {
		state.RepoURL = repoURL
	}
	if state.TargetBranch == "" {
		state.TargetBranch = targetBranch
	}
	if req.BranchPreRegistered {
		state.RegisteredMergeBranches[branchRegKey(runID, mergeAddr, mergeEpoch)] = true
	}
	state.Queue = append(state.Queue, ticket)
	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()

	if a.isAsyncMode() {
		a.wakeTryDispatchAsync(ctx, "enqueue")
		return &EnqueueCandidateResp{
			Accepted: true,
			Ticket:   ticket,
		}, nil
	}

	if err := a.tryDispatchNext(ctx, true); err != nil {
		return nil, err
	}

	if updated, ok := a.snapshotTicket(ctx, ticket.RequestID); ok {
		ticket = updated
	}
	return &EnqueueCandidateResp{
		Accepted: true,
		Ticket:   ticket,
	}, nil
}

// ReportCandidateResult validates RequestID/LeaseID against the active IN_FLIGHT ticket, updates
// LatestTargetSHA on success, preserves target on rework_source, notifies RunActor, and advances the queue.
func (a *MergeActor) ReportCandidateResult(ctx context.Context, report *daemon.MergeOutcomeReport) (*ReportCandidateResultResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if report == nil {
		return nil, errors.New("merge: candidate result report is nil")
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}

	if state.InFlight == nil || state.InFlight.RequestID != report.RequestID {
		resp := &ReportCandidateResultResp{
			Accepted:        false,
			IgnoredStale:    true,
			LatestTargetSHA: state.LatestTargetSHA,
		}
		a.mu.Unlock()
		return resp, nil
	}
	if state.InFlight.LeaseID != "" && report.LeaseID != "" && report.LeaseID != state.InFlight.LeaseID {
		resp := &ReportCandidateResultResp{
			Accepted:        false,
			IgnoredStale:    true,
			LatestTargetSHA: state.LatestTargetSHA,
		}
		a.mu.Unlock()
		return resp, nil
	}

	ticket := cloneCandidateTicket(*state.InFlight)
	releaseLeaseID := nonEmpty(report.LeaseID, ticket.LeaseID)
	releaseLeaseKey := nonEmpty(report.LeaseKey, ticket.LeaseKey)
	state.InFlight = nil

	now := a.clock()
	var notice *MergeCandidateNotification

	switch {
	case report.Aborted:
		ticket.Status = TicketStatusCancelled
		ticket.ErrorMessage = nonEmpty(report.ErrMessage, "merge candidate aborted")
		ticket.UpdatedAt = now
		state.History = append(state.History, ticket)

	case strings.TrimSpace(report.ErrMessage) != "":
		ticket.Status = TicketStatusFailed
		ticket.ErrorMessage = strings.TrimSpace(report.ErrMessage)
		ticket.UpdatedAt = now
		state.History = append(state.History, ticket)
		res := report.Result
		if res.TargetBranch == "" {
			res.TargetBranch = ticket.TargetBranch
		}
		if res.LatestTargetSHA == "" {
			res.LatestTargetSHA = state.LatestTargetSHA
		}
		notice = &MergeCandidateNotification{
			RequestID:       ticket.RequestID,
			RunID:           ticket.RunID,
			MergeNodeAddr:   ticket.MergeNodeAddr,
			MergeEpoch:      ticket.MergeEpoch,
			SourceNodeAddr:  ticket.SourceNodeAddr,
			SourceEpoch:     ticket.SourceEpoch,
			CandidateBranch: ticket.CandidateBranch,
			TargetBranch:    nonEmpty(res.TargetBranch, ticket.TargetBranch),
			Result:          res,
			ErrorMessage:    ticket.ErrorMessage,
			OccurredAt:      now,
		}

	case report.Result.Status == runner.MergeStatusSucceeded:
		mergedSHA := nonEmpty(report.Result.MergedCommitSHA, report.Result.LatestTargetSHA)
		state.LatestTargetEpoch, state.LatestTargetSHA = domain.AdvanceLatestTarget(
			state.LatestTargetEpoch, state.LatestTargetSHA, ticket.MergeEpoch, mergedSHA)
		ticket.Status = TicketStatusCompleted
		ticket.MergedCommitSHA = report.Result.MergedCommitSHA
		ticket.LatestTargetSHA = nonEmpty(report.Result.LatestTargetSHA, state.LatestTargetSHA)
		ticket.ErrorMessage = ""
		ticket.UpdatedAt = now
		state.History = append(state.History, ticket)

		res := report.Result
		if res.TargetBranch == "" {
			res.TargetBranch = ticket.TargetBranch
		}
		if res.LatestTargetSHA == "" {
			res.LatestTargetSHA = state.LatestTargetSHA
		}
		notice = &MergeCandidateNotification{
			RequestID:       ticket.RequestID,
			RunID:           ticket.RunID,
			MergeNodeAddr:   ticket.MergeNodeAddr,
			MergeEpoch:      ticket.MergeEpoch,
			SourceNodeAddr:  ticket.SourceNodeAddr,
			SourceEpoch:     ticket.SourceEpoch,
			CandidateBranch: ticket.CandidateBranch,
			TargetBranch:    nonEmpty(res.TargetBranch, ticket.TargetBranch),
			Result:          res,
			OccurredAt:      now,
		}

	case report.Result.Status == runner.MergeStatusReworkSource:
		state.LatestTargetEpoch, state.LatestTargetSHA = domain.AdvanceLatestTarget(
			state.LatestTargetEpoch, state.LatestTargetSHA, ticket.MergeEpoch,
			strings.TrimSpace(report.Result.LatestTargetSHA))
		ticket.Status = TicketStatusReworkRequired
		ticket.LatestTargetSHA = nonEmpty(report.Result.LatestTargetSHA, state.LatestTargetSHA)
		ticket.ErrorMessage = report.Result.FailureReport
		ticket.UpdatedAt = now
		state.History = append(state.History, ticket)

		res := report.Result
		if res.TargetBranch == "" {
			res.TargetBranch = ticket.TargetBranch
		}
		if res.LatestTargetSHA == "" {
			res.LatestTargetSHA = state.LatestTargetSHA
		}
		notice = &MergeCandidateNotification{
			RequestID:       ticket.RequestID,
			RunID:           ticket.RunID,
			MergeNodeAddr:   ticket.MergeNodeAddr,
			MergeEpoch:      ticket.MergeEpoch,
			SourceNodeAddr:  ticket.SourceNodeAddr,
			SourceEpoch:     ticket.SourceEpoch,
			CandidateBranch: ticket.CandidateBranch,
			TargetBranch:    nonEmpty(res.TargetBranch, ticket.TargetBranch),
			Result:          res,
			ErrorMessage:    report.Result.FailureReport,
			OccurredAt:      now,
		}

	default:
		ticket.Status = TicketStatusFailed
		ticket.ErrorMessage = fmt.Sprintf("unexpected merge status %q", report.Result.Status)
		ticket.UpdatedAt = now
		state.History = append(state.History, ticket)
		res := report.Result
		if res.TargetBranch == "" {
			res.TargetBranch = ticket.TargetBranch
		}
		if res.LatestTargetSHA == "" {
			res.LatestTargetSHA = state.LatestTargetSHA
		}
		notice = &MergeCandidateNotification{
			RequestID:       ticket.RequestID,
			RunID:           ticket.RunID,
			MergeNodeAddr:   ticket.MergeNodeAddr,
			MergeEpoch:      ticket.MergeEpoch,
			SourceNodeAddr:  ticket.SourceNodeAddr,
			SourceEpoch:     ticket.SourceEpoch,
			CandidateBranch: ticket.CandidateBranch,
			TargetBranch:    nonEmpty(res.TargetBranch, ticket.TargetBranch),
			Result:          res,
			ErrorMessage:    ticket.ErrorMessage,
			OccurredAt:      now,
		}
	}

	if notice != nil {
		appendPendingAckLocked(&state, *notice)
	}
	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	latestSHA := state.LatestTargetSHA
	slotMgr := a.slotManager
	hasQueued := len(state.Queue) > 0
	a.mu.Unlock()

	if (releaseLeaseID != "" || releaseLeaseKey != "") && slotMgr != nil {
		_, _ = slotMgr.ReleaseSlot(ctx, &registry.ReleaseSlotReq{
			LeaseID:  releaseLeaseID,
			LeaseKey: releaseLeaseKey,
		})
	}
	if a.isAsyncMode() {
		if notice != nil {
			a.deliverPendingMergeAcks(ctx)
		}
		if hasQueued {
			a.wakeTryDispatchAsync(ctx, "candidate_done")
		}
	} else {
		if notice != nil {
			a.flushPendingAcks(ctx)
		}
		_ = a.tryDispatchNext(ctx, false)
	}

	return &ReportCandidateResultResp{
		Accepted:        !report.Aborted,
		IgnoredStale:    report.Aborted,
		Status:          ticket.Status,
		LatestTargetSHA: latestSHA,
	}, nil
}

// CancelByRun removes matching PENDING tickets, aborts and releases any matching IN_FLIGHT ticket,
// and immediately dispatches the next remaining uncancelled ticket in the queue.
func (a *MergeActor) CancelByRun(ctx context.Context, req *CancelByRunReq) (*CancelByRunResp, error) {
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

	var (
		needAbort      bool
		abortAppID     string
		abortReqID     string
		releaseLeaseID string
		releaseKey     string
		pendingKeys    []string
	)

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}

	now := a.clock()
	effectiveActorID := a.effectiveActorID()
	remaining := make([]CandidateTicket, 0, len(state.Queue))
	cancelledPending := 0
	for _, t := range state.Queue {
		if matchesCancelFilter(t, runID, mergeAddr, sourceAddr) {
			cancelledPending++
			// The queued ticket's last attempt may still own a registry pending claim; release it
			// so a cancelled head cannot keep denying capacity until the pending TTL expires.
			pendingKeys = append(pendingKeys, mergePendingLeaseKey(effectiveActorID, t))
			c := cloneCandidateTicket(t)
			c.Status = TicketStatusCancelled
			c.ErrorMessage = reason
			c.UpdatedAt = now
			state.History = append(state.History, c)
			continue
		}
		remaining = append(remaining, t)
	}
	state.Queue = remaining

	cancelledInFlight := false
	if state.InFlight != nil && matchesCancelFilter(*state.InFlight, runID, mergeAddr, sourceAddr) {
		cancelledInFlight = true
		c := cloneCandidateTicket(*state.InFlight)
		abortReqID = c.RequestID
		abortAppID = c.WorkerAppID
		releaseLeaseID = c.LeaseID
		releaseKey = c.LeaseKey
		if abortAppID != "" {
			needAbort = true
		}
		c.Status = TicketStatusCancelled
		c.ErrorMessage = reason
		c.LeaseID = ""
		c.LeaseKey = ""
		c.WorkerProcessID = ""
		c.WorkerAppID = ""
		c.UpdatedAt = now
		state.History = append(state.History, c)
		state.InFlight = nil
	}

	if cancelledPending > 0 || cancelledInFlight {
		if err := a.saveStateLocked(ctx, state); err != nil {
			a.mu.Unlock()
			return nil, err
		}
	}
	dispatcher := a.workerDispatcher
	slotMgr := a.slotManager
	a.mu.Unlock()

	abortedWorker := false
	if needAbort && dispatcher != nil {
		abortResp, aErr := dispatcher.AbortMergeCandidate(ctx, abortAppID, daemon.AbortMergeRequest{
			RequestID: abortReqID,
		})
		if aErr == nil && abortResp.Aborted {
			abortedWorker = true
		}
	}
	if releaseLeaseID != "" || releaseKey != "" {
		a.releaseMergeClaim(ctx, slotMgr, releaseLeaseID, releaseKey)
	}
	for _, pendingKey := range pendingKeys {
		a.releaseMergeClaim(ctx, slotMgr, "", pendingKey)
	}
	if a.isAsyncMode() {
		a.deliverPendingMergeAcks(ctx)
		if cancelledInFlight && len(state.Queue) > 0 {
			a.wakeTryDispatchAsync(ctx, "cancel_by_run")
		}
	} else {
		_ = a.tryDispatchNext(ctx, true)
	}

	return &CancelByRunResp{
		CancelledPending:  cancelledPending,
		CancelledInFlight: cancelledInFlight,
		AbortedWorker:     abortedWorker,
		InFlightRequestID: abortReqID,
	}, nil
}

// OnWorkerDead resets an active IN_FLIGHT ticket back to the front of Queue as PENDING when
// its worker is declared DEAD, clears the stale lease, persists state, and re-dispatches.
func (a *MergeActor) OnWorkerDead(ctx context.Context, notice *registry.WorkerDeadNotification) (*OnWorkerDeadResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if notice == nil {
		return nil, errors.New("merge: worker dead notification is nil")
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}

	if state.InFlight == nil {
		a.mu.Unlock()
		return &OnWorkerDeadResp{Handled: false}, nil
	}

	matchesLease := (notice.LeaseID != "" && notice.LeaseID == state.InFlight.LeaseID) ||
		(notice.LeaseID == "" && notice.ProcessID != "" && notice.ProcessID == state.InFlight.WorkerProcessID)
	if !matchesLease {
		reqID := state.InFlight.RequestID
		a.mu.Unlock()
		return &OnWorkerDeadResp{Handled: false, RequestID: reqID}, nil
	}

	ticket := cloneCandidateTicket(*state.InFlight)
	ticket.Status = TicketStatusPending
	ticket.LeaseID = ""
	ticket.LeaseKey = ""
	ticket.WorkerProcessID = ""
	ticket.WorkerAppID = ""
	ticket.ErrorMessage = "worker dead: " + strings.TrimSpace(notice.Reason)
	ticket.UpdatedAt = a.clock()

	state.InFlight = nil
	state.Queue = append([]CandidateTicket{ticket}, state.Queue...)
	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()

	if a.isAsyncMode() {
		a.wakeTryDispatchAsync(ctx, "worker_dead")
		return &OnWorkerDeadResp{
			Handled:   true,
			RequestID: ticket.RequestID,
		}, nil
	}

	_ = a.tryDispatchNext(ctx, false)
	return &OnWorkerDeadResp{
		Handled:   true,
		RequestID: ticket.RequestID,
	}, nil
}

// ReminderCall retries queued dispatch outside the actor mutex and explicitly persists state via Set+Save.
func (a *MergeActor) ReminderCall(reminderName string, _ []byte, _ string, _ string) {
	ctx := context.Background()
	if reminderName == DefaultAckRetryReminderName {
		// The reminder is a fresh actor turn, so delivering from it is out-of-turn with respect
		// to whichever sender queued the acknowledgement. With a relay publisher the reminder
		// only republishes the head (the relay settles it); without one the shipped
		// ClientProvider-only configuration still needs a real delivery route, so flush here.
		if a.relayPublisher != nil {
			a.deliverPendingMergeAcks(ctx)
			return
		}
		a.flushPendingAcks(ctx)
		return
	}
	// The retained-release sweep runs before the queued-dispatch holds below: it must work for a
	// merge queue that was cancelled and stays empty, which is exactly when nothing else would
	// retry the release.
	if reminderName == DefaultClaimReleaseRetryReminderName {
		a.sweepPendingReleases(ctx)
		return
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return
	}
	if state.InFlight != nil || len(state.Queue) == 0 {
		idleEmpty := state.InFlight == nil && len(state.Queue) == 0
		remSched := a.reminderScheduler
		actorID := a.effectiveActorID()
		remName := a.reminderName
		a.mu.Unlock()
		if idleEmpty && remSched != nil && actorID != "" {
			_ = remSched.UnregisterSlotRetryReminder(ctx, ActorType, actorID, remName)
		}
		return
	}
	a.mu.Unlock()

	_ = a.tryDispatchNext(ctx, false)
}

func appendPendingAckLocked(state *persistedMergeState, notice MergeCandidateNotification) {
	for _, pending := range state.PendingAcks {
		if notice.RequestID != "" && pending.RequestID == notice.RequestID {
			return
		}
	}
	state.PendingAcks = append(state.PendingAcks, notice)
}

func (a *MergeActor) scheduleAckRetry(ctx context.Context) {
	remSched := a.reminderScheduler
	actorID := a.effectiveActorID()
	if remSched == nil || actorID == "" {
		return
	}
	_ = remSched.RegisterSlotRetryReminder(
		ctx,
		ActorType,
		actorID,
		DefaultAckRetryReminderName,
		protocol.DefaultRelayWakeDelay,
		protocol.DefaultOutboxRetryPeriod,
	)
}

func (a *MergeActor) scheduleSlotRetryWake(ctx context.Context) {
	remSched := a.reminderScheduler
	actorID := a.effectiveActorID()
	if remSched == nil || actorID == "" {
		return
	}
	_ = remSched.RegisterSlotRetryReminder(
		ctx,
		ActorType,
		actorID,
		a.reminderName,
		protocol.DefaultRelayWakeDelay,
		a.slotRetryInterval,
	)
}

// flushPendingAcks retries durable merge notices one at a time. Every Run call gets
// an independent 30-second context and the frozen outbox table decides whether the
// item is cleared or retained.
func (a *MergeActor) flushPendingAcks(ctx context.Context) protocol.AckVerdict {
	for {
		a.mu.Lock()
		state, err := a.loadStateLocked(ctx)
		if err != nil {
			// A corrupt durable row is reported, never dropped: keep the retry timer armed so
			// the next turn surfaces the same failure instead of parking the outbox.
			a.mu.Unlock()
			a.scheduleAckRetry(ctx)
			return protocol.AckRetryableError
		}
		if len(state.PendingAcks) == 0 {
			remSched := a.reminderScheduler
			actorID := a.effectiveActorID()
			a.mu.Unlock()
			if remSched != nil && actorID != "" {
				_ = remSched.UnregisterSlotRetryReminder(ctx, ActorType, actorID, DefaultAckRetryReminderName)
			}
			return protocol.AckAccepted
		}
		notice := state.PendingAcks[0]
		// Stamp the authoritative target tip on the delivered copy. MergeActor owns
		// state.LatestTargetSHA and RunActor must never call back into MergeActor (issue #16);
		// the durable PendingAcks row stays untouched so RequestID clearing is unchanged.
		outgoing := notice
		if notice.Result.Status == runner.MergeStatusSucceeded &&
			strings.TrimSpace(state.LatestTargetSHA) != "" &&
			notice.MergeEpoch == state.LatestTargetEpoch {
			// TrimSpace only decides whether the tip is blank; the authoritative SHA is
			// delivered byte-for-byte so the consumer's verbatim-tip invariant holds.
			outgoing.Result.LatestTargetSHA = state.LatestTargetSHA
		}
		notifier := a.runNotifier
		a.mu.Unlock()

		if notifier == nil {
			a.scheduleAckRetry(ctx)
			return protocol.AckRetryableError
		}

		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		resp, notifyErr := notifier.OnMergeCandidateResult(stepCtx, outgoing)
		cancel()
		verdict := ClassifyMergeAck(resp, notifyErr)
		directive := protocol.LookupOutboxTransition(
			protocol.BoundaryMergeToRun,
			protocol.OutboxPendingAck,
			verdict,
		)

		a.mu.Lock()
		current, loadErr := a.loadStateLocked(ctx)
		if loadErr != nil {
			a.mu.Unlock()
			return protocol.AckRetryableError
		}
		changed := false
		if directive.ClearOutboxItem {
			filtered := current.PendingAcks[:0]
			for _, pending := range current.PendingAcks {
				if pending.RequestID == notice.RequestID {
					changed = true
					continue
				}
				filtered = append(filtered, pending)
			}
			current.PendingAcks = filtered
		}
		if changed {
			if err := a.saveStateLocked(ctx, current); err != nil {
				a.mu.Unlock()
				return protocol.AckRetryableError
			}
		}
		empty := len(current.PendingAcks) == 0
		remSched := a.reminderScheduler
		actorID := a.effectiveActorID()
		a.mu.Unlock()

		if empty {
			if remSched != nil && actorID != "" {
				_ = remSched.UnregisterSlotRetryReminder(ctx, ActorType, actorID, DefaultAckRetryReminderName)
			}
		} else if directive.EnsureRetryTimer {
			a.scheduleAckRetry(ctx)
		}

		if directive.EnsureRetryTimer {
			return verdict
		}
	}
}

// GetState returns a defensive snapshot of the MergeActor's queue, IN_FLIGHT ticket, and LatestTargetSHA.
func (a *MergeActor) GetState(ctx context.Context, _ *GetMergeStateReq) (*GetMergeStateResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	var inFlight *CandidateTicket
	if state.InFlight != nil {
		cp := cloneCandidateTicket(*state.InFlight)
		inFlight = &cp
	}
	return &GetMergeStateResp{
		RepoURL:         state.RepoURL,
		TargetBranch:    state.TargetBranch,
		LatestTargetSHA: state.LatestTargetSHA,
		InFlight:        inFlight,
		Queue:           cloneCandidateTickets(state.Queue),
		History:         cloneCandidateTickets(state.History),
	}, nil
}

func (a *MergeActor) tryDispatchNext(ctx context.Context, asyncNotify bool) error {
	a.mu.Lock()
	if a.dispatching {
		a.dispatchWake = true
		a.mu.Unlock()
		return nil
	}
	a.dispatching = true
	slotMgr := a.slotManager
	a.mu.Unlock()

	// Retry claim releases that a previous cancellation could not confirm, so a transient registry
	// failure delays a cancelled claim's release by one dispatch instead of until the pending TTL.
	a.flushPendingReleases(ctx, slotMgr)

	for {
		a.mu.Lock()
		a.dispatchWake = false
		state, err := a.loadStateLocked(ctx)
		if err != nil {
			a.dispatching = false
			a.mu.Unlock()
			return err
		}
		if state.InFlight != nil {
			a.dispatching = false
			a.mu.Unlock()
			return nil
		}
		if len(state.Queue) == 0 {
			remSched := a.reminderScheduler
			actorID := a.effectiveActorID()
			remName := a.reminderName
			a.dispatching = false
			a.mu.Unlock()
			if remSched != nil && actorID != "" {
				_ = remSched.UnregisterSlotRetryReminder(ctx, ActorType, actorID, remName)
			}
			return nil
		}

		ticket := cloneCandidateTicket(state.Queue[0])
		regKey := branchRegKey(ticket.RunID, ticket.MergeNodeAddr, ticket.MergeEpoch)
		needRegisterBranch := !a.isAsyncMode() && !state.RegisteredMergeBranches[regKey]
		latestSHA := state.LatestTargetSHA
		latestEpoch := state.LatestTargetEpoch
		actorID := a.effectiveActorID()
		cfgResolver := a.configResolver
		slotMgr := a.slotManager
		dispatcher := a.workerDispatcher
		notifier := a.runNotifier
		remSched := a.reminderScheduler
		retryInterval := a.slotRetryInterval
		remName := a.reminderName
		a.mu.Unlock()

		// Step 1: Resolve minimal managed env + Git credentials outside actor mutex.
		keys := collectRequiredKeys(ticket)
		var resolvedEnv map[string]string
		var secretKeys []string
		if len(keys) > 0 {
			if cfgResolver == nil {
				a.failHeadTicket(ctx, ticket.RequestID, "merge: config resolver unavailable for required keys", notifier, asyncNotify)
				continue
			}
			resResp, resErr := cfgResolver.ResolveForNode(ctx, &config.ResolveForNodeReq{
				RunID:        ticket.RunID,
				Namespace:    ticket.Namespace,
				RunOverrides: maps.Clone(ticket.RunOverrides),
				Keys:         keys,
			})
			if resErr != nil {
				a.failHeadTicket(ctx, ticket.RequestID, fmt.Sprintf("resolve merge credentials: %v", resErr), notifier, asyncNotify)
				continue
			}
			if resResp == nil || len(resResp.MissingKeys) > 0 {
				var missing []string
				if resResp != nil {
					missing = resResp.MissingKeys
				}
				a.failHeadTicket(ctx, ticket.RequestID, fmt.Sprintf("missing required managed env/secret keys: %s", strings.Join(missing, ", ")), notifier, asyncNotify)
				continue
			}
			resolvedEnv = maps.Clone(resResp.Values)
			secretKeys = slices.Clone(resResp.SecretKeys)
		}

		// Step 2: Register KindMergeBranch in the RunActor ledger BEFORE dispatching. Every merge
		// node targets the Run-exclusive managed branch, so registration is unconditional.
		if needRegisterBranch && notifier != nil {
			pinBase := strings.TrimSpace(ticket.BaseSHA)
			if pinBase == "" && (latestEpoch == 0 || latestEpoch == ticket.MergeEpoch) {
				pinBase = latestSHA
			}
			if regErr := notifier.RegisterManagedBranch(ctx, RegisterManagedBranchReq{
				RunID:    ticket.RunID,
				NodeAddr: ticket.MergeNodeAddr,
				Epoch:    ticket.MergeEpoch,
				RepoURL:  ticket.RepoURL,
				Branch:   ticket.TargetBranch,
				BaseSHA:  pinBase,
				Kind:     git.KindMergeBranch,
			}); regErr != nil {
				a.failHeadTicket(ctx, ticket.RequestID, fmt.Sprintf("register merge branch %q: %v", ticket.TargetBranch, regErr), notifier, asyncNotify)
				continue
			}

			a.mu.Lock()
			state, err = a.loadStateLocked(ctx)
			if err != nil {
				a.dispatching = false
				a.mu.Unlock()
				return err
			}
			state.RegisteredMergeBranches[regKey] = true
			if err := a.saveStateLocked(ctx, state); err != nil {
				a.dispatching = false
				a.mu.Unlock()
				return err
			}
			a.mu.Unlock()
		}

		// Step 3: Claim least-load worker slot outside actor mutex.
		if slotMgr == nil {
			a.failHeadTicket(ctx, ticket.RequestID, "merge: slot manager unavailable", notifier, asyncNotify)
			continue
		}
		nextAttempt := ticket.Attempt + 1
		leaseKey := mergePendingLeaseKey(actorID, ticket)
		requireHostSandbox := strings.TrimSpace(ticket.Sandbox.Runtime) == sandboxspec.HostRuntime
		requiredArch := ticket.RequiredArch
		if requireHostSandbox {
			// The merge runs directly on the worker machine, so the container platform arch does
			// not constrain which worker may serve it.
			requiredArch = ""
		}
		demand := mergeSandboxResourceDemand(ticket.Sandbox)
		claimResp, claimErr := slotMgr.ClaimSlot(ctx, &registry.ClaimSlotReq{
			LeaseKey:           leaseKey,
			OwnerActorType:     ActorType,
			OwnerActorID:       actorID,
			RequiredArch:       requiredArch,
			RequireHostSandbox: requireHostSandbox,
			RunID:              ticket.RunID,
			NodeAddr:           ticket.MergeNodeAddr,
			MilliCPU:           demand.MilliCPU,
			MemoryBytes:        demand.MemoryBytes,
			RequestedDevices:   demand.Devices,
			Constraints:        demand.Constraints,
			Affinities:         demand.Affinities,
		})
		if claimErr != nil || claimResp == nil || !claimResp.Granted {
			a.mu.Lock()
			headChanged := false
			stillQueued := true
			if stCheck, sErr := a.loadStateLocked(ctx); sErr == nil {
				stillQueued = mergeTicketQueued(stCheck, ticket.RequestID)
				headChanged = len(stCheck.Queue) > 0 && stCheck.Queue[0].RequestID != ticket.RequestID
			}
			a.dispatchWake = false
			a.mu.Unlock()
			if !stillQueued {
				// The ticket was cancelled while ClaimSlot was in flight, so the pending claim this
				// call just created has no owner left to release it: release it here (FR-019).
				// Dispatch ownership must be held until the loop exits: clearing `dispatching` here
				// lets a second loop request the same idempotent claim key for the next ticket, and
				// whichever loop loses then releases the lease the winner is actively using.
				a.releaseMergeClaim(ctx, slotMgr, "", leaseKey)
				continue
			}
			if remSched != nil && actorID != "" {
				retryDelay := mergeSlotRetryDelay(claimResp, retryInterval)
				_ = remSched.RegisterSlotRetryReminder(ctx, ActorType, actorID, remName, retryDelay, retryDelay)
			}
			if !headChanged {
				a.mu.Lock()
				a.dispatching = false
				a.mu.Unlock()
				return nil
			}
			continue
		}

		// Step 4: Commit IN_FLIGHT + LeaseID BEFORE calling RunMergeCandidate so immediate callbacks match.
		a.mu.Lock()
		state, err = a.loadStateLocked(ctx)
		if err != nil {
			a.dispatching = false
			a.mu.Unlock()
			_, _ = slotMgr.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: claimResp.LeaseID, LeaseKey: claimResp.LeaseKey})
			return err
		}
		if state.InFlight != nil {
			a.dispatching = false
			a.mu.Unlock()
			_, _ = slotMgr.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: claimResp.LeaseID, LeaseKey: claimResp.LeaseKey})
			return nil
		}
		if len(state.Queue) == 0 || state.Queue[0].RequestID != ticket.RequestID {
			a.mu.Unlock()
			_, _ = slotMgr.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: claimResp.LeaseID, LeaseKey: claimResp.LeaseKey})
			continue
		}

		committed := cloneCandidateTicket(state.Queue[0])
		state.Queue = state.Queue[1:]
		committed.Status = TicketStatusInFlight
		committed.Attempt = nextAttempt
		committed.LeaseID = claimResp.LeaseID
		committed.LeaseKey = claimResp.LeaseKey
		committed.WorkerProcessID = claimResp.ProcessID
		committed.WorkerAppID = claimResp.AppID
		committed.AllocatedDevices = slices.Clone(claimResp.DeviceIDs)
		committed.ErrorMessage = ""
		committed.UpdatedAt = a.clock()
		state.InFlight = &committed
		if err := a.saveStateLocked(ctx, state); err != nil {
			a.dispatching = false
			a.mu.Unlock()
			_, _ = slotMgr.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: claimResp.LeaseID, LeaseKey: claimResp.LeaseKey})
			return err
		}
		a.mu.Unlock()

		if dispatcher == nil {
			_, _ = slotMgr.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: claimResp.LeaseID, LeaseKey: claimResp.LeaseKey})
			var failedNotice *MergeCandidateNotification
			a.mu.Lock()
			if st, lerr := a.loadStateLocked(ctx); lerr == nil && st.InFlight != nil && st.InFlight.RequestID == committed.RequestID {
				st.InFlight = nil
				committed.Status = TicketStatusFailed
				committed.ErrorMessage = "merge: worker dispatcher unavailable"
				committed.UpdatedAt = a.clock()
				st.History = append(st.History, committed)
				failedNotice = &MergeCandidateNotification{
					RequestID:       committed.RequestID,
					RunID:           committed.RunID,
					MergeNodeAddr:   committed.MergeNodeAddr,
					MergeEpoch:      committed.MergeEpoch,
					SourceNodeAddr:  committed.SourceNodeAddr,
					SourceEpoch:     committed.SourceEpoch,
					CandidateBranch: committed.CandidateBranch,
					TargetBranch:    committed.TargetBranch,
					ErrorMessage:    "merge: worker dispatcher unavailable",
					OccurredAt:      a.clock(),
				}
				appendPendingAckLocked(&st, *failedNotice)
				_ = a.saveStateLocked(ctx, st)
			}
			a.mu.Unlock()
			if failedNotice != nil {
				if a.isAsyncMode() {
					a.deliverPendingMergeAcks(ctx)
				} else {
					a.flushPendingAcks(ctx)
				}
			}
			continue
		}

		runReq := buildRunMergeCandidateRequest(actorID, committed, claimResp, resolvedEnv, secretKeys, a.presignedGetURLs(ctx, committed.PlanBlobKey))
		runResp, runErr := dispatcher.RunMergeCandidate(ctx, claimResp.AppID, runReq)
		if runErr != nil || !runResp.Accepted {
			errMsg := "worker rejected run_merge_candidate"
			if runErr != nil {
				errMsg = runErr.Error()
			}
			_, _ = slotMgr.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: claimResp.LeaseID, LeaseKey: claimResp.LeaseKey})
			_, _ = slotMgr.ReportSuspect(ctx, &registry.ReportSuspectReq{ProcessID: claimResp.ProcessID, Reason: errMsg})

			a.mu.Lock()
			st, lerr := a.loadStateLocked(ctx)
			if lerr == nil && st.InFlight != nil && st.InFlight.RequestID == committed.RequestID && st.InFlight.LeaseID == claimResp.LeaseID {
				requeued := cloneCandidateTicket(*st.InFlight)
				requeued.Status = TicketStatusPending
				requeued.LeaseID = ""
				requeued.LeaseKey = ""
				requeued.WorkerProcessID = ""
				requeued.WorkerAppID = ""
				requeued.ErrorMessage = errMsg
				requeued.UpdatedAt = a.clock()
				st.InFlight = nil
				st.Queue = append([]CandidateTicket{requeued}, st.Queue...)
				_ = a.saveStateLocked(ctx, st)
			}
			a.mu.Unlock()

			if remSched != nil && actorID != "" {
				_ = remSched.RegisterSlotRetryReminder(ctx, ActorType, actorID, remName, retryInterval, retryInterval)
			}
			a.mu.Lock()
			a.dispatchWake = false
			a.dispatching = false
			a.mu.Unlock()
			return nil
		}

		if remSched != nil && actorID != "" {
			_ = remSched.UnregisterSlotRetryReminder(ctx, ActorType, actorID, remName)
		}

		a.mu.Lock()
		wake := a.dispatchWake
		a.dispatchWake = false
		if !wake {
			a.dispatching = false
			a.mu.Unlock()
			return nil
		}
		a.mu.Unlock()
	}
}

func (a *MergeActor) failHeadTicket(ctx context.Context, expectedReqID, errMsg string, notifier RunMergeNotifier, asyncNotify bool) {
	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return
	}
	if len(state.Queue) == 0 || state.Queue[0].RequestID != expectedReqID {
		a.mu.Unlock()
		return
	}
	failed := cloneCandidateTicket(state.Queue[0])
	state.Queue = state.Queue[1:]
	now := a.clock()
	failed.Status = TicketStatusFailed
	failed.ErrorMessage = errMsg
	failed.UpdatedAt = now
	state.History = append(state.History, failed)
	latestSHA := state.LatestTargetSHA
	notice := MergeCandidateNotification{
		RequestID:       failed.RequestID,
		RunID:           failed.RunID,
		MergeNodeAddr:   failed.MergeNodeAddr,
		MergeEpoch:      failed.MergeEpoch,
		SourceNodeAddr:  failed.SourceNodeAddr,
		SourceEpoch:     failed.SourceEpoch,
		CandidateBranch: failed.CandidateBranch,
		TargetBranch:    failed.TargetBranch,
		Result: runner.MergeCandidateResult{
			TargetBranch:    failed.TargetBranch,
			LatestTargetSHA: latestSHA,
		},
		ErrorMessage: errMsg,
		OccurredAt:   now,
	}
	appendPendingAckLocked(&state, notice)
	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()

	if a.isAsyncMode() {
		a.deliverPendingMergeAcks(ctx)
	} else {
		a.flushPendingAcks(ctx)
	}
}

func (a *MergeActor) snapshotTicket(ctx context.Context, requestID string) (CandidateTicket, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return CandidateTicket{}, false
	}
	if state.InFlight != nil && state.InFlight.RequestID == requestID {
		return cloneCandidateTicket(*state.InFlight), true
	}
	for _, t := range state.Queue {
		if t.RequestID == requestID {
			return cloneCandidateTicket(t), true
		}
	}
	for i := len(state.History) - 1; i >= 0; i-- {
		if state.History[i].RequestID == requestID {
			return cloneCandidateTicket(state.History[i]), true
		}
	}
	return CandidateTicket{}, false
}

func (a *MergeActor) effectiveActorID() string {
	return strings.TrimSpace(a.ID())
}

// isAsyncMode reports whether the actor owns a relay publisher or a Dapr client. Only the
// pure in-memory test rig (both nil) keeps the legacy synchronous dispatch/ack behaviour.
func (a *MergeActor) isAsyncMode() bool {
	return a.relayPublisher != nil || a.clientProvider != nil
}

// wakeTryDispatchAsync schedules the dispatch turn without running it inline. The slot retry
// reminder is always registered as the durable fallback for a lost pubsub signal.
func (a *MergeActor) wakeTryDispatchAsync(ctx context.Context, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	a.scheduleSlotRetryWake(ctx)
	actorID := a.effectiveActorID()
	if a.relayPublisher != nil && actorID != "" {
		_ = a.relayPublisher.PublishWake(ctx, protocol.WakeEnvelope{
			TargetActorType: ActorType,
			TargetActorID:   actorID,
			TargetMethod:    "TryDispatch",
			Reason:          reason,
		})
	}
}

// deliverPendingMergeAcks publishes exactly the head durable acknowledgement. It never loops
// and never calls RunActor inline: the relay settles the head through AckOutbox, which relays
// the next head. With a Dapr client but no relay publisher the reminder owns redelivery, and
// with no async boundary at all the legacy synchronous flush is preserved.
func (a *MergeActor) deliverPendingMergeAcks(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		// A corrupt durable row must never be rewritten away; keep the retry timer armed so the
		// redelivery path keeps reporting the corruption instead of parking the outbox forever.
		a.mu.Unlock()
		a.scheduleAckRetry(ctx)
		return
	}
	if len(state.PendingAcks) == 0 {
		remSched := a.reminderScheduler
		actorID := a.effectiveActorID()
		a.mu.Unlock()
		if remSched != nil && actorID != "" {
			_ = remSched.UnregisterSlotRetryReminder(ctx, ActorType, actorID, DefaultAckRetryReminderName)
		}
		return
	}
	notice := state.PendingAcks[0]
	latestSHA := state.LatestTargetSHA
	latestEpoch := state.LatestTargetEpoch
	actorID := a.effectiveActorID()
	publisher := a.relayPublisher
	clientProvider := a.clientProvider
	a.mu.Unlock()

	if publisher == nil {
		if clientProvider != nil {
			a.scheduleAckRetry(ctx)
			return
		}
		a.flushPendingAcks(ctx)
		return
	}

	a.scheduleAckRetry(ctx)
	env, err := buildMergeOutboxEnvelope(actorID, notice, latestSHA, latestEpoch)
	if err != nil {
		return
	}
	_ = publisher.PublishOutbox(ctx, env)
}

// AckOutbox settles one delivered outbox envelope. It clears only the row whose deterministic
// MessageID matches, relays the new head when one remains, and unregisters the retry reminder
// once the durable outbox is empty.
func (a *MergeActor) AckOutbox(ctx context.Context, req *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("merge: ack outbox request is nil")
	}

	directive := protocol.LookupOutboxTransition(
		protocol.BoundaryMergeToRun,
		protocol.OutboxPendingAck,
		req.Verdict,
	)
	if !directive.ClearOutboxItem {
		// A retryable verdict keeps the durable row untouched but must re-arm the retry timer,
		// otherwise a consumed reminder can leave the head stranded forever.
		if directive.EnsureRetryTimer {
			a.scheduleAckRetry(ctx)
		}
		a.mu.Lock()
		pending, err := a.loadStateLocked(ctx)
		a.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return &protocol.AckOutboxResp{Cleared: false, Empty: len(pending.PendingAcks) == 0}, nil
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	changed := false
	filtered := make([]MergeCandidateNotification, 0, len(state.PendingAcks))
	for _, pending := range state.PendingAcks {
		if mergeOutboxMessageID(pending) == req.MessageID {
			changed = true
			continue
		}
		filtered = append(filtered, pending)
	}
	if changed {
		state.PendingAcks = filtered
		if err := a.saveStateLocked(ctx, state); err != nil {
			a.mu.Unlock()
			return nil, err
		}
	}
	empty := len(state.PendingAcks) == 0
	remSched := a.reminderScheduler
	actorID := a.effectiveActorID()
	a.mu.Unlock()

	if empty {
		if remSched != nil && actorID != "" {
			_ = remSched.UnregisterSlotRetryReminder(ctx, ActorType, actorID, DefaultAckRetryReminderName)
		}
	} else if changed {
		a.deliverPendingMergeAcks(ctx)
	}
	return &protocol.AckOutboxResp{Cleared: changed, Empty: empty}, nil
}

// TryDispatch is the wake-driven dispatch turn. It runs the dispatch loop outside any
// sender's turn lock and reports that the turn ran.
func (a *MergeActor) TryDispatch(ctx context.Context, _ *TryDispatchReq) (*TryDispatchResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	_ = a.tryDispatchNext(ctx, false)
	return &TryDispatchResp{Dispatched: true}, nil
}

func (a *MergeActor) loadStateLocked(ctx context.Context) (persistedMergeState, error) {
	sm := a.GetStateManager()
	if sm == nil {
		return persistedMergeState{}, errors.New("merge: actor state manager not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	exists, err := sm.Contains(ctx, mergeEnvelopeKey)
	if err != nil {
		return persistedMergeState{}, fmt.Errorf("merge: check actor state: %w", err)
	}
	if !exists {
		st := persistedMergeState{}
		st.ensureDefaults()
		return st, nil
	}
	var env actorrt.PersistedEnvelope[mergeCtrl, persistedMergeState]
	if err := sm.Get(ctx, mergeEnvelopeKey, &env); err != nil {
		return persistedMergeState{}, fmt.Errorf("merge: load actor state: %w", err)
	}
	doc := env.Domain
	// Fail closed: a corrupt durable row must surface as a load error so no caller can save a
	// truncated outbox over it. Nothing below writes to the store, so the row survives.
	notices, err := mergeNoticesFromOutbox(env.Outbox)
	if err != nil {
		return persistedMergeState{}, err
	}
	doc.PendingAcks = notices
	doc.ensureDefaults()
	return doc.clone(), nil
}

func (a *MergeActor) saveStateLocked(ctx context.Context, state persistedMergeState) error {
	sm := a.GetStateManager()
	if sm == nil {
		return errors.New("merge: actor state manager not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	domainState := state.clone()
	domainState.PendingAcks = nil
	rows, err := mergeDurableOutboxRows(a.effectiveActorID(), state.PendingAcks)
	if err != nil {
		return fmt.Errorf("merge: build actor outbox: %w", err)
	}
	env := actorrt.PersistedEnvelope[mergeCtrl, persistedMergeState]{
		Control: mergeCtrlFromState(state),
		Domain:  domainState,
		Outbox:  rows,
	}
	if err := sm.Set(ctx, mergeEnvelopeKey, env); err != nil {
		sm.Flush(ctx)
		return fmt.Errorf("merge: stage actor state: %w", err)
	}
	if err := sm.Save(ctx); err != nil {
		sm.Flush(ctx)
		return fmt.Errorf("merge: save actor state: %w", err)
	}
	return nil
}

func findActiveOrTerminalTicket(state persistedMergeState, runID, mergeAddr string, mergeEpoch uint64, sourceAddr string, sourceEpoch uint64) (CandidateTicket, bool) {
	wanted := domain.NormalizeKey(domain.TicketKey{
		RunID:          runID,
		MergeNodeAddr:  mergeAddr,
		MergeEpoch:     mergeEpoch,
		SourceNodeAddr: sourceAddr,
		SourceEpoch:    sourceEpoch,
	})
	matches := func(t CandidateTicket) bool {
		return wanted.Matches(ticketKeyOf(t))
	}
	if state.InFlight != nil && matches(*state.InFlight) {
		return cloneCandidateTicket(*state.InFlight), true
	}
	for _, t := range state.Queue {
		if matches(t) {
			return cloneCandidateTicket(t), true
		}
	}
	for i := len(state.History) - 1; i >= 0; i-- {
		t := state.History[i]
		if (t.Status == TicketStatusCompleted || t.Status == TicketStatusReworkRequired || t.Status == TicketStatusFailed) && matches(t) {
			return cloneCandidateTicket(t), true
		}
	}
	return CandidateTicket{}, false
}

func matchesCancelFilter(t CandidateTicket, runID, mergeAddr, sourceAddr string) bool {
	// CancelByRun always pins the run; the two node addresses are optional wildcards.
	filter := domain.CancelFilter{RunID: runID, MergeNodeAddr: mergeAddr, SourceNodeAddr: sourceAddr}
	return filter.Matches(ticketKeyOf(t))
}

func ticketKeyOf(t CandidateTicket) domain.TicketKey {
	return domain.TicketKey{
		RunID:          t.RunID,
		MergeNodeAddr:  t.MergeNodeAddr,
		MergeEpoch:     t.MergeEpoch,
		SourceNodeAddr: t.SourceNodeAddr,
		SourceEpoch:    t.SourceEpoch,
	}
}

func branchRegKey(runID, mergeNodeAddr string, mergeEpoch uint64) string {
	return runID + "\x00" + mergeNodeAddr + "\x00" + strconv.FormatUint(mergeEpoch, 10)
}

func collectRequiredKeys(t CandidateTicket) []string {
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

func buildRunMergeCandidateRequest(actorID string, t CandidateTicket, claim *registry.ClaimSlotResp, resolvedEnv map[string]string, secretKeys []string, presignedGetURLs map[string]string) daemon.RunMergeCandidateRequest {
	return daemon.RunMergeCandidateRequest{
		ProcessID:          claim.ProcessID,
		MergeActorID:       actorID,
		RequestID:          t.RequestID,
		LeaseID:            claim.LeaseID,
		LeaseKey:           claim.LeaseKey,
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
		AllocatedDevices: slices.Clone(claim.AllocatedDevices),
		PlanBlobKey:      t.PlanBlobKey,
		PlanSHA256:       t.PlanSHA256,
		BundlePath:       t.BundlePath,
		ImportsDir:       t.ImportsDir,
		PresignedGetURLs: presignedGetURLs,
	}
}

// presignedGetURLs mints a read URL for the plan artifact when the merge actor's
// blob store supports presigning. Errors are ignored so non-presigning stores and
// transient signing failures never block a merge dispatch.
func (a *MergeActor) presignedGetURLs(ctx context.Context, planBlobKey string) map[string]string {
	presigner, ok := a.blobStore.(blob.Presigner)
	if !ok || strings.TrimSpace(planBlobKey) == "" {
		return nil
	}
	out, err := presigner.PresignGet(ctx, planBlobKey, blob.DefaultPresignTTL)
	if err != nil || out.URL == "" {
		return nil
	}
	return map[string]string{planBlobKey: out.URL}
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

func cloneCandidateTicket(t CandidateTicket) CandidateTicket {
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
	return cp
}

func cloneCandidateTickets(src []CandidateTicket) []CandidateTicket {
	if len(src) == 0 {
		return nil
	}
	out := make([]CandidateTicket, len(src))
	for i, t := range src {
		out[i] = cloneCandidateTicket(t)
	}
	return out
}

// Dapr production boundary implementations.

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

func (n *daprRunMergeNotifier) RegisterManagedBranch(ctx context.Context, req RegisterManagedBranchReq) error {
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

func (n *daprRunMergeNotifier) OnMergeCandidateResult(ctx context.Context, notice MergeCandidateNotification) (*MergeAckResult, error) {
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
	var ack MergeAckResult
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
	EnqueueCandidate      func(context.Context, *EnqueueCandidateReq) (*EnqueueCandidateResp, error)
	ReportCandidateResult func(context.Context, *daemon.MergeOutcomeReport) (*ReportCandidateResultResp, error)
	CancelByRun           func(context.Context, *CancelByRunReq) (*CancelByRunResp, error)
	OnWorkerDead          func(context.Context, *registry.WorkerDeadNotification) (*OnWorkerDeadResp, error)
	GetState              func(context.Context, *GetMergeStateReq) (*GetMergeStateResp, error)
	Recover               func(context.Context, *RecoverReq) (*RecoverResp, error)
}

// Type implements actor.Client.
func (c *ClientStub) Type() string {
	return ActorType
}

// ID implements actor.Client.
func (c *ClientStub) ID() string {
	return c.ActorID
}

// NewClientStub constructs a ClientStub for actorID bound to client via ImplActorClientStub.
func NewClientStub(actorID string, client daprclient.Client) *ClientStub {
	stub := &ClientStub{ActorID: actorID}
	if client != nil {
		client.ImplActorClientStub(stub)
	}
	return stub
}

// NewClientStubForTarget computes MergeActorID(repoURL, effectiveTargetBranch) and constructs a bound ClientStub.
func NewClientStubForTarget(repoURL, effectiveTargetBranch string, client daprclient.Client) (*ClientStub, error) {
	actorID, err := MergeActorID(repoURL, effectiveTargetBranch)
	if err != nil {
		return nil, err
	}
	return NewClientStub(actorID, client), nil
}

// mergeTicketQueued reports whether requestID is still a pending ticket in the queue. It is the
// cancellation race guard: a claim created for a ticket that left the queue has no owner left to
// release it.
func mergeTicketQueued(state persistedMergeState, requestID string) bool {
	for _, t := range state.Queue {
		if t.RequestID == requestID {
			return true
		}
	}
	return false
}

// releaseMergeClaim releases one registry claim, retrying transient failures. A cancelled ticket
// whose claim outlives the cancellation would keep denying capacity until the pending TTL (FR-019),
// so a release that keeps failing is retained in actor state and retried on the next dispatch.
func (a *MergeActor) releaseMergeClaim(ctx context.Context, slotMgr SlotManager, leaseID, leaseKey string) bool {
	if leaseID == "" && leaseKey == "" {
		return true
	}
	if slotMgr == nil {
		a.retainPendingRelease(ctx, leaseKey)
		return false
	}
	var err error
	for attempt := 0; attempt < mergeReleaseClaimAttempts; attempt++ {
		_, err = slotMgr.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: leaseID, LeaseKey: leaseKey})
		if err == nil {
			a.clearPendingRelease(ctx, leaseKey)
			return true
		}
	}
	a.retainPendingRelease(ctx, leaseKey)
	return false
}

// retainPendingRelease records a claim key whose release still failed so a later dispatch retries it.
func (a *MergeActor) retainPendingRelease(ctx context.Context, leaseKey string) {
	if leaseKey == "" {
		return
	}
	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return
	}
	for _, existing := range state.PendingReleaseKeys {
		if existing == leaseKey {
			a.mu.Unlock()
			a.scheduleClaimReleaseRetry(ctx)
			return
		}
	}
	state.PendingReleaseKeys = append(state.PendingReleaseKeys, leaseKey)
	_ = a.saveStateLocked(ctx, state)
	a.mu.Unlock()
	a.scheduleClaimReleaseRetry(ctx)
}

// scheduleClaimReleaseRetry arms the retained-release sweep so a cancelled queue that stays empty
// still hands its claim back inside the pending-claim TTL instead of waiting for unrelated work.
func (a *MergeActor) scheduleClaimReleaseRetry(ctx context.Context) {
	a.mu.Lock()
	remSched := a.reminderScheduler
	actorID := a.effectiveActorID()
	a.mu.Unlock()
	if remSched == nil || actorID == "" {
		return
	}
	_ = remSched.RegisterSlotRetryReminder(
		ctx,
		ActorType,
		actorID,
		DefaultClaimReleaseRetryReminderName,
		mergeClaimReleaseRetryInterval,
		mergeClaimReleaseRetryInterval,
	)
}

// sweepPendingReleases retries retained claim releases and disarms the sweep reminder once every
// key is confirmed gone.
func (a *MergeActor) sweepPendingReleases(ctx context.Context) {
	a.mu.Lock()
	slotMgr := a.slotManager
	a.mu.Unlock()
	a.flushPendingReleases(ctx, slotMgr)

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	drained := err == nil && len(state.PendingReleaseKeys) == 0
	remSched := a.reminderScheduler
	actorID := a.effectiveActorID()
	a.mu.Unlock()
	if !drained || remSched == nil || actorID == "" {
		return
	}
	_ = remSched.UnregisterSlotRetryReminder(ctx, ActorType, actorID, DefaultClaimReleaseRetryReminderName)
}

// clearPendingRelease drops a retained key once its claim is confirmed gone.
func (a *MergeActor) clearPendingRelease(ctx context.Context, leaseKey string) {
	if leaseKey == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return
	}
	kept := state.PendingReleaseKeys[:0]
	removed := false
	for _, existing := range state.PendingReleaseKeys {
		if existing == leaseKey {
			removed = true
			continue
		}
		kept = append(kept, existing)
	}
	if !removed {
		return
	}
	state.PendingReleaseKeys = kept
	_ = a.saveStateLocked(ctx, state)
}

// flushPendingReleases retries retained claim releases and keeps only the keys the registry still
// rejects, so a transient failure delays a cancelled claim's release by one dispatch at most.
func (a *MergeActor) flushPendingReleases(ctx context.Context, slotMgr SlotManager) {
	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	keys := append([]string(nil), state.PendingReleaseKeys...)
	a.mu.Unlock()
	if err != nil || len(keys) == 0 {
		return
	}
	remaining := make([]string, 0, len(keys))
	for _, key := range keys {
		if slotMgr == nil {
			remaining = append(remaining, key)
			continue
		}
		var releaseErr error
		for attempt := 0; attempt < mergeReleaseClaimAttempts; attempt++ {
			if _, releaseErr = slotMgr.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseKey: key}); releaseErr == nil {
				break
			}
		}
		if releaseErr != nil {
			remaining = append(remaining, key)
		}
	}
	a.mu.Lock()
	if latest, loadErr := a.loadStateLocked(ctx); loadErr == nil {
		latest.PendingReleaseKeys = remaining
		_ = a.saveStateLocked(ctx, latest)
	}
	a.mu.Unlock()
}

// mergePendingLeaseKey derives the registry claim key for a ticket's next attempt. Deriving it
// (instead of persisting it) keeps cancellation and dispatch in lockstep: a queued ticket can
// always release the claim its last attempt created.
func mergePendingLeaseKey(actorID string, t CandidateTicket) string {
	return domain.NextClaimKey(nonEmpty(actorID, "merge"), t.RequestID, t.Attempt)
}

// mergeSlotRetryDelay mirrors the node retry policy for a queued claim. The registry advertises a
// renewal hint strictly inside the pending-claim TTL; using the configured interval instead (the
// old behaviour) either busy-spun at 1s or, when configured at/after the TTL, let the claim expire
// and lose its FIFO position and drain reservation. The hint is clamped into
// [1s, registry.DefaultClaimRetryInterval] and the configured interval is only a fallback for a
// response that advertises nothing.
func mergeSlotRetryDelay(claimResp *registry.ClaimSlotResp, fallback time.Duration) time.Duration {
	delay := fallback
	if claimResp != nil && claimResp.Pending && claimResp.RetryAfter > 0 {
		delay = claimResp.RetryAfter
	}
	if delay < time.Second {
		return time.Second
	}
	if delay > registry.DefaultClaimRetryInterval {
		return registry.DefaultClaimRetryInterval
	}
	return delay
}

// mergeSandboxResourceDemand resolves the merge sandbox's scheduler demand through the shared
// sandbox-spec mapper, so the merge and node dispatch surfaces can never drift.
func mergeSandboxResourceDemand(cfg sandboxspec.SandboxConfig) sandboxspec.SchedulerDemand {
	return sandboxspec.SchedulerDemandFor(cfg)
}
