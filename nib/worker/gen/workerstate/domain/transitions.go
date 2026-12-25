package domain

import (
	"maps"
	"slices"
	"strings"
)

// Init initializes the process identity and bounded ledgers exactly once.
// ProcessID is canonicalized by trimming surrounding whitespace; a
// whitespace-only ID is rejected. Initialization is one-shot per process
// incarnation: once st carries a
// non-empty process identity, repeated calls leave st untouched and return
// InitRejected (process rotation is modeled by SelfFenceRotate, not Init).
// Invalid input also leaves the existing state untouched.
func Init(st *State, req InitReq) (InitOutcome, InitResp) {
	if st != nil && st.ProcessID != "" {
		return InitRejected, InitResp{
			Outcome:        InitRejected,
			ProcessID:      st.ProcessID,
			MaxConcurrency: st.MaxConcurrency,
			ProcessEpoch:   st.ProcessEpoch,
		}
	}
	pid := strings.TrimSpace(req.ProcessID)
	if pid == "" || req.MaxConcurrency <= 0 {
		resp := InitResp{Outcome: InitRejected}
		if st != nil {
			resp.ProcessID = st.ProcessID
			resp.MaxConcurrency = st.MaxConcurrency
			resp.ProcessEpoch = st.ProcessEpoch
		}
		return InitRejected, resp
	}
	tx := st.tx
	*st = NewState(pid, req.MaxConcurrency, req.LedgerLimit)
	st.ProcessEpoch = 1
	if tx != nil {
		stateAttachTx(st, tx)
	}
	return InitApplied, InitResp{
		Outcome:        InitApplied,
		ProcessID:      st.ProcessID,
		MaxConcurrency: st.MaxConcurrency,
		ProcessEpoch:   st.ProcessEpoch,
	}
}

// BeginReserve admits a task into a RESERVING active entry when capacity and
// executor support allow and the attempt is not already known.
func BeginReserve(st *State, req BeginReserveReq) (ReserveOutcome, BeginReserveResp) {
	if strings.TrimSpace(req.TaskID) == "" {
		return ReserveInvalidInput, BeginReserveResp{Outcome: ReserveInvalidInput, ProcessID: st.ProcessID}
	}
	if req.ProcessID == "" || st.ProcessID == "" || req.ProcessID != st.ProcessID {
		return ReserveStaleProcess, BeginReserveResp{Outcome: ReserveStaleProcess, ProcessID: st.ProcessID}
	}
	if st.Draining {
		return ReserveDraining, BeginReserveResp{Outcome: ReserveDraining, ProcessID: st.ProcessID}
	}
	attempt := AttemptIdentity{TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt}
	key := ActiveKey(req.LeaseID, attempt)
	if st.Completed.Matches(st.ProcessID, req.LeaseID, attempt) || st.ExecCount[key] > 0 || hasActiveDuplicate(st.Active, req) {
		return ReserveDuplicate, BeginReserveResp{
			Outcome:   ReserveDuplicate,
			Key:       key,
			ProcessID: st.ProcessID,
			Duplicate: true,
		}
	}
	if len(st.Active) >= st.MaxConcurrency {
		return ReserveCapacityFull, BeginReserveResp{Outcome: ReserveCapacityFull, ProcessID: st.ProcessID}
	}
	if !req.ExecutorSupported {
		return ReserveUnsupportedExecutor, BeginReserveResp{Outcome: ReserveUnsupportedExecutor, ProcessID: st.ProcessID}
	}
	stateSetActive(st, key, ActiveEntry{
		Key:        key,
		ProcessID:  st.ProcessID,
		LeaseID:    req.LeaseID,
		TaskID:     req.TaskID,
		Generation: req.Generation,
		Attempt:    req.Attempt,
		Phase:      PhaseReserving,
	})
	return ReserveAccepted, BeginReserveResp{Outcome: ReserveAccepted, Key: key, ProcessID: st.ProcessID}
}

// BeginShutdown flips the worker into the draining state so no further
// reservations are admitted. It is rejected for an uninitialized state or a
// worker that is already draining.
func BeginShutdown(st *State, _ BeginShutdownReq) (ShutdownOutcome, BeginShutdownResp) {
	if st == nil || st.ProcessID == "" || st.Draining {
		return ShutdownRejected, BeginShutdownResp{Outcome: ShutdownRejected}
	}
	stateSetDraining(st, true)
	return ShutdownApplied, BeginShutdownResp{Outcome: ShutdownApplied}
}

