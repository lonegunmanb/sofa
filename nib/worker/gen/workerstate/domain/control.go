package domain

import (
	"maps"
	"slices"
	"strings"
)

func matchControlActive(st *State, req ControlReq) (ActiveEntry, bool) {
	for _, key := range slices.Sorted(maps.Keys(st.Active)) {
		entry, ok := st.Active[key]
		if !ok {
			continue
		}
		if entry.TaskID != req.TaskID || entry.Generation != req.Generation {
			continue
		}
		if req.LeaseID != "" && entry.LeaseID != req.LeaseID {
			continue
		}
		if req.Attempt != 0 && entry.Attempt != req.Attempt {
			continue
		}
		return entry, true
	}
	return ActiveEntry{}, false
}

func staleProcess(st *State, reqProcessID string) bool {
	return st.ProcessID == "" || (reqProcessID != "" && reqProcessID != st.ProcessID)
}

// CheckPing reports whether the process identity is current and how many
// active entries are currently held.
func CheckPing(st *State, req CheckPingReq) (ControlOutcome, CheckPingResp) {
	if st == nil || staleProcess(st, req.ProcessID) {
		pid := ""
		if st != nil {
			pid = st.ProcessID
		}
		return ControlStaleProcess, CheckPingResp{Outcome: ControlStaleProcess, ProcessID: pid}
	}
	return ControlMatched, CheckPingResp{
		Outcome:     ControlMatched,
		ProcessID:   st.ProcessID,
		ActiveCount: len(st.Active),
	}
}

// RequestAbort marks a matching active entry as aborted. Abort is accepted
// during both RESERVING and RUNNING phases so launch can settle cleanly.
func RequestAbort(st *State, req ControlReq) (ControlOutcome, ControlResp) {
	if st == nil || staleProcess(st, req.ProcessID) {
		pid := ""
		if st != nil {
			pid = st.ProcessID
		}
		return ControlStaleProcess, ControlResp{Outcome: ControlStaleProcess, ProcessID: pid}
	}
	entry, ok := matchControlActive(st, req)
	if !ok {
		return ControlNotFound, ControlResp{Outcome: ControlNotFound, ProcessID: st.ProcessID}
	}
	entry.Aborted = true
	stateSetActive(st, entry.Key, entry)
	return ControlMatched, ControlResp{
		Outcome:    ControlMatched,
		ProcessID:  st.ProcessID,
		MatchedKey: entry.Key,
		Phase:      entry.Phase,
		PauseEpoch: entry.PauseEpoch,
	}
}

// RequestPause marks a matching active entry paused (incrementing PauseEpoch
// once), or returns a retained handoff result for an already-settled attempt.
func RequestPause(st *State, req ControlReq) (ControlOutcome, ControlResp) {
	if st == nil || staleProcess(st, req.ProcessID) {
		pid := ""
		if st != nil {
			pid = st.ProcessID
		}
		return ControlStaleProcess, ControlResp{Outcome: ControlStaleProcess, ProcessID: pid}
	}
	if entry, ok := matchControlActive(st, req); ok {
		if !entry.Paused {
			entry.Paused = true
			entry.PauseEpoch++
			entry.PauseAccepted = false
			entry.PauseErrReason = ""
			entry.PauseErrTimedOut = false
		}
		stateSetActive(st, entry.Key, entry)
		return ControlMatched, ControlResp{
			Outcome:    ControlMatched,
			ProcessID:  st.ProcessID,
			MatchedKey: entry.Key,
			Phase:      entry.Phase,
			PauseEpoch: entry.PauseEpoch,
		}
	}
	if res, ok := st.PauseHandoffs.Lookup(pauseKeyForControl(req, st.ProcessID)); ok {
		retained := res
		return ControlRetained, ControlResp{
			Outcome:   ControlRetained,
			ProcessID: st.ProcessID,
			Retained:  &retained,
		}
	}
	return ControlNotFound, ControlResp{Outcome: ControlNotFound, ProcessID: st.ProcessID}
}

// RecordPauseCheckpoint records the pause checkpoint result for the exact
// current pause epoch. Stale epochs, aborted entries, and late failures after
// a confirmed acceptance are ignored.
func RecordPauseCheckpoint(st *State, req RecordPauseCheckpointReq) (CheckpointOutcome, RecordPauseCheckpointResp) {
	if st == nil || st.ProcessID == "" || req.ProcessID != st.ProcessID || req.PauseEpoch == 0 {
		return CheckpointIgnored, RecordPauseCheckpointResp{Outcome: CheckpointIgnored}
	}
	entry, ok := st.Active[req.Key]
	if !ok || entry.ProcessID != st.ProcessID || entry.PauseEpoch != req.PauseEpoch || !entry.Paused || entry.Aborted {
		return CheckpointIgnored, RecordPauseCheckpointResp{Outcome: CheckpointIgnored}
	}
	if !req.Accepted && entry.PauseAccepted {
		return CheckpointIgnored, RecordPauseCheckpointResp{Outcome: CheckpointIgnored}
	}
	if req.Accepted {
		entry.PauseAccepted = true
		entry.PauseErrReason = ""
		entry.PauseErrTimedOut = false
	} else {
		entry.PauseErrReason = req.ErrReason
		entry.PauseErrTimedOut = req.TimedOut
	}
	stateSetActive(st, req.Key, entry)
	return CheckpointRecorded, RecordPauseCheckpointResp{Outcome: CheckpointRecorded, Recorded: true}
}

