package run

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// systemTransitionApplyTimeout bounds one per-Run pause/resume RPC issued by a global transition.
const systemTransitionApplyTimeout = 2 * time.Minute

const (
	systemTransitionRetryBaseDelay = time.Second
	systemTransitionRetryMaxDelay  = 30 * time.Second
	systemTransitionRetryTimeout   = 5 * time.Second
)

// GetSystemPause returns the durable global pause status and per-provenance paused counts.
// Reading status also recovers any incomplete durable transition so an ambiguous lock commit
// (for example a write whose commit succeeded before the error surfaced) still wakes targets.
func (a *OperatorActor) GetSystemPause(ctx context.Context, _ *GetSystemPauseReq) (*SystemPauseResp, error) {
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	gen, recErr := a.recoverSystemTransitionLocked(ctx, &st)
	if recErr != nil {
		a.mu.Unlock()
		return nil, recErr
	}
	resp := buildSystemPauseResp(st)
	delay := pendingPauseFinalizeDelayLocked(st, a.opts.Clock())
	a.mu.Unlock()
	if gen != 0 {
		go a.runSystemTransition(context.WithoutCancel(ctx), gen)
	}
	if delay > 0 {
		a.scheduleSystemPauseFinalizeReminder(ctx, delay)
	}
	return resp, nil
}

// SystemPause persists the global pause lock and a generation-fenced transition, then applies the
// per-Run pause intents asynchronously outside the actor turn. Applying inside this turn would
// invoke RunActor, which calls back into OperatorActor via UpsertRun and deadlock the nested Dapr
// actor call. The persisted transition makes an interrupted apply recoverable after a restart.
func (a *OperatorActor) SystemPause(ctx context.Context, req *SystemPauseReq) (*SystemPauseResp, error) {
	if req == nil {
		req = &SystemPauseReq{}
	}
	if bad := validateSystemPauseRequest(req); bad != nil {
		return bad, nil
	}
	now := a.opts.Clock()
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	pruned := pruneExpiredSchedulingLeasesLocked(&st, now)
	switch {
	case st.PendingSystemPause != nil:
		return a.systemPauseWithPendingLocked(ctx, &st, now, pruned)
	case activeSchedulingLeaseCountLocked(st) > 0:
		return a.systemPauseWhileLeasedLocked(ctx, &st, req, now)
	case st.SystemPause != nil && st.SystemPause.Paused:
		return a.systemPauseIdempotentLocked(ctx, &st, pruned)
	default:
		return a.systemPauseFreshLocked(ctx, &st, req, now)
	}
}

// systemPauseWithPendingLocked handles a repeated Pause All while a deferred pause is still
// waiting for admission leases. Caller holds a.mu.
func (a *OperatorActor) systemPauseWithPendingLocked(ctx context.Context, st *persistedOperatorState, now time.Time, pruned bool) (*SystemPauseResp, error) {
	if activeSchedulingLeaseCountLocked(*st) == 0 {
		resp, startGen, finErr := a.finalizePendingPauseLocked(ctx, st, now)
		a.mu.Unlock()
		if finErr != nil {
			return nil, finErr
		}
		a.finishPendingPauseFinalization(ctx, resp, startGen)
		return resp, nil
	}
	if pruned {
		if saveErr := a.saveStateLocked(ctx, *st); saveErr != nil {
			a.mu.Unlock()
			return nil, saveErr
		}
	}
	resp := buildSystemPauseResp(*st)
	delay := pendingPauseFinalizeDelayLocked(*st, now)
	a.mu.Unlock()
	a.scheduleSystemPauseFinalizeReminder(ctx, delay)
	return resp, nil
}

// systemPauseWhileLeasedLocked defers the durable lock commit until every in-flight admission
// lease drains. Caller holds a.mu.
func (a *OperatorActor) systemPauseWhileLeasedLocked(ctx context.Context, st *persistedOperatorState, req *SystemPauseReq, now time.Time) (*SystemPauseResp, error) {
	eligible := filterPauseEligibleLocked(*st, mergeRunIDs(systemPauseTargets(*st), transitionPendingRunIDs(*st)))
	if a.opts.SystemRunController == nil && len(eligible) > 0 {
		a.mu.Unlock()
		return nil, errors.New("operator: system run controller not configured")
	}
	gen := st.SystemGeneration + 1
	st.SystemGeneration = gen
	st.PendingSystemPause = &PendingSystemPauseState{
		Generation:   gen,
		Reason:       strings.TrimSpace(req.Reason),
		GraceSeconds: cloneIntPtr(req.GraceSeconds),
		Immediate:    req.Immediate,
		RequestedAt:  now,
		TargetRunIDs: eligible,
	}
	a.bumpSystemStatusLocked(st, now)
	if saveErr := a.saveStateLocked(ctx, *st); saveErr != nil {
		a.mu.Unlock()
		return nil, saveErr
	}
	resp := buildSystemPauseResp(*st)
	delay := pendingPauseFinalizeDelayLocked(*st, now)
	a.mu.Unlock()
	a.scheduleSystemPauseFinalizeReminder(ctx, delay)
	a.publishSystemPauseStatus(ctx, resp)
	return resp, nil
}

// systemPauseIdempotentLocked returns the current pause summary and retries an incomplete
// transition. Caller holds a.mu.
func (a *OperatorActor) systemPauseIdempotentLocked(ctx context.Context, st *persistedOperatorState, pruned bool) (*SystemPauseResp, error) {
	var startGen uint64
	if tr := st.SystemTransition; tr != nil && tr.DesiredPaused && transitionIncomplete(tr) {
		if a.markInFlightLocked(tr.Generation) {
			startGen = tr.Generation
		}
	}
	resp := optimisticSystemRespLocked(*st)
	if pruned {
		if saveErr := a.saveStateLocked(ctx, *st); saveErr != nil {
			a.mu.Unlock()
			return nil, saveErr
		}
	}
	a.mu.Unlock()
	if startGen != 0 {
		go a.runSystemTransition(context.WithoutCancel(ctx), startGen)
	}
	return resp, nil
}

// systemPauseFreshLocked commits a new durable global pause lock and transition. Caller holds a.mu.
func (a *OperatorActor) systemPauseFreshLocked(ctx context.Context, st *persistedOperatorState, req *SystemPauseReq, now time.Time) (*SystemPauseResp, error) {
	eligible := mergeRunIDs(systemPauseTargets(*st), transitionPendingRunIDs(*st))
	if a.opts.SystemRunController == nil && len(eligible) > 0 {
		a.mu.Unlock()
		return nil, errors.New("operator: system run controller not configured")
	}
	gen := st.SystemGeneration + 1
	st.SystemGeneration = gen
	lock := &SystemPauseState{
		Paused:       true,
		Reason:       strings.TrimSpace(req.Reason),
		GraceSeconds: cloneIntPtr(req.GraceSeconds),
		Immediate:    req.Immediate,
		PausedAt:     now,
		UpdatedAt:    now,
		Generation:   gen,
	}
	if prev := st.SystemPause; prev != nil && prev.Paused && !prev.PausedAt.IsZero() {
		lock.PausedAt = prev.PausedAt
	}
	tr := &SystemPauseTransition{
		Generation:    gen,
		DesiredPaused: true,
		Reason:        lock.Reason,
		GraceSeconds:  cloneIntPtr(req.GraceSeconds),
		Immediate:     req.Immediate,
		PausedAt:      lock.PausedAt,
		StartedAt:     now,
		Targets:       buildTransitionTargets(eligible, PauseSourceGlobal),
	}
	if len(tr.Targets) == 0 {
		tr.CompletedAt = now
	}
	lock.Transition = tr
	st.SystemPause = lock
	st.SystemTransition = tr
	a.bumpSystemStatusLocked(st, now)
	if saveErr := a.saveStateLocked(ctx, *st); saveErr != nil {
		a.mu.Unlock()
		return nil, saveErr
	}
	start := len(tr.Targets) > 0 && a.markInFlightLocked(gen)
	resp := optimisticSystemRespLocked(*st)
	a.mu.Unlock()
	if start {
		go a.runSystemTransition(context.WithoutCancel(ctx), gen)
	}
	a.publishSystemPauseStatus(ctx, resp)
	return resp, nil
}

