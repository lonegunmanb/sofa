package run

import (
	"context"
	"time"
)

// WorkPlaneLatchState is the durable generation-scoped auto-resume-blocked intent for the
// work-plane registry. Synced=true means the registry acknowledged the desired latch value for
// Generation. Synced=false records an uncertain write that recovery must reconcile.
type WorkPlaneLatchState struct {
	Generation uint64 `json:"generation,omitempty"`
	Blocked    bool   `json:"blocked"`
	Synced     bool   `json:"synced,omitempty"`
}

// pendingPauseGenerationLocked returns the generation reserved by a deferred pause. Caller holds
// a.mu.
func pendingPauseGenerationLocked(st persistedOperatorState) uint64 {
	gen := st.PendingSystemPause.Generation
	if gen == 0 {
		gen = st.SystemGeneration + 1
	}
	return max(gen, st.SystemGeneration)
}

// pendingEstopGenerationLocked returns the generation reserved by a deferred E-Stop. Caller holds
// a.mu.
func pendingEstopGenerationLocked(st persistedOperatorState) uint64 {
	gen := st.PendingSystemEstop.Generation
	if gen == 0 {
		gen = st.SystemGeneration
	}
	return max(gen, st.SystemGeneration)
}

// pauseLatchGenerationLocked returns the generation whose work-plane latch must be blocked for
// the current Pause All intent. Caller holds a.mu.
func pauseLatchGenerationLocked(st persistedOperatorState) uint64 {
	if st.PendingSystemEstop != nil {
		return max(pendingEstopGenerationLocked(st), st.SystemGeneration+1)
	}
	if st.PendingSystemPause != nil {
		return pendingPauseGenerationLocked(st)
	}
	if st.SystemPause != nil && st.SystemPause.Paused {
		return max(st.SystemPause.Generation, st.SystemGeneration)
	}
	return st.SystemGeneration + 1
}

// authoritativeLatchIntentLocked derives the desired work-plane latch value from the durable
// pause/resume state so a pending reconciliation can never apply a stale clear over a newer pause.
func authoritativeLatchIntentLocked(st persistedOperatorState) (bool, uint64) {
	gen := st.SystemGeneration
	if tr := st.SystemTransition; tr != nil && tr.Generation > gen {
		gen = tr.Generation
	}
	if st.PendingSystemEstop != nil {
		estopGen := pendingEstopGenerationLocked(st)
		if estopGen >= gen {
			return true, estopGen
		}
	}
	if st.PendingSystemPause != nil {
		pauseGen := pendingPauseGenerationLocked(st)
		if pauseGen >= gen {
			return true, pauseGen
		}
	}
	if st.SystemPause != nil && st.SystemPause.Paused {
		return true, max(st.SystemPause.Generation, st.SystemGeneration)
	}
	return false, gen
}

// retryWorkPlaneLatchLocked writes the work-plane auto-resume latch for gen/blocked with a small
// bounded synchronous retry so a transient endpoint error never leaves a committed transition
// unfenced. It records the durable intent on failure. Caller holds a.mu.
func (a *OperatorActor) retryWorkPlaneLatchLocked(ctx context.Context, st *persistedOperatorState, gen uint64, blocked bool, attempts int) (bool, error) {
	if a.opts.NibClient == nil {
		return false, nil
	}
	if cur := st.WorkPlaneLatch; cur != nil && cur.Generation == gen && cur.Blocked == blocked && cur.Synced {
		return false, nil
	}
	if attempts < 1 {
		attempts = 1
	}
	var err error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			delay := time.Duration(i) * 10 * time.Millisecond
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				err = ctx.Err()
				i = attempts
				continue
			case <-timer.C:
			}
		}
		err = a.setAutoResumeBlocked(ctx, blocked)
		if err == nil {
			cur := st.WorkPlaneLatch
			if cur == nil || cur.Generation != gen || cur.Blocked != blocked || !cur.Synced {
				st.WorkPlaneLatch = &WorkPlaneLatchState{Generation: gen, Blocked: blocked, Synced: true}
				return true, nil
			}
			return false, nil
		}
	}
	changed := false
	if cur := st.WorkPlaneLatch; cur == nil || cur.Generation != gen || cur.Blocked != blocked || cur.Synced {
		st.WorkPlaneLatch = &WorkPlaneLatchState{Generation: gen, Blocked: blocked, Synced: false}
		changed = true
	}
	return changed, err
}

