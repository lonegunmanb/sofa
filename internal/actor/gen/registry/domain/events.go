package domain

import (
	"fmt"
	"slices"
	"time"

	regtypes "github.com/lonegunmanb/sofa/internal/actor/registry"
)

// hasIntroducedNewTaint reports whether next carries at least one token that prev
// did not, which is the ONLY thing that may drain an idle worker for its taints.
// A re-set of an identical set, a partial untaint and a full untaint all stay
// silent: the operator already saw the worker leave the schedulable pool.
func hasIntroducedNewTaint(prev, next []string) bool {
	for _, token := range next {
		if !slices.Contains(prev, token) {
			return true
		}
	}
	return false
}

// workerEventIDPrefix maps a lifecycle kind onto the frozen deterministic
// event-id prefix the SEP-3415 ingestor and every subscriber deduplicate on.
func workerEventIDPrefix(kind string) string {
	switch kind {
	case regtypes.WorkerEventTaskStarted:
		return "evt_wtask"
	case regtypes.WorkerEventDrained:
		return "evt_wdrain"
	case regtypes.WorkerEventTaintsCleared:
		return "evt_wtclear"
	case regtypes.WorkerEventLivenessChanged:
		return "evt_wlive"
	default:
		return "evt_" + kind
	}
}

// nextWorkerEvent allocates the next persisted event sequence and stages one
// lifecycle payload for the actor to publish after the commit. It is pure
// bookkeeping, so it can never fail.
func nextWorkerEvent(s *State, kind string, proc regtypes.ProcessRecord, now time.Time) *regtypes.WorkerLifecycleEvent {
	s.NextEventSeq++
	event := regtypes.WorkerLifecycleEvent{
		EventID:        fmt.Sprintf("%s_%s_%d", workerEventIDPrefix(kind), proc.ProcessID, s.NextEventSeq),
		Seq:            s.NextEventSeq,
		Kind:           kind,
		ProcessID:      proc.ProcessID,
		AppID:          proc.AppID,
		Hostname:       proc.Attributes["hostname"],
		Timestamp:      now,
		ActiveSlots:    proc.ActiveSlots,
		MaxConcurrency: effectiveMaxConcurrency(proc),
		Taints:         cloneStrings(proc.Taints),
		Tainted:        len(proc.Taints) > 0,
	}
	if event.Taints == nil {
		// A payload must always serialize Taints as [], never null.
		event.Taints = []string{}
	}
	s.PendingEvents = append(s.PendingEvents, event)
	return &s.PendingEvents[len(s.PendingEvents)-1]
}

// emitTaskStarted records a NEW slot grant. An idempotent replay of the same
// lease never reaches this path, so a task is announced exactly once.
func emitTaskStarted(s *State, lease regtypes.SlotLease, proc regtypes.ProcessRecord, taskKind string, now time.Time) {
	event := nextWorkerEvent(s, regtypes.WorkerEventTaskStarted, proc, now)
	event.LeaseID = lease.LeaseID
	event.LeaseKey = lease.LeaseKey
	event.TaskKind = normalizeTaskKind(taskKind)
	event.RunID = lease.RunID
	event.NodeAddr = lease.NodeAddr
}

// emitDrained records a positive drain transition of a live worker. It is the
// single funnel that suppresses every non-transition, so no caller can publish a
// spurious drained event.
func emitDrained(s *State, proc regtypes.ProcessRecord, reason string, now time.Time) {
	if proc.Status == regtypes.StatusDead {
		return
	}
	event := nextWorkerEvent(s, regtypes.WorkerEventDrained, proc, now)
	event.Reason = reason
}

// emitTaintsCleared records a live worker going from a non-empty taint set to an
// empty one.
func emitTaintsCleared(s *State, prevTaints []string, proc regtypes.ProcessRecord, now time.Time) {
	if proc.Status == regtypes.StatusDead || len(prevTaints) == 0 || len(proc.Taints) != 0 {
		return
	}
	event := nextWorkerEvent(s, regtypes.WorkerEventTaintsCleared, proc, now)
	event.PreviousTaints = cloneStrings(prevTaints)
}

// emitLivenessChanged records one authoritative status transition.
func emitLivenessChanged(s *State, prevStatus regtypes.ProcessStatus, proc regtypes.ProcessRecord, purged int, now time.Time) {
	if prevStatus == proc.Status {
		return
	}
	event := nextWorkerEvent(s, regtypes.WorkerEventLivenessChanged, proc, now)
	event.PrevStatus = string(prevStatus)
	event.Status = string(proc.Status)
	event.PurgedLeases = purged
}

// DrainPendingEvents returns the events staged by the current turn and clears the
// slot, so a failed turn can never publish its payload on a later one.
func DrainPendingEvents(s *State) []regtypes.WorkerLifecycleEvent {
	events := s.PendingEvents
	s.PendingEvents = nil
	return events
}

// normalizeTaskKind maps an empty or unknown kind onto the worker default.
func normalizeTaskKind(kind string) string {
	switch kind {
	case regtypes.TaskKindMerge, regtypes.TaskKindAction, regtypes.TaskKindTrapPoll, regtypes.TaskKindWorker:
		return kind
	default:
		return regtypes.TaskKindWorker
	}
}