// SystemEmergencyStop commits the durable global emergency-stop lock immediately, bypassing any
// deferred cooperative pause, clears every in-flight scheduling admission lease, and fences every
// non-terminal non-manual Run under estop provenance. It deliberately issues ZERO cooperative
// PauseRun/checkpoint RPCs: the server fans out harness-first hard kills to workers and all
// affected Runs remain parked until an explicit human SystemResume.
func (a *OperatorActor) SystemEmergencyStop(ctx context.Context, req *SystemEmergencyStopReq) (*SystemPauseResp, error) {
	if req == nil {
		req = &SystemEmergencyStopReq{}
	}
	now := a.opts.Clock()
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if sp := st.SystemPause; sp != nil && sp.Paused && sp.EStop {
		resp, saveErr := a.systemEmergencyStopExistingLocked(ctx, st)
		a.mu.Unlock()
		return resp, saveErr
	}
	eligible := filterPauseEligibleLocked(st, mergeRunIDs(systemPauseTargets(st), transitionPendingRunIDs(st)))
	gen := st.SystemGeneration + 1
	st.SystemGeneration = gen
	lock := &SystemPauseState{
		Paused:     true,
		EStop:      true,
		Reason:     strings.TrimSpace(req.Reason),
		Immediate:  true,
		PausedAt:   now,
		UpdatedAt:  now,
		Generation: gen,
	}
	if prev := st.SystemPause; prev != nil && prev.Paused && !prev.PausedAt.IsZero() {
		lock.PausedAt = prev.PausedAt
	}
	// An emergency stop must never wait for pending admission leases: drop them and fence all
	// in-flight work immediately. The authoritative RunActors are parked through a durable,
	// generation-fenced transition: every target stays PENDING until RunActor confirms that the
	// Nib task attempt is fenced and its registry lease retired. Marking targets applied here
	// without parking the RunActors leaves stopped tasks RUNNING and worker slots occupied.
	st.PendingSystemPause = nil
	st.SchedulingLeases = map[string]SchedulingAdmissionLease{}
	tr := &SystemPauseTransition{
		Generation:    gen,
		DesiredPaused: true,
		Reason:        lock.Reason,
		Immediate:     true,
		PausedAt:      lock.PausedAt,
		StartedAt:     now,
		Targets:       buildTransitionTargets(eligible, PauseSourceEstop),
	}
	if len(tr.Targets) == 0 {
		tr.CompletedAt = now
	}
	lock.Transition = tr
	st.SystemPause = lock
	st.SystemTransition = tr
	a.bumpSystemStatusLocked(&st, now)
	if saveErr := a.saveStateLocked(ctx, st); saveErr != nil {
		a.mu.Unlock()
		return nil, saveErr
	}
	start := len(tr.Targets) > 0 && a.markInFlightLocked(gen)
	resp := optimisticSystemRespLocked(st)
	resp.EStop = true
	resp.PauseSource = PauseSourceEstop
	a.mu.Unlock()
	if len(tr.Targets) == 0 {
		a.unregisterSystemPauseFinalizeReminder(ctx)
		a.unregisterSystemTransitionRetryReminder(ctx)
	}
	if start {
		go a.runSystemTransition(context.WithoutCancel(ctx), gen)
	}
	a.publishSystemPauseStatus(ctx, resp)
	return resp, nil
}

// systemEmergencyStopExistingLocked converges an already-active E-Stop lock: it drops any
// lingering scheduling admission leases, retries an incomplete transition, and returns the
// estop-provenance response.
func (a *OperatorActor) systemEmergencyStopExistingLocked(ctx context.Context, st persistedOperatorState) (*SystemPauseResp, error) {
	modified := false
	if activeSchedulingLeaseCountLocked(st) > 0 {
		st.SchedulingLeases = map[string]SchedulingAdmissionLease{}
		modified = true
	}
	var startGen uint64
	if tr := st.SystemTransition; tr != nil && tr.DesiredPaused && transitionIncomplete(tr) {
		if a.markInFlightLocked(tr.Generation) {
			startGen = tr.Generation
		}
	}
	if modified {
		if err := a.saveStateLocked(ctx, st); err != nil {
			return nil, err
		}
	}
	resp := optimisticSystemRespLocked(st)
	resp.EStop = true
	resp.PauseSource = PauseSourceEstop
	if startGen != 0 {
		go a.runSystemTransition(context.WithoutCancel(ctx), startGen)
	}
	return resp, nil
}

// SystemResume clears the durable global pause lock and persists a generation-fenced resume
// transition for every globally paused Run. Manually paused Runs and FAILED Runs are excluded.
func (a *OperatorActor) SystemResume(ctx context.Context, _ *SystemResumeReq) (*SystemPauseResp, error) {
	now := a.opts.Clock()
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	pruneExpiredSchedulingLeasesLocked(&st, now)
	switch {
	case st.PendingSystemPause != nil && (st.SystemPause == nil || !st.SystemPause.Paused):
		return a.systemResumeCancelPendingLocked(ctx, &st, now)
	case st.SystemPause == nil || !st.SystemPause.Paused:
		return a.systemResumeIdempotentLocked(ctx, &st)
	default:
		return a.systemResumeFreshLocked(ctx, &st, now)
	}
}

// systemResumeCancelPendingLocked cancels a deferred Pause All that has not committed its lock.
// Caller holds a.mu.
func (a *OperatorActor) systemResumeCancelPendingLocked(ctx context.Context, st *persistedOperatorState, now time.Time) (*SystemPauseResp, error) {
	gen := st.SystemGeneration + 1
	st.SystemGeneration = gen
	st.PendingSystemPause = nil
	targets := mergeRunIDs(systemResumeTargets(*st), transitionPendingRunIDs(*st))
	if a.opts.SystemRunController == nil && len(targets) > 0 {
		a.mu.Unlock()
		return nil, errors.New("operator: system run controller not configured")
	}
	tr := &SystemPauseTransition{
		Generation:    gen,
		DesiredPaused: false,
		StartedAt:     now,
		Targets:       buildResumeTransitionTargets(*st, targets),
	}
	if len(tr.Targets) == 0 {
		tr.CompletedAt = now
	}
	st.SystemTransition = tr
	a.bumpSystemStatusLocked(st, now)
	if saveErr := a.saveStateLocked(ctx, *st); saveErr != nil {
		a.mu.Unlock()
		return nil, saveErr
	}
	start := len(tr.Targets) > 0 && a.markInFlightLocked(gen)
	resp := optimisticSystemRespLocked(*st)
	a.mu.Unlock()
	a.unregisterSystemPauseFinalizeReminder(ctx)
	if start {
		go a.runSystemTransition(context.WithoutCancel(ctx), gen)
	}
	a.publishSystemPauseStatus(ctx, resp)
	return resp, nil
}