func hasActiveDuplicate(active map[string]ActiveEntry, req BeginReserveReq) bool {
	for _, entry := range active {
		if req.LeaseID != "" && entry.LeaseID == req.LeaseID {
			return true
		}
		if entry.TaskID == req.TaskID && entry.Generation == req.Generation && entry.Attempt == req.Attempt {
			return true
		}
	}
	return false
}

// CommitLaunch promotes a RESERVING entry to RUNNING, honoring pause/abort
// state collected while the launch was in flight.
func CommitLaunch(st *State, req CommitLaunchReq) (CommitOutcome, CommitLaunchResp) {
	if st == nil {
		return CommitMissing, CommitLaunchResp{Outcome: CommitMissing, Key: req.Key}
	}
	if req.ProcessID == "" || st.ProcessID == "" || req.ProcessID != st.ProcessID {
		return CommitFenced, CommitLaunchResp{Outcome: CommitFenced, Key: req.Key, ProcessID: st.ProcessID}
	}
	entry, ok := st.Active[req.Key]
	if !ok || entry.ProcessID != st.ProcessID {
		return CommitFenced, CommitLaunchResp{Outcome: CommitFenced, Key: req.Key, ProcessID: st.ProcessID}
	}
	if entry.Phase != PhaseReserving {
		return CommitMissing, CommitLaunchResp{Outcome: CommitMissing, Key: req.Key, ProcessID: st.ProcessID}
	}
	if entry.Aborted {
		stateDeleteActive(st, req.Key)
		recordCompleted(&st.Completed, st.ProcessID, entry.LeaseID, AttemptIdentity{
			TaskID:     entry.TaskID,
			Generation: entry.Generation,
			Attempt:    entry.Attempt,
		})
		if entry.PauseEpoch > 0 {
			recordPauseHandoff(&st.PauseHandoffs, pauseKeyForEntry(entry), PauseHandoffResult{
				Accepted:   false,
				HTTPStatus: HTTPStatusConflict,
				Reason:     "pause checkpoint handoff was interrupted by abort",
			})
		}
		return CommitAborted, CommitLaunchResp{Outcome: CommitAborted, Key: req.Key, ProcessID: st.ProcessID}
	}
	entry.Phase = PhaseRunning
	stateSetActive(st, req.Key, entry)
	stateIncExecCount(st, req.Key)
	removePauseHandoff(&st.PauseHandoffs, pauseKeyForEntry(entry))
	return CommitAccepted, CommitLaunchResp{
		Outcome:       CommitAccepted,
		Key:           req.Key,
		ProcessID:     st.ProcessID,
		AlreadyPaused: entry.Paused,
		PauseEpoch:    entry.PauseEpoch,
	}
}

// RollbackReserve releases a RESERVING entry without recording completion.
func RollbackReserve(st *State, req RollbackReserveReq) (RollbackOutcome, RollbackReserveResp) {
	if st == nil || st.ProcessID == "" || req.ProcessID == "" || req.ProcessID != st.ProcessID {
		return RollbackIgnored, RollbackReserveResp{Outcome: RollbackIgnored}
	}
	entry, ok := st.Active[req.Key]
	if !ok || entry.ProcessID != st.ProcessID || entry.Phase != PhaseReserving {
		return RollbackIgnored, RollbackReserveResp{Outcome: RollbackIgnored}
	}
	stateDeleteActive(st, req.Key)
	return RollbackReleased, RollbackReserveResp{Outcome: RollbackReleased, Released: true}
}

// SelfFenceRotate rotates to a new process identity, clears all active
// entries, and resets both ledgers so old-process state can never leak.
// NewProcessID is canonicalized by trimming surrounding whitespace.
func SelfFenceRotate(st *State, req SelfFenceRotateReq) (RotateOutcome, SelfFenceRotateResp) {
	newID := strings.TrimSpace(req.NewProcessID)
	oldID := st.ProcessID
	if newID == "" || newID == oldID {
		return RotateRejected, SelfFenceRotateResp{
			Outcome:      RotateRejected,
			OldProcessID: oldID,
			NewProcessID: oldID,
			ProcessEpoch: st.ProcessEpoch,
		}
	}
	fencedKeys := slices.Sorted(maps.Keys(st.Active))
	st.Active = make(map[string]ActiveEntry)
	resetCompleted(&st.Completed)
	st.ExecCount = make(map[string]int)
	resetPauseHandoff(&st.PauseHandoffs)
	st.ProcessID = newID
	st.ProcessEpoch++
	return RotateApplied, SelfFenceRotateResp{
		Outcome:      RotateApplied,
		OldProcessID: oldID,
		NewProcessID: newID,
		ProcessEpoch: st.ProcessEpoch,
		FencedKeys:   fencedKeys,
	}
}
