package run

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// effectiveSystemPauseLocked reports whether fresh scheduling is effectively paused, including a
// Pause All that is waiting for in-flight admission leases to drain. Caller holds a.mu.
func effectiveSystemPauseLocked(st persistedOperatorState) (bool, string, uint64) {
	if sp := st.SystemPause; sp != nil && sp.Paused {
		gen := maxUint64(sp.Generation, st.SystemGeneration)
		return true, sp.Reason, gen
	}
	if pending := st.PendingSystemPause; pending != nil {
		gen := maxUint64(pending.Generation, st.SystemGeneration)
		return true, pending.Reason, gen
	}
	return false, "", 0
}

// pruneExpiredSchedulingLeasesLocked removes leases whose bounded TTL has elapsed so a crashed
// RunActor can never strand a deferred pause forever. Caller holds a.mu.
func pruneExpiredSchedulingLeasesLocked(st *persistedOperatorState, now time.Time) bool {
	var expired []string
	for id, lease := range st.SchedulingLeases {
		if !lease.ExpiresAt.IsZero() && !now.Before(lease.ExpiresAt) {
			expired = append(expired, id)
		}
	}
	for _, id := range expired {
		delete(st.SchedulingLeases, id)
	}
	return len(expired) > 0
}

func activeSchedulingLeaseCountLocked(st persistedOperatorState) int {
	return len(st.SchedulingLeases)
}

func earliestSchedulingLeaseExpiryLocked(st persistedOperatorState) time.Time {
	var earliest time.Time
	for _, lease := range st.SchedulingLeases {
		if lease.ExpiresAt.IsZero() {
			continue
		}
		if earliest.IsZero() || lease.ExpiresAt.Before(earliest) {
			earliest = lease.ExpiresAt
		}
	}
	return earliest
}

func systemPausedMessage(reason string) string {
	msg := "system is globally paused; fresh work admission is fenced until SystemResume"
	if trimmed := strings.TrimSpace(reason); trimmed != "" {
		msg = "system is globally paused (" + trimmed + "); fresh work admission is fenced until SystemResume"
	}
	return msg
}

// BeginSchedulingAdmission grants a bounded lease for one fresh RunActor side effect. It is
// serialized with Pause All inside the OperatorActor turn: either the lease is recorded before a
// pending pause is observed (and Pause All defers its lock commit until the lease drains), or the
// pause is already effective and fresh admission is refused.
func (a *OperatorActor) BeginSchedulingAdmission(ctx context.Context, req *BeginSchedulingAdmissionReq) (*BeginSchedulingAdmissionResp, error) {
	if req == nil {
		req = &BeginSchedulingAdmissionReq{}
	}
	now := a.opts.Clock()
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	pruned := pruneExpiredSchedulingLeasesLocked(&st, now)
	if st.PendingSystemPause != nil {
		if activeSchedulingLeaseCountLocked(st) == 0 {
			resp, startGen, finErr := a.finalizePendingPauseLocked(ctx, &st, now)
			a.mu.Unlock()
			if finErr != nil {
				return nil, finErr
			}
			a.finishPendingPauseFinalization(ctx, resp, startGen)
			return deniedSchedulingAdmission(resp), nil
		}
		if pruned {
			if saveErr := a.saveStateLocked(ctx, st); saveErr != nil {
				a.mu.Unlock()
				return nil, saveErr
			}
		}
		paused, reason, gen := effectiveSystemPauseLocked(st)
		a.mu.Unlock()
		return deniedSchedulingAdmission(&SystemPauseResp{Paused: paused, Reason: reason, Generation: gen}), nil
	}
	if paused, reason, gen := effectiveSystemPauseLocked(st); paused {
		if pruned {
			if saveErr := a.saveStateLocked(ctx, st); saveErr != nil {
				a.mu.Unlock()
				return nil, saveErr
			}
		}
		a.mu.Unlock()
		return deniedSchedulingAdmission(&SystemPauseResp{Paused: true, Reason: reason, Generation: gen}), nil
	}
	leaseID := a.newSchedulingLeaseIDLocked(&st, req.RunID, now)
	if st.SchedulingLeases == nil {
		st.SchedulingLeases = make(map[string]SchedulingAdmissionLease)
	}
	st.SchedulingLeases[leaseID] = SchedulingAdmissionLease{
		LeaseID:   leaseID,
		RunID:     strings.TrimSpace(req.RunID),
		ExpiresAt: now.Add(a.opts.SchedulingAdmissionLeaseTTL),
	}
	if saveErr := a.saveStateLocked(ctx, st); saveErr != nil {
		a.mu.Unlock()
		return nil, saveErr
	}
	a.mu.Unlock()
	return &BeginSchedulingAdmissionResp{Granted: true, LeaseID: leaseID}, nil
}