// systemResumeIdempotentLocked returns the current unpaused summary and retries an incomplete
// resume transition. Caller holds a.mu.
func (a *OperatorActor) systemResumeIdempotentLocked(ctx context.Context, st *persistedOperatorState) (*SystemPauseResp, error) {
	var startGen uint64
	resp := buildSystemPauseResp(*st)
	if tr := st.SystemTransition; tr != nil && !tr.DesiredPaused && transitionIncomplete(tr) {
		if a.markInFlightLocked(tr.Generation) {
			startGen = tr.Generation
		}
		resp = optimisticSystemRespLocked(*st)
	}
	a.mu.Unlock()
	if startGen != 0 {
		go a.runSystemTransition(context.WithoutCancel(ctx), startGen)
	}
	return resp, nil
}

// systemResumeFreshLocked commits a new durable resume transition. Caller holds a.mu.
func (a *OperatorActor) systemResumeFreshLocked(ctx context.Context, st *persistedOperatorState, now time.Time) (*SystemPauseResp, error) {
	targets := mergeRunIDs(systemResumeTargets(*st), transitionPendingRunIDs(*st))
	if a.opts.SystemRunController == nil && len(targets) > 0 {
		a.mu.Unlock()
		return nil, errors.New("operator: system run controller not configured")
	}
	gen := st.SystemGeneration + 1
	st.SystemGeneration = gen
	st.SystemPause = nil
	st.PendingSystemPause = nil
	tr := &SystemPauseTransition{
		Generation:    gen,
		DesiredPaused: false,
		StartedAt:     now,
		Targets:       buildResumeTransitionTargets(*st, targets),
	}
	if len(tr.Targets) == 0 {
		tr.CompletedAt = now
	}
	st.SystemTransition = tr
	a.bumpSystemStatusLocked(st, now)
	if saveErr := a.saveStateLocked(ctx, *st); saveErr != nil {
		a.mu.Unlock()
		return nil, saveErr
	}
	start := len(tr.Targets) > 0 && a.markInFlightLocked(gen)
	resp := optimisticSystemRespLocked(*st)
	a.mu.Unlock()
	a.unregisterSystemPauseFinalizeReminder(ctx)
	if start {
		go a.runSystemTransition(context.WithoutCancel(ctx), gen)
	}
	a.publishSystemPauseStatus(ctx, resp)
	return resp, nil
}

// RecordSystemTransitionResult durably records the outcome of applying one transition target. A
// stale generation is ignored so an old transition can never overwrite a newer one.
func (a *OperatorActor) RecordSystemTransitionResult(ctx context.Context, req *RecordSystemTransitionResultReq) (*RecordSystemTransitionResultResp, error) {
	if req == nil {
		return nil, errors.New("operator: record transition result request is nil")
	}
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if !a.transitionCurrentLocked(st, req.Generation, req.RunID) {
		resp := buildSystemPauseResp(st)
		a.mu.Unlock()
		return &RecordSystemTransitionResultResp{Summary: resp}, nil
	}
	tr := st.SystemTransition
	now := a.opts.Clock()
	for i := range tr.Targets {
		if tr.Targets[i].RunID != req.RunID {
			continue
		}
		target := &tr.Targets[i]
		target.Status = req.Status
		target.UpdatedAt = now
		if req.PauseSource != "" {
			target.PauseSource = req.PauseSource
		}
		switch {
		case req.ApplyError != "":
			target.State = SystemTargetFailed
			target.Queued = false
			target.Resumed = false
			target.Error = req.ApplyError
		case req.Skipped:
			target.State = SystemTargetSkipped
			target.Queued = false
			target.Resumed = false
			target.Error = ""
		default:
			target.State = SystemTargetApplied
			target.Queued = req.Queued && !tr.DesiredPaused
			target.Resumed = req.Resumed && !tr.DesiredPaused
			target.Error = ""
		}
		break
	}
	if !transitionHasFailedTargets(tr) {
		tr.RetryAttempt = 0
		tr.RetryDueAt = time.Time{}
	}
	applyTransitionResultToSummary(&st, tr.DesiredPaused, req, now)
	if !transitionIncomplete(tr) && tr.CompletedAt.IsZero() {
		tr.CompletedAt = now
	}
	completed := !transitionIncomplete(tr)
	a.bumpSystemStatusLocked(&st, now)
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	resp := buildSystemPauseResp(st)
	a.mu.Unlock()
	if completed {
		a.unregisterSystemTransitionRetryReminder(ctx)
	}
	a.publishSystemPauseStatus(ctx, resp)
	return &RecordSystemTransitionResultResp{Summary: resp}, nil
}

// RecordWorkerEstopOutcomes durably records the generation-scoped result of the E-Stop worker
// fan-out. A late report for a superseded generation (or after Resume cleared the lock) is
// ignored so a stale fan-out can never resurrect an old status.
func (a *OperatorActor) RecordWorkerEstopOutcomes(
	ctx context.Context,
	req *RecordWorkerEstopOutcomesReq,
) (*RecordWorkerEstopOutcomesResp, error) {
	if req == nil {
		return nil, errors.New("operator: record worker estop outcomes request is nil")
	}
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	now := a.opts.Clock()
	sp := st.SystemPause
	if sp == nil || !sp.Paused || !sp.EStop || req.Generation == 0 || req.Generation != sp.Generation {
		resp := buildSystemPauseResp(st)
		a.mu.Unlock()
		return &RecordWorkerEstopOutcomesResp{Summary: resp}, nil
	}
	sp.WorkerEstop = mergeWorkerEstopOutcomes(sp.WorkerEstop, req, now)
	sp.UpdatedAt = now
	a.bumpSystemStatusLocked(&st, now)
	if err := a.saveStateLocked(ctx, st); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	resp := buildSystemPauseResp(st)
	a.mu.Unlock()
	a.publishSystemPauseStatus(ctx, resp)
	return &RecordWorkerEstopOutcomesResp{Summary: resp}, nil
}

