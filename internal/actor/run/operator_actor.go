package run

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

const operatorStateKey = "operator_actor_v1"

type persistedOperatorState struct {
	Runs map[string]RunSummary `json:"runs,omitempty"`
	// SystemPause is the durable global pause lock. Nil means scheduling is not globally frozen.
	SystemPause *SystemPauseState `json:"system_pause,omitempty"`
	// SystemGeneration is the monotonic global system intent generation. It survives resume so a
	// stale pause/resume intent from an older generation can never override a newer decision.
	SystemGeneration uint64 `json:"system_generation,omitempty"`
	// SystemTransition is the latest durable global transition including per-Run pending progress.
	SystemTransition *SystemPauseTransition `json:"system_transition,omitempty"`
	// StatusRevision is the monotonic system pause/resume status revision across all generations;
	// it advances on every lock change and every recorded target result.
	StatusRevision uint64 `json:"status_revision,omitempty"`
	// StatusUpdatedAt is the last authoritative status mutation timestamp. It survives resume (when
	// SystemPause is cleared) so same-generation GET snapshots remain orderable by clients.
	StatusUpdatedAt time.Time `json:"status_updated_at,omitempty"`
	// PendingSystemPause is a Pause All that is effectively active for admission purposes but waits
	// for active scheduling leases to drain before the durable lock is committed.
	PendingSystemPause *PendingSystemPauseState `json:"pending_system_pause,omitempty"`
	// PendingSystemEstop is an E-Stop whose work-plane evacuation latch has not yet been
	// acknowledged. It is not effective and publishes no E-Stop status until the latch write
	// succeeds; recovery reconciles it automatically once the endpoint recovers.
	PendingSystemEstop *PendingSystemEstopState `json:"pending_system_estop,omitempty"`
	// SchedulingLeases tracks in-flight RunActor side-effect admissions that serialize with Pause
	// All. Leases carry a bounded TTL so a crashed RunActor cannot strand a pending pause.
	SchedulingLeases map[string]SchedulingAdmissionLease `json:"scheduling_leases,omitempty"`
	// WorkPlaneLatch is the durable generation-scoped auto-resume-blocked intent for the
	// work-plane registry. It is persisted before a pause becomes effective and reconciled on
	// recovery when the HTTP write is uncertain.
	WorkPlaneLatch *WorkPlaneLatchState `json:"work_plane_latch,omitempty"`
}

// PendingSystemEstopState is an E-Stop whose work-plane evacuation latch write has not yet been
// acknowledged. It is not effective until the latch succeeds; recovery reconciles it.
type PendingSystemEstopState struct {
	Generation  uint64    `json:"generation"`
	Reason      string    `json:"reason,omitempty"`
	RequestedAt time.Time `json:"requested_at,omitzero"`
}

// OperatorOptions configures OperatorActor("global") dependencies.
type OperatorOptions struct {
	// NibClient is the work-plane HTTP client for global pause coordination.
	NibClient      *nibclient.Client
	ClientProvider func() daprclient.Client
	// RelayPublisher publishes the wake envelope that replaces the blocking recovery Reconcile RPC.
	RelayPublisher relay.Publisher
	// ReminderScheduler is the embedded-Dapr fallback wake so recovery never stalls without a relay.
	ReminderScheduler ReminderScheduler
	RunReconciler     RunReconciler
	// SystemRunController orchestrates per-Run pause/resume for the global pause brake.
	SystemRunController SystemRunController
	Clock               func() time.Time
	// StatusPublisher broadcasts authoritative pause/resume progress updates on
	// DefaultSystemEventsTopic so connected dashboards converge without a reload.
	StatusPublisher EventPublisher
	// SchedulingAdmissionLeaseTTL bounds an in-flight RunActor admission lease.
	SchedulingAdmissionLeaseTTL time.Duration
	// RecoveryWakeTimeout bounds each per-Run recovery wake/reminder call. Zero
	// defaults to protocol.DefaultFastActorRPCTimeout.
	RecoveryWakeTimeout time.Duration
}

// OperatorActor maintains the persistent Run index and wakes active Runs on control-plane recovery.
type OperatorActor struct {
	actor.ServerImplBaseCtx

	mu   sync.Mutex
	opts OperatorOptions
	// inFlight tracks transition generations whose async per-Run application is already running.
	inFlight     map[uint64]struct{}
	nextLeaseSeq uint64
}