// CheckDecisionTarget locates the unique RUNNING active entry for a decision.
func CheckDecisionTarget(st *State, req DecisionTargetReq) (ControlOutcome, DecisionTargetResp) {
	if strings.TrimSpace(req.TaskID) == "" {
		pid := ""
		if st != nil {
			pid = st.ProcessID
		}
		return ControlNotFound, DecisionTargetResp{Outcome: ControlNotFound, ProcessID: pid}
	}
	if st == nil || staleProcess(st, req.ProcessID) {
		pid := ""
		if st != nil {
			pid = st.ProcessID
		}
		return ControlStaleProcess, DecisionTargetResp{Outcome: ControlStaleProcess, ProcessID: pid}
	}
	matchedKey := ""
	matches := 0
	for _, key := range slices.Sorted(maps.Keys(st.Active)) {
		entry := st.Active[key]
		if entry.Phase != PhaseRunning || entry.TaskID != req.TaskID {
			continue
		}
		if req.Generation != 0 && entry.Generation != req.Generation {
			continue
		}
		if req.Attempt != 0 && entry.Attempt != req.Attempt {
			continue
		}
		if req.LeaseID != "" && entry.LeaseID != req.LeaseID {
			continue
		}
		matchedKey = key
		matches++
	}
	if matches == 0 {
		return ControlNotFound, DecisionTargetResp{Outcome: ControlNotFound, ProcessID: st.ProcessID}
	}
	if matches > 1 {
		return ControlAmbiguous, DecisionTargetResp{Outcome: ControlAmbiguous, ProcessID: st.ProcessID}
	}
	return ControlMatched, DecisionTargetResp{Outcome: ControlMatched, ProcessID: st.ProcessID, MatchedKey: matchedKey}
}

// SettleActive removes the active entry for the current process and records
// its completion and pause-handoff result according to the blueprint rules.
func SettleActive(st *State, req SettleActiveReq) (SettleOutcome, SettleActiveResp) {
	if st == nil || st.ProcessID == "" || req.ProcessID != st.ProcessID {
		return SettleFenced, SettleActiveResp{Outcome: SettleFenced}
	}
	entry, ok := st.Active[req.Key]
	if !ok || entry.ProcessID != st.ProcessID {
		return SettleNotFound, SettleActiveResp{Outcome: SettleNotFound}
	}
	stateDeleteActive(st, req.Key)
	if req.MarkFenced {
		stateDeleteExecCount(st, req.Key)
		return SettleFenced, SettleActiveResp{Outcome: SettleFenced, Removed: true}
	}
	suppress := req.SuppressCompletion
	var handoff *PauseHandoffResult
	if entry.PauseEpoch > 0 {
		res, handoffSuppress := buildSettleHandoff(entry)
		res.HTTPStatus = res.NormalizedStatus()
		res.Reason = res.NormalizedReason()
		if handoffSuppress {
			suppress = true
		}
		recordPauseHandoff(&st.PauseHandoffs, pauseKeyForEntry(entry), res)
		handoffCopy := res
		handoff = &handoffCopy
	}
	if suppress {
		stateDeleteExecCount(st, req.Key)
		return SettleSuppressed, SettleActiveResp{Outcome: SettleSuppressed, Removed: true, Handoff: handoff}
	}
	recordCompleted(&st.Completed, st.ProcessID, entry.LeaseID, AttemptIdentity{
		TaskID:     entry.TaskID,
		Generation: entry.Generation,
		Attempt:    entry.Attempt,
	})
	return SettleCompleted, SettleActiveResp{Outcome: SettleCompleted, Removed: true, Handoff: handoff}
}

func buildSettleHandoff(entry ActiveEntry) (PauseHandoffResult, bool) {
	if entry.Aborted {
		return PauseHandoffResult{
			Accepted:   false,
			HTTPStatus: HTTPStatusConflict,
			Reason:     "pause checkpoint handoff was interrupted by abort",
		}, false
	}
	if entry.PauseAccepted {
		return PauseHandoffResult{Accepted: true, HTTPStatus: HTTPStatusOK}, false
	}
	status := HTTPStatusBadGateway
	if entry.PauseErrTimedOut {
		status = HTTPStatusTimeout
	}
	reason := entry.PauseErrReason
	if reason == "" {
		reason = "pause checkpoint was not accepted by the task actor"
	}
	return PauseHandoffResult{Accepted: false, HTTPStatus: status, Reason: reason}, true
}