// mergeWorkerEstopOutcomes merges duplicate/repeated fan-out reports by worker identity for the
// same active generation. Confirmed kills and worker outcomes are never erased by a later
// zero-kill repeat or transient discovery failure.
func mergeWorkerEstopOutcomes(prev *WorkerEstopOutcomes, req *RecordWorkerEstopOutcomesReq, now time.Time) *WorkerEstopOutcomes {
	existing := prev != nil && prev.Generation == req.Generation
	if req.DiscoveryFailed {
		if existing && (len(prev.WorkerAcks) > 0 || prev.KilledLeases > 0 || len(prev.UnreachableWorkers) > 0) {
			return cloneWorkerEstopOutcomes(prev, now)
		}
		return &WorkerEstopOutcomes{
			Generation:         req.Generation,
			DiscoveryFailed:    true,
			DiscoveryError:     strings.TrimSpace(req.DiscoveryError),
			WorkerAcks:         []WorkerEstopAck{},
			UnreachableWorkers: []string{},
			ReportedAt:         now,
		}
	}
	merged := &WorkerEstopOutcomes{Generation: req.Generation, ReportedAt: now}
	acks := make(map[string]WorkerEstopAck, len(req.WorkerAcks))
	if existing {
		copyPriorWorkerEstopAcks(prev, acks)
	}
	mergeReportedWorkerEstopAcks(req, acks)
	unreachable := mergeUnreachableWorkers(prev, existing, acks, req.UnreachableWorkers)
	merged.WorkerAcks, merged.KilledLeases = sortedMergedWorkerEstopAcks(acks)
	if existing && merged.KilledLeases < prev.KilledLeases {
		merged.KilledLeases = prev.KilledLeases
	}
	merged.UnreachableWorkers = sortedSet(unreachable)
	return merged
}

func cloneWorkerEstopOutcomes(prev *WorkerEstopOutcomes, now time.Time) *WorkerEstopOutcomes {
	out := &WorkerEstopOutcomes{
		Generation:         prev.Generation,
		DiscoveryFailed:    prev.DiscoveryFailed,
		DiscoveryError:     prev.DiscoveryError,
		UnreachableWorkers: append([]string(nil), prev.UnreachableWorkers...),
		KilledLeases:       prev.KilledLeases,
		ReportedAt:         now,
	}
	for _, ack := range prev.WorkerAcks {
		out.WorkerAcks = append(out.WorkerAcks, cloneWorkerEstopAck(ack))
	}
	return out
}

func copyPriorWorkerEstopAcks(prev *WorkerEstopOutcomes, acks map[string]WorkerEstopAck) {
	for _, ack := range prev.WorkerAcks {
		id := strings.TrimSpace(ack.WorkerAppID)
		if id == "" {
			continue
		}
		ack.WorkerAppID = id
		acks[id] = cloneWorkerEstopAck(ack)
	}
}

func mergeReportedWorkerEstopAcks(req *RecordWorkerEstopOutcomesReq, acks map[string]WorkerEstopAck) {
	for _, ack := range req.WorkerAcks {
		id := strings.TrimSpace(ack.WorkerAppID)
		if id == "" {
			continue
		}
		ack.WorkerAppID = id
		if old, ok := acks[id]; ok {
			acks[id] = mergeWorkerEstopAck(old, ack)
			continue
		}
		acks[id] = cloneWorkerEstopAck(ack)
	}
}

func mergeUnreachableWorkers(prev *WorkerEstopOutcomes, existing bool, acks map[string]WorkerEstopAck, reported []string) map[string]struct{} {
	out := make(map[string]struct{}, len(reported))
	if existing {
		for _, id := range prev.UnreachableWorkers {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if _, acked := acks[id]; acked {
				continue
			}
			out[id] = struct{}{}
		}
	}
	for _, id := range reported {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, acked := acks[id]; acked {
			continue
		}
		out[id] = struct{}{}
	}
	return out
}

func sortedMergedWorkerEstopAcks(acks map[string]WorkerEstopAck) ([]WorkerEstopAck, int) {
	out := make([]WorkerEstopAck, 0, len(acks))
	total := 0
	for _, ack := range acks {
		out = append(out, ack)
		total += ack.KilledLeases
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorkerAppID < out[j].WorkerAppID })
	return out, total
}

func sortedSet(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func mergeWorkerEstopAck(old, fresh WorkerEstopAck) WorkerEstopAck {
	out := cloneWorkerEstopAck(old)
	if fresh.KilledLeases > out.KilledLeases {
		out.KilledLeases = fresh.KilledLeases
	}
	if out.ProcessID == "" {
		out.ProcessID = fresh.ProcessID
	}
	if out.Error == "" {
		out.Error = fresh.Error
	}
	out.KilledTaskIDs = mergeKilledTaskIDs(out.KilledTaskIDs, fresh.KilledTaskIDs)
	return out
}

func cloneWorkerEstopAck(ack WorkerEstopAck) WorkerEstopAck {
	ack.KilledTaskIDs = append([]string(nil), ack.KilledTaskIDs...)
	return ack
}

func mergeKilledTaskIDs(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, id := range list {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// transitionCurrentLocked reports whether gen is the active transition generation and runID is one
// of its targets. Caller holds a.mu.
func (a *OperatorActor) transitionCurrentLocked(st persistedOperatorState, gen uint64, runID string) bool {
	if gen == 0 || st.SystemGeneration != gen || st.SystemTransition == nil || st.SystemTransition.Generation != gen {
		return false
	}
	for _, target := range st.SystemTransition.Targets {
		if target.RunID == runID {
			return true
		}
	}
	return false
}

func (a *OperatorActor) markInFlightLocked(gen uint64) bool {
	if a.inFlight == nil {
		a.inFlight = make(map[uint64]struct{})
	}
	if _, busy := a.inFlight[gen]; busy {
		return false
	}
	a.inFlight[gen] = struct{}{}
	return true
}

func (a *OperatorActor) clearInFlight(gen uint64) {
	a.mu.Lock()
	delete(a.inFlight, gen)
	a.mu.Unlock()
}

// runSystemTransition applies every incomplete target of transition gen outside the actor turn.
func (a *OperatorActor) runSystemTransition(ctx context.Context, gen uint64) {
	defer a.clearInFlight(gen)
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		a.scheduleSystemTransitionRetry(ctx, gen)
		return
	}
	if st.SystemGeneration != gen || st.SystemTransition == nil || st.SystemTransition.Generation != gen {
		a.mu.Unlock()
		return
	}
	tr := *st.SystemTransition
	tr.GraceSeconds = cloneIntPtr(tr.GraceSeconds)
	targets := append([]SystemPauseTarget(nil), tr.Targets...)
	a.mu.Unlock()
	retryableFailure := false
	for _, target := range targets {
		if target.State == SystemTargetApplied || target.State == SystemTargetSkipped {
			continue
		}
		current, stateErr := a.systemTransitionStillCurrent(ctx, gen)
		if stateErr != nil {
			a.scheduleSystemTransitionRetry(ctx, gen)
			return
		}
		if !current {
			return
		}
		result := a.applySystemTransitionTarget(ctx, gen, tr, target)
		if recordErr := a.recordSystemTransitionResult(ctx, result); recordErr != nil {
			a.scheduleSystemTransitionRetry(ctx, gen)
			return
		}
		if result.ApplyError != "" {
			retryableFailure = true
		}
	}
	if retryableFailure {
		a.scheduleSystemTransitionRetry(ctx, gen)
	}
}

// recordSystemTransitionResult reports progress through the Dapr actor client in production so
// state mutation stays serialized inside the OperatorActor turn; Tier 1 tests without a client fall
// back to the direct method.
func (a *OperatorActor) recordSystemTransitionResult(ctx context.Context, req *RecordSystemTransitionResultReq) error {
	if a.opts.ClientProvider != nil {
		if client := a.opts.ClientProvider(); client != nil {
			_, err := NewOperatorClientStub(client).RecordSystemTransitionResult(ctx, req)
			return err
		}
	}
	_, err := a.RecordSystemTransitionResult(ctx, req)
	return err
}

func (a *OperatorActor) systemTransitionStillCurrent(ctx context.Context, gen uint64) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		return false, err
	}
	return st.SystemGeneration == gen && st.SystemTransition != nil && st.SystemTransition.Generation == gen, nil
}