// NewOperatorActor constructs an OperatorActor singleton instance.
func NewOperatorActor(opts OperatorOptions) *OperatorActor {
	if opts.Clock == nil {
		opts.Clock = func() time.Time { return time.Now().UTC() }
	}
	if opts.RunReconciler == nil && opts.ClientProvider != nil {
		opts.RunReconciler = NewDaprRunReconciler(opts.ClientProvider)
	}
	if opts.SystemRunController == nil && opts.ClientProvider != nil {
		opts.SystemRunController = NewDaprSystemRunController(opts.ClientProvider)
	}
	if opts.StatusPublisher == nil && opts.ClientProvider != nil {
		opts.StatusPublisher = NewDaprEventPublisher(opts.ClientProvider)
	}
	if opts.SchedulingAdmissionLeaseTTL <= 0 {
		opts.SchedulingAdmissionLeaseTTL = DefaultSchedulingAdmissionLeaseTTL
	}
	return &OperatorActor{opts: opts}
}

// Type implements actor.ServerContext.
func (a *OperatorActor) Type() string {
	return OperatorActorType
}

// SetStateManager binds daprhost.NewActorStateManager when ClientProvider yields a Dapr client,
// preserving direct StateManagerContext injection in Tier 1 unit tests.
func (a *OperatorActor) SetStateManager(sm actor.StateManagerContext) {
	if a.opts.ClientProvider != nil {
		if c := a.opts.ClientProvider(); c != nil {
			if bound := daprhost.NewActorStateManager(a.Type(), a.ID(), c); bound != nil {
				a.ServerImplBaseCtx.SetStateManager(bound)
				return
			}
		}
	}
	a.ServerImplBaseCtx.SetStateManager(sm)
}

func (a *OperatorActor) loadStateLocked(ctx context.Context) (persistedOperatorState, error) {
	sm := a.GetStateManager()
	if sm == nil {
		return persistedOperatorState{}, errors.New("operator: state manager not initialized")
	}
	var st persistedOperatorState
	ok, err := sm.Contains(ctx, operatorStateKey)
	if err != nil {
		return persistedOperatorState{}, fmt.Errorf("operator: check state: %w", err)
	}
	if ok {
		if err := sm.Get(ctx, operatorStateKey, &st); err != nil {
			return persistedOperatorState{}, fmt.Errorf("operator: load state: %w", err)
		}
	}
	if st.Runs == nil {
		st.Runs = make(map[string]RunSummary)
	}
	return st, nil
}

func (a *OperatorActor) saveStateLocked(ctx context.Context, st persistedOperatorState) error {
	sm := a.GetStateManager()
	if sm == nil {
		return errors.New("operator: state manager not initialized")
	}
	if err := sm.Set(ctx, operatorStateKey, st); err != nil {
		return fmt.Errorf("operator: stage state: %w", err)
	}
	if err := sm.Save(ctx); err != nil {
		// The production cached actor state manager retains staged writes after a failed
		// transaction. A later successful Dapr actor method triggers the SDK's save hook and
		// would commit that failed state without the caller ever running its post-save logic
		// (for example starting the global pause transition). Discard staged state so a failed
		// durable write can never be committed by a subsequent read.
		sm.Flush(ctx)
		return fmt.Errorf("operator: save state: %w", err)
	}
	return nil
}

// UpsertRun inserts or updates a RunSummary in persistent state.
func (a *OperatorActor) UpsertRun(ctx context.Context, req *UpsertRunReq) (*UpsertRunResp, error) {
	if req == nil {
		return nil, errors.New("operator: upsert request is nil")
	}
	runID := strings.TrimSpace(req.Summary.RunID)
	if runID == "" {
		return nil, errors.New("operator: run_id is required")
	}

	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if _, existed := st.Runs[runID]; req.RequireNotPaused && !existed {
		if paused, reason, _ := effectiveSystemPauseLocked(st); paused {
			msg := "system is paused; new runs cannot be admitted"
			if trimmed := strings.TrimSpace(reason); trimmed != "" {
				msg = "system is paused: " + trimmed
			}
			a.mu.Unlock()
			return &UpsertRunResp{OK: false, ErrorCode: ErrCodeSystemPaused, ErrorMessage: msg}, nil
		}
	}

	now := a.opts.Clock()
	summary := req.Summary
	summary.RunID = runID
	summary.Namespace = normalizeNamespace(summary.Namespace)
	if existing, ok := st.Runs[runID]; ok {
		merged, stale := mergeExistingRunSummary(existing, summary)
		if stale {
			a.mu.Unlock()
			return &UpsertRunResp{OK: true, Summary: existing}, nil
		}
		summary = merged
	}
	// An active RunActor that has not yet observed the emergency stop may still project a
	// running/paused summary. Preserve the durable estop fence until an explicit SystemResume.
	if existing, ok := st.Runs[runID]; ok && existing.PauseSource == PauseSourceEstop &&
		existing.ManualPaused && st.SystemPause != nil && st.SystemPause.Paused && st.SystemPause.EStop &&
		!isTerminalSummaryStatus(summary.Status) {
		summary.ManualPaused = true
		summary.PauseSource = PauseSourceEstop
		summary.Status = RunStatusPaused
		summary.ResumeQueued = false
		summary.ResumeQueuedSource = ""
	}
	if summary.CreatedAt.IsZero() {
		summary.CreatedAt = now
	}
	if summary.UpdatedAt.IsZero() {
		summary.UpdatedAt = now
	}
	before := buildSystemPauseResp(st)
	st.Runs[runID] = summary
	advanceQueuedResumeTargetLocked(&st, runID, summary, now)
	var publishResp *SystemPauseResp
	if systemPauseDisplayChanged(before, buildSystemPauseResp(st)) {
		a.bumpSystemStatusLocked(&st, now)
		publishResp = buildSystemPauseResp(st)
	}
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()
	if publishResp != nil {
		a.publishSystemPauseStatus(ctx, publishResp)
	}
	return &UpsertRunResp{
		OK:      true,
		Summary: summary,
	}, nil
}