func deniedSchedulingAdmission(resp *SystemPauseResp) *BeginSchedulingAdmissionResp {
	reason := ""
	gen := uint64(0)
	if resp != nil {
		reason = resp.Reason
		gen = resp.Generation
	}
	return &BeginSchedulingAdmissionResp{
		Granted:      false,
		Paused:       true,
		ErrorCode:    ErrCodeSystemPaused,
		ErrorMessage: systemPausedMessage(reason),
		Generation:   gen,
	}
}

func (a *OperatorActor) newSchedulingLeaseIDLocked(st *persistedOperatorState, runID string, now time.Time) string {
	runID = strings.TrimSpace(runID)
	for {
		a.nextLeaseSeq++
		id := fmt.Sprintf("lease-%s-%d-%d", runID, now.UnixNano(), a.nextLeaseSeq)
		if _, exists := st.SchedulingLeases[id]; !exists {
			return id
		}
	}
}

// EndSchedulingAdmission releases a lease. Releasing the last active lease while a Pause All is
// pending finalizes the durable lock commit and starts the generation-fenced per-Run transition.
func (a *OperatorActor) EndSchedulingAdmission(ctx context.Context, req *EndSchedulingAdmissionReq) (*EndSchedulingAdmissionResp, error) {
	if req == nil || strings.TrimSpace(req.LeaseID) == "" {
		return &EndSchedulingAdmissionResp{OK: true}, nil
	}
	now := a.opts.Clock()
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	changed := pruneExpiredSchedulingLeasesLocked(&st, now)
	if _, exists := st.SchedulingLeases[req.LeaseID]; exists {
		delete(st.SchedulingLeases, req.LeaseID)
		changed = true
	}
	if st.PendingSystemPause != nil && activeSchedulingLeaseCountLocked(st) == 0 {
		resp, startGen, finErr := a.finalizePendingPauseLocked(ctx, &st, now)
		a.mu.Unlock()
		if finErr != nil {
			return nil, finErr
		}
		a.finishPendingPauseFinalization(ctx, resp, startGen)
		return &EndSchedulingAdmissionResp{OK: true, Finalized: true}, nil
	}
	if changed {
		if saveErr := a.saveStateLocked(ctx, st); saveErr != nil {
			a.mu.Unlock()
			return nil, saveErr
		}
	}
	a.mu.Unlock()
	return &EndSchedulingAdmissionResp{OK: true}, nil
}

// finalizePendingPauseLocked converts a deferred pending pause into the durable global lock and
// transition once every admission lease has drained. Caller holds a.mu.
func (a *OperatorActor) finalizePendingPauseLocked(ctx context.Context, st *persistedOperatorState, now time.Time) (*SystemPauseResp, uint64, error) {
	pending := st.PendingSystemPause
	if pending == nil {
		return buildSystemPauseResp(*st), 0, nil
	}
	eligible := filterPauseEligibleLocked(*st, mergeRunIDs(pending.TargetRunIDs, systemPauseTargets(*st), transitionPendingRunIDs(*st)))
	if a.opts.SystemRunController == nil && len(eligible) > 0 {
		return nil, 0, fmt.Errorf("operator: system run controller not configured")
	}
	gen := pending.Generation
	if gen == 0 {
		gen = st.SystemGeneration + 1
	}
	// Every deferred finalization path (admission release, reminder, recovery) must establish the
	// work-plane evacuation fence before committing the durable pause lock.
	latchChanged, latchErr := a.syncWorkPlaneLatchLocked(ctx, st, gen, true)
	if latchErr != nil {
		if latchChanged {
			if saveErr := a.saveStateLocked(ctx, *st); saveErr != nil {
				return nil, 0, saveErr
			}
		}
		a.scheduleSystemPauseFinalizeReminder(ctx, time.Second)
		return nil, 0, latchErr
	}
	if gen > st.SystemGeneration {
		st.SystemGeneration = gen
	}
	pausedAt := pending.RequestedAt
	if pausedAt.IsZero() {
		pausedAt = now
	}
	lock := &SystemPauseState{
		Paused:       true,
		Reason:       pending.Reason,
		GraceSeconds: cloneIntPtr(pending.GraceSeconds),
		Immediate:    pending.Immediate,
		PausedAt:     pausedAt,
		UpdatedAt:    now,
		Generation:   gen,
	}
	tr := &SystemPauseTransition{
		Generation:    gen,
		DesiredPaused: true,
		Reason:        lock.Reason,
		GraceSeconds:  cloneIntPtr(pending.GraceSeconds),
		Immediate:     pending.Immediate,
		PausedAt:      pausedAt,
		StartedAt:     now,
		Targets:       buildTransitionTargets(eligible, PauseSourceGlobal),
	}
	if len(tr.Targets) == 0 {
		tr.CompletedAt = now
	}
	lock.Transition = tr
	st.SystemPause = lock
	st.SystemTransition = tr
	st.PendingSystemPause = nil
	a.bumpSystemStatusLocked(st, now)
	if err := a.saveStateLocked(ctx, *st); err != nil {
		return nil, 0, err
	}
	startGen := uint64(0)
	if len(tr.Targets) > 0 && a.markInFlightLocked(gen) {
		startGen = gen
	}
	return optimisticSystemRespLocked(*st), startGen, nil
}