// ReminderCall handles the durable one-shot retry wake for an unfinished global transition so a
// transient progress-write failure converges without repeating the public request or restarting.
func (a *OperatorActor) ReminderCall(reminderName string, _ []byte, _, _ string) {
	if reminderName == SystemPauseFinalizeReminderName {
		a.handleSystemPauseFinalizeReminder(context.Background())
		return
	}
	if reminderName != SystemTransitionRetryReminderName {
		return
	}
	ctx := context.Background()
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		a.scheduleSystemTransitionRetry(ctx, 0)
		return
	}
	tr := st.SystemTransition
	if tr == nil || !transitionIncomplete(tr) {
		a.mu.Unlock()
		return
	}
	gen := tr.Generation
	if !a.markInFlightLocked(gen) {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	go a.runSystemTransition(ctx, gen)
}

func systemTransitionRetryDelay(attempt int) time.Duration {
	if attempt <= 1 {
		return systemTransitionRetryBaseDelay
	}
	delay := systemTransitionRetryBaseDelay
	for i := 1; i < attempt && delay < systemTransitionRetryMaxDelay; i++ {
		delay *= 2
	}
	if delay > systemTransitionRetryMaxDelay {
		delay = systemTransitionRetryMaxDelay
	}
	return delay
}

// scheduleSystemTransitionRetry persists bounded exponential backoff on the active transition and
// arms a generation-fenced durable retry wake. A retry after a transient record error re-enters
// runSystemTransition for the same generation without repeating the public pause/resume request.
func (a *OperatorActor) scheduleSystemTransitionRetry(ctx context.Context, gen uint64) {
	attempt := 1
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err == nil && st.SystemTransition != nil && (gen == 0 || st.SystemTransition.Generation == gen) {
		if !transitionIncomplete(st.SystemTransition) {
			a.mu.Unlock()
			a.unregisterSystemTransitionRetryReminder(ctx)
			return
		}
		st.SystemTransition.RetryAttempt++
		attempt = st.SystemTransition.RetryAttempt
		now := a.opts.Clock()
		st.SystemTransition.RetryDueAt = now.Add(systemTransitionRetryDelay(attempt))
		_ = a.saveStateLocked(ctx, st)
	}
	a.mu.Unlock()
	delay := systemTransitionRetryDelay(attempt)
	if reminders := a.opts.ReminderScheduler; reminders != nil {
		remCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), systemTransitionRetryTimeout)
		err := reminders.EnsureStepReminder(remCtx, OperatorActorType, GlobalOperatorActorID, SystemTransitionRetryReminderName, delay)
		cancel()
		if err == nil {
			return
		}
	}
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		<-timer.C
		a.retrySystemTransition(context.WithoutCancel(ctx), gen)
	}()
}

func (a *OperatorActor) retrySystemTransition(ctx context.Context, gen uint64) {
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		a.scheduleSystemTransitionRetry(ctx, gen)
		return
	}
	tr := st.SystemTransition
	if tr == nil || !transitionIncomplete(tr) || (gen != 0 && tr.Generation != gen) {
		a.mu.Unlock()
		return
	}
	targetGen := tr.Generation
	if !a.markInFlightLocked(targetGen) {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	go a.runSystemTransition(context.WithoutCancel(ctx), targetGen)
}

func (a *OperatorActor) unregisterSystemTransitionRetryReminder(ctx context.Context) {
	reminders := a.opts.ReminderScheduler
	if reminders == nil {
		return
	}
	remCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), systemTransitionRetryTimeout)
	defer cancel()
	_ = reminders.UnregisterStepReminder(remCtx, OperatorActorType, GlobalOperatorActorID, SystemTransitionRetryReminderName)
}

func (a *OperatorActor) applySystemTransitionTarget(
	ctx context.Context,
	gen uint64,
	tr SystemPauseTransition,
	target SystemPauseTarget,
) *RecordSystemTransitionResultReq {
	req := &RecordSystemTransitionResultReq{Generation: gen, RunID: target.RunID}
	if a.opts.SystemRunController == nil {
		req.ApplyError = "system run controller not configured"
		return req
	}
	callCtx, cancel := context.WithTimeout(ctx, systemTransitionApplyTimeout)
	defer cancel()
	if tr.DesiredPaused {
		pauseSource := target.PauseSource
		if pauseSource == "" {
			pauseSource = PauseSourceGlobal
		}
		resp, err := a.opts.SystemRunController.PauseRun(callCtx, target.RunID, &PauseRunReq{
			Reason:       tr.Reason,
			GraceSeconds: cloneIntPtr(tr.GraceSeconds),
			Immediate:    tr.Immediate,
			PauseSource:  pauseSource,
			Generation:   gen,
		})
		if err != nil {
			req.ApplyError = err.Error()
			return req
		}
		if resp == nil {
			req.ApplyError = "nil pause response"
			return req
		}
		req.RunRevision = resp.Revision
		if resp.ErrorCode != "" && resp.ErrorCode != ErrCodeNotFound && resp.ErrorCode != ErrCodeConflict {
			req.ErrorCode = resp.ErrorCode
			req.ErrorMessage = resp.ErrorMessage
			req.ApplyError = resp.ErrorMessage
			if req.ApplyError == "" {
				req.ApplyError = resp.ErrorCode
			}
			return req
		}
		req.Paused = resp.Paused
		req.Skipped = resp.Skipped || resp.ErrorCode == ErrCodeNotFound || resp.ErrorCode == ErrCodeConflict
		req.Status = resp.Status
		req.PauseSource = resp.PauseSource
		return req
	}
	resp, err := a.opts.SystemRunController.ResumeRun(callCtx, target.RunID, &ResumeRunReq{
		Source:     PauseSourceGlobal,
		Generation: gen,
	})
	if err != nil {
		req.ApplyError = err.Error()
		return req
	}
	if resp == nil {
		req.ApplyError = "nil resume response"
		return req
	}
	req.RunRevision = resp.Revision
	if resp.ErrorCode != "" && resp.ErrorCode != ErrCodeNotFound && resp.ErrorCode != ErrCodeConflict {
		req.ErrorCode = resp.ErrorCode
		req.ErrorMessage = resp.ErrorMessage
		req.ApplyError = resp.ErrorMessage
		if req.ApplyError == "" {
			req.ApplyError = resp.ErrorCode
		}
		return req
	}
	alreadyResumed := target.PreviouslyGloballyPaused &&
		resp.Skipped && resp.Status == RunStatusRunning && resp.PauseSource == ""
	req.Resumed = resp.Resumed || alreadyResumed
	req.Queued = resp.Queued
	req.Skipped = !alreadyResumed && (resp.Skipped || resp.ErrorCode == ErrCodeNotFound || resp.ErrorCode == ErrCodeConflict)
	req.Status = resp.Status
	req.PauseSource = resp.PauseSource
	return req
}