// syncWorkPlaneLatchLocked writes the work-plane auto-resume latch for gen/blocked and records
// the durable intent. It returns whether persisted state changed. Caller holds a.mu.
func (a *OperatorActor) syncWorkPlaneLatchLocked(ctx context.Context, st *persistedOperatorState, gen uint64, blocked bool) (bool, error) {
	if a.opts.NibClient == nil {
		return false, nil
	}
	cur := st.WorkPlaneLatch
	if cur != nil && cur.Generation == gen && cur.Blocked == blocked && cur.Synced {
		return false, nil
	}
	err := a.setAutoResumeBlocked(ctx, blocked)
	if err != nil {
		if cur == nil || cur.Generation != gen || cur.Blocked != blocked || cur.Synced {
			st.WorkPlaneLatch = &WorkPlaneLatchState{Generation: gen, Blocked: blocked, Synced: false}
			return true, err
		}
		return false, err
	}
	if cur == nil || cur.Generation != gen || cur.Blocked != blocked || !cur.Synced {
		st.WorkPlaneLatch = &WorkPlaneLatchState{Generation: gen, Blocked: blocked, Synced: true}
		return true, nil
	}
	return false, nil
}

// markWorkPlaneLatchIntentLocked records an unsynced generation-scoped latch intent without
// issuing HTTP. It returns whether the persisted intent changed. Caller holds a.mu.
func markWorkPlaneLatchIntentLocked(st *persistedOperatorState, gen uint64, blocked bool) bool {
	if cur := st.WorkPlaneLatch; cur != nil && cur.Generation == gen && cur.Blocked == blocked {
		return false
	}
	st.WorkPlaneLatch = &WorkPlaneLatchState{Generation: gen, Blocked: blocked}
	return true
}

// workPlaneLatchPendingSync reports whether state holds an unsynced intent for gen/blocked.
func workPlaneLatchPendingSync(st persistedOperatorState, gen uint64, blocked bool) bool {
	cur := st.WorkPlaneLatch
	return cur != nil && !cur.Synced && cur.Generation == gen && cur.Blocked == blocked
}

// reconcilePendingWorkPlaneLatch retries an unsynced latch intent only while it remains the
// current stored intent, so a stale clear can never override a newer pause generation.
func (a *OperatorActor) reconcilePendingWorkPlaneLatch(ctx context.Context, gen uint64, blocked bool) error {
	a.mu.Lock()
	st, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return err
	}
	if !workPlaneLatchPendingSync(st, gen, blocked) {
		a.mu.Unlock()
		return nil
	}
	changed, recErr := a.reconcileWorkPlaneLatchLocked(ctx, &st)
	if recErr == nil && changed {
		recErr = a.saveStateLocked(ctx, st)
	}
	a.mu.Unlock()
	return recErr
}

// reconcileWorkPlaneLatchLocked retries an uncertain work-plane latch write using the current
// authoritative intent. Caller holds a.mu.
func (a *OperatorActor) reconcileWorkPlaneLatchLocked(ctx context.Context, st *persistedOperatorState) (bool, error) {
	if a.opts.NibClient == nil || st.WorkPlaneLatch == nil || st.WorkPlaneLatch.Synced {
		return false, nil
	}
	desired, gen := authoritativeLatchIntentLocked(*st)
	cur := st.WorkPlaneLatch
	changed := false
	if cur.Generation != gen || cur.Blocked != desired {
		st.WorkPlaneLatch = &WorkPlaneLatchState{Generation: gen, Blocked: desired}
		cur = st.WorkPlaneLatch
		changed = true
	}
	if err := a.setAutoResumeBlocked(ctx, desired); err != nil {
		return changed, err
	}
	cur.Synced = true
	return true, nil
}