// mergeExistingRunSummary merges a status-only upsert with the stored summary. It reports stale
// when the incoming summary carries an older non-zero revision than the durable projection.
func mergeExistingRunSummary(existing, summary RunSummary) (RunSummary, bool) {
	if summary.Revision > 0 && existing.Revision > summary.Revision {
		return existing, true
	}
	if summary.Revision == 0 {
		summary.Revision = existing.Revision
	}
	if summary.CreatedAt.IsZero() {
		summary.CreatedAt = existing.CreatedAt
	}
	if summary.PlanBlobKey == "" {
		summary.PlanBlobKey = existing.PlanBlobKey
	}
	if summary.PlanSHA256 == "" {
		summary.PlanSHA256 = existing.PlanSHA256
	}
	// The creator identity is minted once at StartRun and is never part of a status-only
	// upsert, so a later projection must inherit it instead of erasing it.
	if summary.CreatedBy.Kind == "" {
		summary.CreatedBy = existing.CreatedBy
	}
	if summary.MCPLineageDepth == 0 {
		summary.MCPLineageDepth = existing.MCPLineageDepth
	}
	return summary, false
}

// GetRunSummary retrieves a single RunSummary by run_id.
func (a *OperatorActor) GetRunSummary(ctx context.Context, req *GetRunSummaryReq) (*GetRunSummaryResp, error) {
	if req == nil || strings.TrimSpace(req.RunID) == "" {
		return &GetRunSummaryResp{Found: false, ErrorCode: ErrCodeNotFound}, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	st, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	summary, ok := st.Runs[strings.TrimSpace(req.RunID)]
	if !ok {
		return &GetRunSummaryResp{Found: false, ErrorCode: ErrCodeNotFound}, nil
	}
	return &GetRunSummaryResp{
		Found:   true,
		Summary: summary,
	}, nil
}

// ListRuns returns indexed RunSummary items optionally filtered by Namespace and/or Status.
func (a *OperatorActor) ListRuns(ctx context.Context, req *ListRunsReq) (*ListRunsResp, error) {
	if req == nil {
		req = &ListRunsReq{}
	}
	nsFilter := strings.TrimSpace(req.Namespace)
	statusFilter := req.Status

	a.mu.Lock()
	defer a.mu.Unlock()

	st, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	runs := make([]RunSummary, 0, len(st.Runs))
	for _, item := range st.Runs {
		if nsFilter != "" && normalizeNamespace(item.Namespace) != nsFilter {
			continue
		}
		if statusFilter != "" && item.Status != statusFilter {
			continue
		}
		runs = append(runs, item)
	}
	sort.Slice(runs, func(i, j int) bool {
		if !runs[i].CreatedAt.Equal(runs[j].CreatedAt) {
			return runs[i].CreatedAt.After(runs[j].CreatedAt)
		}
		return runs[i].RunID < runs[j].RunID
	})
	return &ListRunsResp{Runs: runs}, nil
}

// RemoveRun removes a RunSummary from persistent index (invoked only by DeleteRun).
func (a *OperatorActor) RemoveRun(ctx context.Context, req *RemoveRunReq) (*RemoveRunResp, error) {
	if req == nil || strings.TrimSpace(req.RunID) == "" {
		return &RemoveRunResp{Removed: false}, nil
	}
	runID := strings.TrimSpace(req.RunID)

	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if _, ok := st.Runs[runID]; !ok {
		a.mu.Unlock()
		return &RemoveRunResp{Removed: false}, nil
	}
	before := buildSystemPauseResp(st)
	delete(st.Runs, runID)
	now := a.opts.Clock()
	var publishResp *SystemPauseResp
	if systemPauseDisplayChanged(before, buildSystemPauseResp(st)) {
		a.bumpSystemStatusLocked(&st, now)
		publishResp = buildSystemPauseResp(st)
	}
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()
	if publishResp != nil {
		a.publishSystemPauseStatus(ctx, publishResp)
	}
	return &RemoveRunResp{Removed: true}, nil
}

// RecoverActiveRuns wakes all RUNNING and PAUSING RunActors via Reconcile after control-plane restart.
func (a *OperatorActor) RecoverActiveRuns(ctx context.Context, req *RecoverActiveRunsReq) (*RecoverActiveRunsResp, error) {
	if req == nil {
		req = &RecoverActiveRunsReq{}
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "operator-recovery"
	}

	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	var toWake []string
	for id, item := range st.Runs {
		if item.Status == RunStatusRunning || item.Status == RunStatusPausing {
			toWake = append(toWake, id)
		}
	}
	sort.Strings(toWake)
	transitionGen, transErr := a.recoverSystemTransitionLocked(ctx, &st)
	if transErr != nil {
		a.mu.Unlock()
		return nil, transErr
	}
	reconciler := a.opts.RunReconciler
	publisher := a.opts.RelayPublisher
	reminders := a.opts.ReminderScheduler
	pendingDelay := pendingPauseFinalizeDelayLocked(st, a.opts.Clock())
	a.mu.Unlock()
	if transitionGen != 0 {
		go a.runSystemTransition(context.WithoutCancel(ctx), transitionGen)
	}
	if pendingDelay > 0 {
		a.scheduleSystemPauseFinalizeReminder(ctx, pendingDelay)
	}

	resp := &RecoverActiveRunsResp{}
	for _, runID := range toWake {
		a.wakeRecoveredRun(ctx, runID, reason, reconciler, publisher, reminders, resp)
	}
	return resp, nil
}

// wakeRecoveredRun wakes one recovered Run through the relay, reminder fallback, or direct
// reconcile RPC, recording its outcome on resp.
func (a *OperatorActor) wakeRecoveredRun(
	ctx context.Context,
	runID string,
	reason string,
	reconciler RunReconciler,
	publisher relay.Publisher,
	reminders ReminderScheduler,
	resp *RecoverActiveRunsResp,
) {
	wakeTimeout := a.opts.RecoveryWakeTimeout
	if wakeTimeout <= 0 {
		wakeTimeout = protocol.DefaultFastActorRPCTimeout
	}
	if publisher != nil {
		// Dual wake: the relay wake is the primary path, the reminder guarantees progress for
		// an embedded deployment that has no relay bus. The two paths get INDEPENDENT deadlines,
		// so a publish that burns its whole budget can never leave the fallback with an expired
		// context, and neither may block recovery.
		pubCtx, cancelPub := protocol.NewStepContext(context.WithoutCancel(ctx), wakeTimeout)
		_ = publisher.PublishWake(pubCtx, protocol.WakeEnvelope{
			TargetActorType: RunActorType,
			TargetActorID:   runID,
			TargetMethod:    "Reconcile",
			Reason:          reason,
		})
		cancelPub()
		if reminders != nil {
			remCtx, cancelRem := protocol.NewStepContext(context.WithoutCancel(ctx), wakeTimeout)
			_ = reminders.EnsureReconcileReminder(
				remCtx,
				RunActorType,
				runID,
				DefaultReconcileReminderName,
				protocol.DefaultRelayWakeDelay,
				DefaultReconcileInterval,
			)
			cancelRem()
		}
		resp.RecoveredRunIDs = append(resp.RecoveredRunIDs, runID)
		return
	}
	if reconciler == nil && reminders != nil {
		remCtx, cancelRem := protocol.NewStepContext(context.WithoutCancel(ctx), protocol.DefaultFastActorRPCTimeout)
		_ = reminders.EnsureReconcileReminder(
			remCtx,
			RunActorType,
			runID,
			DefaultReconcileReminderName,
			protocol.DefaultRelayWakeDelay,
			DefaultReconcileInterval,
		)
		cancelRem()
		resp.RecoveredRunIDs = append(resp.RecoveredRunIDs, runID)
		return
	}
	if reconciler == nil {
		resp.RecoveredRunIDs = append(resp.RecoveredRunIDs, runID)
		return
	}
	if _, recErr := reconciler.Reconcile(ctx, runID, &ReconcileReq{Reason: reason}); recErr != nil {
		if resp.FailedRuns == nil {
			resp.FailedRuns = make(map[string]string)
		}
		resp.FailedRuns[runID] = recErr.Error()
		return
	}
	resp.RecoveredRunIDs = append(resp.RecoveredRunIDs, runID)
}

func normalizeNamespace(ns string) string {
	trimmed := strings.TrimSpace(ns)
	if trimmed == "" {
		return DefaultNamespace
	}
	return trimmed
}