func applyTransitionResultToSummary(st *persistedOperatorState, desiredPaused bool, req *RecordSystemTransitionResultReq, now time.Time) {
	if req.ApplyError != "" || req.Skipped {
		return
	}
	summary, ok := st.Runs[req.RunID]
	if !ok {
		return
	}
	if req.RunRevision > 0 && summary.Revision > req.RunRevision {
		return
	}
	summary.SystemGeneration = maxUint64(summary.SystemGeneration, req.Generation)
	switch {
	case desiredPaused:
		if !req.Paused && !req.Queued {
			return
		}
		summary.ManualPaused = true
		summary.PauseSource = PauseSourceGlobal
		if req.PauseSource == PauseSourceEstop {
			summary.PauseSource = PauseSourceEstop
		}
		summary.ResumeQueued = false
		summary.ResumeQueuedSource = ""
	case req.Queued:
		summary.ManualPaused = true
		summary.PauseSource = PauseSourceGlobal
		summary.ResumeQueued = true
		summary.ResumeQueuedSource = PauseSourceGlobal
	case req.Resumed:
		summary.ManualPaused = false
		summary.PauseSource = ""
		summary.ResumeQueued = false
		summary.ResumeQueuedSource = ""
	default:
		return
	}
	if req.Status != "" {
		summary.Status = req.Status
	} else if !desiredPaused && req.Resumed {
		summary.Status = RunStatusRunning
	}
	summary.UpdatedAt = now
	st.Runs[req.RunID] = summary
}

// transitionHasFailedTargets reports whether any target recorded a retryable application failure.
func transitionHasFailedTargets(tr *SystemPauseTransition) bool {
	if tr == nil {
		return false
	}
	for _, target := range tr.Targets {
		if target.State == SystemTargetFailed {
			return true
		}
	}
	return false
}

// advanceQueuedResumeTargetLocked promotes a queued global resume target to confirmed once the
// authoritative RunActor projection reports the Run resumed. Caller holds a.mu.
func advanceQueuedResumeTargetLocked(st *persistedOperatorState, runID string, summary RunSummary, now time.Time) {
	tr := st.SystemTransition
	if tr == nil || tr.DesiredPaused || summary.Status == "" {
		return
	}
	if summary.ResumeQueued || summary.ManualPaused || summary.PauseSource != "" {
		return
	}
	if summary.Status == RunStatusPaused || summary.Status == RunStatusPausing ||
		summary.Status == RunStatusDeleting || summary.Status == RunStatusDeleted {
		return
	}
	if summary.SystemGeneration < tr.Generation {
		return
	}
	for i := range tr.Targets {
		target := &tr.Targets[i]
		if target.RunID != runID || target.State != SystemTargetApplied || !target.Queued {
			continue
		}
		target.Queued = false
		target.Resumed = true
		target.Status = summary.Status
		target.PauseSource = ""
		target.UpdatedAt = now
		return
	}
}

func transitionIncomplete(tr *SystemPauseTransition) bool {
	if tr == nil {
		return false
	}
	for _, target := range tr.Targets {
		if target.State != SystemTargetApplied && target.State != SystemTargetSkipped {
			return true
		}
	}
	return false
}

func buildTransitionTargets(runIDs []string, pauseSource string) []SystemPauseTarget {
	targets := make([]SystemPauseTarget, 0, len(runIDs))
	for _, runID := range runIDs {
		targets = append(targets, SystemPauseTarget{
			RunID:       runID,
			State:       SystemTargetPending,
			PauseSource: pauseSource,
		})
	}
	return targets
}

func buildResumeTransitionTargets(st persistedOperatorState, runIDs []string) []SystemPauseTarget {
	targets := buildTransitionTargets(runIDs, PauseSourceGlobal)
	for i := range targets {
		item, ok := st.Runs[targets[i].RunID]
		if !ok {
			continue
		}
		if (item.PauseSource == PauseSourceGlobal || item.PauseSource == PauseSourceEstop) &&
			(item.ManualPaused || item.Status == RunStatusPaused || item.Status == RunStatusPausing) {
			targets[i].PreviouslyGloballyPaused = true
		}
	}
	return targets
}

func validateSystemPauseRequest(req *SystemPauseReq) *SystemPauseResp {
	if req.Immediate && req.GraceSeconds != nil {
		return &SystemPauseResp{
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: "immediate and grace_seconds are mutually exclusive",
		}
	}
	if req.GraceSeconds != nil && *req.GraceSeconds <= 0 {
		return &SystemPauseResp{
			ErrorCode:    ErrCodeInvalidInput,
			ErrorMessage: fmt.Sprintf("invalid grace_seconds %d (must be > 0)", *req.GraceSeconds),
		}
	}
	return nil
}