func (a *OperatorActor) finishPendingPauseFinalization(ctx context.Context, resp *SystemPauseResp, startGen uint64) {
	if startGen != 0 {
		go a.runSystemTransition(context.WithoutCancel(ctx), startGen)
	}
	a.unregisterSystemPauseFinalizeReminder(ctx)
	if resp != nil {
		a.publishSystemPauseStatus(ctx, resp)
	}
}

func filterPauseEligibleLocked(st persistedOperatorState, ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		item, ok := st.Runs[id]
		if ok {
			if isTerminalSummaryStatus(item.Status) || item.PauseSource == PauseSourceManual {
				continue
			}
		}
		out = append(out, id)
	}
	return out
}

func (a *OperatorActor) scheduleSystemPauseFinalizeReminder(ctx context.Context, delay time.Duration) {
	if delay <= 0 {
		delay = time.Second
	}
	if reminders := a.opts.ReminderScheduler; reminders != nil {
		remCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), systemTransitionRetryTimeout)
		err := reminders.EnsureStepReminder(remCtx, OperatorActorType, GlobalOperatorActorID, SystemPauseFinalizeReminderName, delay)
		cancel()
		if err == nil {
			return
		}
	}
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		<-timer.C
		a.handleSystemPauseFinalizeReminder(context.WithoutCancel(ctx))
	}()
}

func (a *OperatorActor) unregisterSystemPauseFinalizeReminder(ctx context.Context) {
	reminders := a.opts.ReminderScheduler
	if reminders == nil {
		return
	}
	remCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), systemTransitionRetryTimeout)
	defer cancel()
	_ = reminders.UnregisterStepReminder(remCtx, OperatorActorType, GlobalOperatorActorID, SystemPauseFinalizeReminderName)
}

func (a *OperatorActor) handleSystemPauseFinalizeReminder(ctx context.Context) {
	now := a.opts.Clock()
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		a.scheduleSystemPauseFinalizeReminder(ctx, time.Second)
		return
	}
	pruned := pruneExpiredSchedulingLeasesLocked(&st, now)
	if st.PendingSystemPause == nil && st.PendingSystemEstop != nil {
		resp, startGen, recErr := a.reconcilePendingEstopLocked(ctx, &st, now)
		a.mu.Unlock()
		if recErr != nil {
			a.scheduleSystemPauseFinalizeReminder(ctx, time.Second)
			return
		}
		a.finishPendingPauseFinalization(ctx, resp, startGen)
		return
	}
	if st.PendingSystemPause == nil {
		if pruned {
			_ = a.saveStateLocked(ctx, st)
		}
		a.mu.Unlock()
		return
	}
	if activeSchedulingLeaseCountLocked(st) == 0 {
		resp, startGen, finErr := a.finalizePendingPauseLocked(ctx, &st, now)
		a.mu.Unlock()
		if finErr != nil {
			a.scheduleSystemPauseFinalizeReminder(ctx, time.Second)
			return
		}
		a.finishPendingPauseFinalization(ctx, resp, startGen)
		return
	}
	if pruned {
		if saveErr := a.saveStateLocked(ctx, st); saveErr != nil {
			a.mu.Unlock()
			a.scheduleSystemPauseFinalizeReminder(ctx, time.Second)
			return
		}
	}
	earliest := earliestSchedulingLeaseExpiryLocked(st)
	a.mu.Unlock()
	delay := time.Second
	if !earliest.IsZero() {
		delay = earliest.Sub(now)
		if delay < 50*time.Millisecond {
			delay = 50 * time.Millisecond
		}
	}
	a.scheduleSystemPauseFinalizeReminder(ctx, delay)
}

// pendingPauseFinalizeDelayLocked returns the delay until a pending pause should next attempt
// finalization, or zero when no pending pause is waiting for leases. Caller holds a.mu.
func pendingPauseFinalizeDelayLocked(st persistedOperatorState, now time.Time) time.Duration {
	if st.PendingSystemEstop != nil {
		return time.Second
	}
	if st.PendingSystemPause == nil {
		return 0
	}
	if activeSchedulingLeaseCountLocked(st) == 0 {
		if st.WorkPlaneLatch != nil && !st.WorkPlaneLatch.Synced {
			return time.Second
		}
		return 0
	}
	earliest := earliestSchedulingLeaseExpiryLocked(st)
	if earliest.IsZero() {
		return time.Second
	}
	delay := earliest.Sub(now)
	if delay < 50*time.Millisecond {
		delay = 50 * time.Millisecond
	}
	return delay
}