func cloneIntPtr(in *int) *int {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

func isTerminalSummaryStatus(status RunStatus) bool {
	return status == RunStatusSucceeded || status == RunStatusFailed || status == RunStatusDeleted || status == RunStatusDeleting
}

// systemPauseTargets lists Runs a global pause must still process: non-terminal, non-manual Runs
// that are not already parked under the global pause.
func systemPauseTargets(st persistedOperatorState) []string {
	var ids []string
	for id, item := range st.Runs {
		if isTerminalSummaryStatus(item.Status) {
			continue
		}
		if item.PauseSource == PauseSourceManual || (item.ManualPaused && item.PauseSource != PauseSourceGlobal && item.PauseSource != PauseSourceEstop) {
			continue
		}
		if item.PauseSource == PauseSourceGlobal || item.PauseSource == PauseSourceEstop {
			// A globally Pausing Run may still hold a queued resume from an earlier global resume;
			// re-target it so the newer pause supersedes that queued intent. A settled globally
			// Paused Run without a queued resume is already parked and needs no RPC.
			if item.Status == RunStatusPaused && !item.ResumeQueued {
				continue
			}
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// systemResumeTargets lists Runs eligible for a global resume: non-terminal globally paused Runs.
func systemResumeTargets(st persistedOperatorState) []string {
	var ids []string
	for id, item := range st.Runs {
		if isTerminalSummaryStatus(item.Status) {
			continue
		}
		if item.PauseSource != PauseSourceGlobal && item.PauseSource != PauseSourceEstop {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// transitionPendingRunIDs lists non-terminal, non-manual Runs still pending in the active
// transition. Unioning them with the summary-derived targets lets an immediate pause→resume or
// pause→resume→pause supersede the in-flight transition before its results are recorded.
func transitionPendingRunIDs(st persistedOperatorState) []string {
	tr := st.SystemTransition
	if tr == nil {
		return nil
	}
	var ids []string
	for _, target := range tr.Targets {
		if target.State == SystemTargetApplied || target.State == SystemTargetSkipped {
			continue
		}
		if item, ok := st.Runs[target.RunID]; ok {
			if isTerminalSummaryStatus(item.Status) || item.PauseSource == PauseSourceManual {
				continue
			}
		}
		ids = append(ids, target.RunID)
	}
	return ids
}

// mergeRunIDs returns the sorted union of run ID lists without duplicates.
func mergeRunIDs(lists ...[]string) []string {
	seen := make(map[string]struct{})
	var merged []string
	for _, list := range lists {
		for _, id := range list {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			merged = append(merged, id)
		}
	}
	sort.Strings(merged)
	return merged
}

func persistedGlobalPausedRunIDs(st persistedOperatorState) []string {
	var ids []string
	for id, item := range st.Runs {
		if isTerminalSummaryStatus(item.Status) {
			continue
		}
		if (item.PauseSource == PauseSourceGlobal || item.PauseSource == PauseSourceEstop) && (item.ManualPaused || item.Status == RunStatusPaused || item.Status == RunStatusPausing) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func buildSystemPauseResp(st persistedOperatorState) *SystemPauseResp {
	resp := &SystemPauseResp{
		AffectedRunIDs: persistedGlobalPausedRunIDs(st),
		ResumedRunIDs:  []string{},
		QueuedRunIDs:   []string{},
		AppliedRunIDs:  []string{},
		FailedRuns:     map[string]string{},
		Generation:     st.SystemGeneration,
		Revision:       st.StatusRevision,
		UpdatedAt:      st.StatusUpdatedAt,
	}
	if sp := st.SystemPause; sp != nil && sp.Paused {
		resp.Paused = true
		resp.EStop = sp.EStop
		if sp.EStop {
			resp.PauseSource = PauseSourceEstop
		}
		resp.Reason = sp.Reason
		resp.GraceSeconds = cloneIntPtr(sp.GraceSeconds)
		resp.Immediate = sp.Immediate
		resp.UpdatedAt = latestTime(resp.UpdatedAt, sp.UpdatedAt)
		resp.Revision = maxUint64(resp.Revision, sp.Revision)
		resp.Generation = maxUint64(resp.Generation, sp.Generation)
		if !sp.PausedAt.IsZero() {
			at := sp.PausedAt
			resp.PausedAt = &at
		}
	}
	if tr := st.SystemTransition; tr != nil {
		applySystemTransitionResp(resp, tr)
	}
	if sp := st.SystemPause; sp != nil && sp.Paused && sp.EStop {
		applyWorkerEstopOutcomes(resp, sp)
	}
	if pending := st.PendingSystemPause; pending != nil {
		resp.Paused = true
		resp.Reason = pending.Reason
		resp.GraceSeconds = cloneIntPtr(pending.GraceSeconds)
		resp.Immediate = pending.Immediate
		resp.Generation = maxUint64(resp.Generation, pending.Generation)
		if !pending.RequestedAt.IsZero() {
			at := pending.RequestedAt
			resp.PausedAt = &at
		}
		resp.PendingRunIDs = append([]string(nil), pending.TargetRunIDs...)
		sort.Strings(resp.PendingRunIDs)
		resp.PendingCount = len(resp.PendingRunIDs)
	}
	countPausedRunsResp(resp, st.Runs)
	if st.PendingSystemPause != nil {
		resp = applyOptimisticPause(resp, st)
	}
	return resp
}

func applyWorkerEstopOutcomes(resp *SystemPauseResp, sp *SystemPauseState) {
	if sp == nil || sp.WorkerEstop == nil || sp.WorkerEstop.Generation != sp.Generation {
		resp.WorkerEstopStatus = WorkerEstopStatusPending
		return
	}
	outcomes := sp.WorkerEstop
	resp.KilledLeases = outcomes.KilledLeases
	resp.WorkerAcks = append([]WorkerEstopAck(nil), outcomes.WorkerAcks...)
	resp.UnreachableWorkers = append([]string(nil), outcomes.UnreachableWorkers...)
	resp.WorkerDiscoveryError = outcomes.DiscoveryError
	switch {
	case outcomes.DiscoveryFailed:
		resp.WorkerEstopStatus = WorkerEstopStatusDiscoveryFailed
	case len(outcomes.UnreachableWorkers) > 0:
		resp.WorkerEstopStatus = WorkerEstopStatusUnreachable
	default:
		resp.WorkerEstopStatus = WorkerEstopStatusConfirmed
	}
}

func applySystemTransitionResp(resp *SystemPauseResp, tr *SystemPauseTransition) {
	resp.Generation = maxUint64(resp.Generation, tr.Generation)
	for _, target := range tr.Targets {
		switch target.State {
		case SystemTargetPending, "":
			resp.PendingRunIDs = append(resp.PendingRunIDs, target.RunID)
			resp.PendingCount++
		case SystemTargetApplied:
			resp.AppliedRunIDs = append(resp.AppliedRunIDs, target.RunID)
			if !tr.DesiredPaused {
				switch {
				case target.Queued:
					resp.QueuedRunIDs = append(resp.QueuedRunIDs, target.RunID)
					resp.QueuedCount++
				case target.Resumed:
					resp.ResumedRunIDs = append(resp.ResumedRunIDs, target.RunID)
				}
			}
		case SystemTargetFailed:
			msg := target.Error
			if msg == "" {
				msg = "transition target failed"
			}
			resp.FailedRuns[target.RunID] = msg
		}
	}
	sort.Strings(resp.PendingRunIDs)
	sort.Strings(resp.AppliedRunIDs)
	sort.Strings(resp.QueuedRunIDs)
	sort.Strings(resp.ResumedRunIDs)
	if resp.UpdatedAt.IsZero() {
		resp.UpdatedAt = tr.StartedAt
	}
}

func countPausedRunsResp(resp *SystemPauseResp, runs map[string]RunSummary) {
	for _, item := range runs {
		if isTerminalSummaryStatus(item.Status) {
			continue
		}
		parked := item.ManualPaused || item.Status == RunStatusPaused || item.Status == RunStatusPausing
		switch item.PauseSource {
		case PauseSourceGlobal, PauseSourceEstop:
			if parked {
				resp.GlobalPausedCount++
			}
		case PauseSourceManual:
			if parked {
				resp.ManualPausedCount++
			}
		default:
			if item.ManualPaused {
				resp.ManualPausedCount++
			}
		}
	}
}

// optimisticSystemRespLocked renders the immediate response of a just-persisted transition:
// pending pause targets already count as globally paused, pending resume targets no longer count.
func optimisticSystemRespLocked(st persistedOperatorState) *SystemPauseResp {
	resp := buildSystemPauseResp(st)
	tr := st.SystemTransition
	if tr == nil {
		return resp
	}
	if !tr.DesiredPaused {
		return applyOptimisticResume(resp, st, tr.StartedAt)
	}
	return applyOptimisticPause(resp, st)
}

func applyOptimisticResume(resp *SystemPauseResp, st persistedOperatorState, startedAt time.Time) *SystemPauseResp {
	resp.Paused = false
	resp.PausedAt = nil
	resp.Reason = ""
	resp.GraceSeconds = nil
	resp.Immediate = false
	resp.UpdatedAt = startedAt
	// Pending targets stay in PendingRunIDs/PendingCount until the RunActor confirms the outcome;
	// ResumedRunIDs only lists confirmed resumes from the authoritative transition record.
	pendingSet := make(map[string]struct{}, len(resp.PendingRunIDs))
	for _, id := range resp.PendingRunIDs {
		pendingSet[id] = struct{}{}
	}
	for id := range pendingSet {
		item, ok := st.Runs[id]
		if !ok || isTerminalSummaryStatus(item.Status) {
			continue
		}
		if (item.PauseSource == PauseSourceGlobal || item.PauseSource == PauseSourceEstop) && (item.ManualPaused || item.Status == RunStatusPaused || item.Status == RunStatusPausing) {
			if resp.GlobalPausedCount > 0 {
				resp.GlobalPausedCount--
			}
		}
	}
	return resp
}

func applyOptimisticPause(resp *SystemPauseResp, st persistedOperatorState) *SystemPauseResp {
	resp.Paused = true
	affected := make(map[string]struct{}, len(resp.AffectedRunIDs))
	for _, id := range resp.AffectedRunIDs {
		affected[id] = struct{}{}
	}
	for _, id := range resp.PendingRunIDs {
		if _, ok := affected[id]; ok {
			continue
		}
		affected[id] = struct{}{}
		resp.AffectedRunIDs = append(resp.AffectedRunIDs, id)
		item, exists := st.Runs[id]
		if !exists {
			resp.GlobalPausedCount++
			continue
		}
		if isTerminalSummaryStatus(item.Status) || item.PauseSource == PauseSourceManual {
			continue
		}
		alreadyCounted := (item.PauseSource == PauseSourceGlobal || item.PauseSource == PauseSourceEstop) && (item.ManualPaused || item.Status == RunStatusPaused || item.Status == RunStatusPausing)
		if !alreadyCounted {
			resp.GlobalPausedCount++
		}
	}
	sort.Strings(resp.AffectedRunIDs)
	return resp
}

func maxUint64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

// systemPauseDisplayChanged reports whether the dashboard-visible pause snapshot changed, which
// happens when provenance counts or affected runs move between manual and global pause even while
// the lock itself stays active.
func systemPauseDisplayChanged(before, after *SystemPauseResp) bool {
	if before.Paused != after.Paused || before.EStop != after.EStop || before.PauseSource != after.PauseSource ||
		before.Reason != after.Reason || before.Immediate != after.Immediate ||
		before.GlobalPausedCount != after.GlobalPausedCount || before.ManualPausedCount != after.ManualPausedCount ||
		before.PendingCount != after.PendingCount {
		return true
	}
	if !equalIntPtr(before.GraceSeconds, after.GraceSeconds) {
		return true
	}
	return !equalStringSlices(before.AffectedRunIDs, after.AffectedRunIDs) ||
		!equalStringSlices(before.PendingRunIDs, after.PendingRunIDs) ||
		!equalStringSlices(before.QueuedRunIDs, after.QueuedRunIDs) ||
		!equalStringSlices(before.ResumedRunIDs, after.ResumedRunIDs) ||
		!equalStringSlices(before.AppliedRunIDs, after.AppliedRunIDs)
}

func equalIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func latestTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// bumpSystemStatusLocked advances the monotonic system status revision and timestamp. Caller
// holds a.mu.
func (a *OperatorActor) bumpSystemStatusLocked(st *persistedOperatorState, now time.Time) {
	st.StatusRevision++
	st.StatusUpdatedAt = now
	if st.SystemPause != nil {
		st.SystemPause.Revision = st.StatusRevision
		st.SystemPause.UpdatedAt = now
	}
}

// recoverSystemTransitionLocked normalizes legacy persisted state (a pause lock without a
// transition record, or the reverse) and marks an incomplete transition's generation in flight so
// startup recovery re-drives it idempotently. Caller holds a.mu.
func (a *OperatorActor) recoverSystemTransitionLocked(ctx context.Context, st *persistedOperatorState) (uint64, error) {
	now := a.opts.Clock()
	changed := pruneExpiredSchedulingLeasesLocked(st, now)
	if st.PendingSystemPause != nil {
		return a.recoverPendingSystemPauseLocked(ctx, st, now, changed)
	}
	if a.normalizePauseLockWithoutTransitionLocked(st, now) {
		changed = true
	}
	if a.normalizeTransitionForRecoveryLocked(st) {
		changed = true
	}
	if changed {
		a.bumpSystemStatusLocked(st, now)
		if err := a.saveStateLocked(ctx, *st); err != nil {
			return 0, err
		}
	}
	tr := st.SystemTransition
	if tr == nil || !transitionIncomplete(tr) {
		return 0, nil
	}
	if a.markInFlightLocked(tr.Generation) {
		return tr.Generation, nil
	}
	return 0, nil
}

// recoverPendingSystemPauseLocked finalizes a deferred pause whose leases have all drained and
// persists any pruned expired leases. Caller holds a.mu.
func (a *OperatorActor) recoverPendingSystemPauseLocked(ctx context.Context, st *persistedOperatorState, now time.Time, changed bool) (uint64, error) {
	if activeSchedulingLeaseCountLocked(*st) == 0 {
		_, startGen, finErr := a.finalizePendingPauseLocked(ctx, st, now)
		return startGen, finErr
	}
	if changed {
		if err := a.saveStateLocked(ctx, *st); err != nil {
			return 0, err
		}
	}
	return 0, nil
}

// normalizePauseLockWithoutTransitionLocked builds the missing transition for a legacy pause lock
// whose transition record was never persisted. Caller holds a.mu.
func (a *OperatorActor) normalizePauseLockWithoutTransitionLocked(st *persistedOperatorState, now time.Time) bool {
	sp := st.SystemPause
	if sp == nil || !sp.Paused || st.SystemTransition != nil {
		return false
	}
	gen := st.SystemGeneration
	if gen == 0 {
		gen = 1
	}
	if gen > st.SystemGeneration {
		st.SystemGeneration = gen
	}
	if sp.Generation < gen {
		sp.Generation = gen
	}
	if sp.PausedAt.IsZero() {
		sp.PausedAt = now
		sp.UpdatedAt = now
	}
	tr := &SystemPauseTransition{
		Generation:    gen,
		DesiredPaused: true,
		Reason:        sp.Reason,
		GraceSeconds:  cloneIntPtr(sp.GraceSeconds),
		Immediate:     sp.Immediate || sp.EStop,
		PausedAt:      sp.PausedAt,
		StartedAt:     now,
	}
	if sp.EStop {
		tr.Targets = buildTransitionTargets(systemPauseTargets(*st), PauseSourceEstop)
	} else {
		tr.Targets = buildTransitionTargets(systemPauseTargets(*st), PauseSourceGlobal)
	}
	if len(tr.Targets) == 0 {
		tr.CompletedAt = now
	}
	st.SystemTransition = tr
	sp.Transition = tr
	return true
}

// normalizeTransitionForRecoveryLocked repairs generation mismatches and an orphaned pause
// transition whose lock record is missing. Caller holds a.mu.
func (a *OperatorActor) normalizeTransitionForRecoveryLocked(st *persistedOperatorState) bool {
	tr := st.SystemTransition
	if tr == nil {
		return false
	}
	changed := false
	if tr.Generation == 0 {
		tr.Generation = st.SystemGeneration
		changed = true
	}
	if tr.Generation > st.SystemGeneration {
		st.SystemGeneration = tr.Generation
		changed = true
	}
	if tr.DesiredPaused && (st.SystemPause == nil || !st.SystemPause.Paused) {
		estop := false
		for _, target := range tr.Targets {
			if target.PauseSource == PauseSourceEstop {
				estop = true
				break
			}
		}
		st.SystemPause = &SystemPauseState{
			Paused:       true,
			EStop:        estop,
			Reason:       tr.Reason,
			GraceSeconds: cloneIntPtr(tr.GraceSeconds),
			Immediate:    tr.Immediate || estop,
			PausedAt:     tr.PausedAt,
			UpdatedAt:    tr.StartedAt,
			Generation:   tr.Generation,
			Transition:   tr,
		}
		changed = true
	}
	return changed
}
