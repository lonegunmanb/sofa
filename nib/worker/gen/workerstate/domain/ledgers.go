package domain

import (
	"maps"
	"slices"
)

// CompletedRecord is one completed-attempt ledger entry.
type CompletedRecord struct {
	ProcessID string          `json:"process_id"`
	LeaseID   string          `json:"lease_id,omitempty"`
	Attempt   AttemptIdentity `json:"attempt"`
}

// CompletedLedger is a bounded ring buffer of completed attempts used to
// reject duplicate dispatch retries.
type CompletedLedger struct {
	Limit     int               `json:"limit"`
	Next      int               `json:"next"`
	Records   []CompletedRecord `json:"records,omitempty"`
	byLease   map[string]int
	byAttempt map[AttemptIdentity]int
}

func newCompletedLedger(limit int) CompletedLedger {
	return CompletedLedger{
		Limit:     limit,
		byLease:   make(map[string]int),
		byAttempt: make(map[AttemptIdentity]int),
	}
}

// Matches reports whether the completion ledger already contains the
// identified attempt for processID. The zero value safely returns false.
func (l CompletedLedger) Matches(processID, leaseID string, attempt AttemptIdentity) bool {
	if leaseID != "" {
		if idx, ok := l.byLease[leaseID]; ok && validRecordIndex(l.Records, idx) && l.Records[idx].ProcessID == processID {
			return true
		}
	}
	if idx, ok := l.byAttempt[attempt]; ok && validRecordIndex(l.Records, idx) && l.Records[idx].ProcessID == processID {
		return true
	}
	return false
}

func validRecordIndex(records []CompletedRecord, idx int) bool {
	return idx >= 0 && idx < len(records)
}

// RetainedKeys returns the retained completion keys in retention order,
// oldest first. Each key matches the ActiveKey identity used for active slots.
func (l CompletedLedger) RetainedKeys() []string {
	if len(l.Records) == 0 {
		return nil
	}
	out := make([]string, 0, len(l.Records))
	if l.Limit > 0 && len(l.Records) >= l.Limit {
		start := l.Next
		if start < 0 || start >= len(l.Records) {
			start = 0
		}
		for i := 0; i < len(l.Records); i++ {
			rec := l.Records[(start+i)%len(l.Records)]
			out = append(out, ActiveKey(rec.LeaseID, rec.Attempt))
		}
		return out
	}
	for _, rec := range l.Records {
		out = append(out, ActiveKey(rec.LeaseID, rec.Attempt))
	}
	return out
}

// Clone returns a deep copy of the ledger.
func (l CompletedLedger) Clone() CompletedLedger {
	out := l
	out.Records = slices.Clone(l.Records)
	if l.byLease != nil {
		out.byLease = maps.Clone(l.byLease)
	}
	if l.byAttempt != nil {
		out.byAttempt = maps.Clone(l.byAttempt)
	}
	return out
}

func recordCompleted(l *CompletedLedger, processID, leaseID string, attempt AttemptIdentity) {
	if l.Limit <= 0 {
		l.Limit = DefaultLedgerLimit
	}
	if l.byLease == nil {
		l.byLease = make(map[string]int)
	}
	if l.byAttempt == nil {
		l.byAttempt = make(map[AttemptIdentity]int)
	}
	if l.Matches(processID, leaseID, attempt) {
		return
	}
	rec := CompletedRecord{ProcessID: processID, LeaseID: leaseID, Attempt: attempt}
	slot := len(l.Records)
	if slot >= l.Limit {
		if l.Next < 0 || l.Next >= l.Limit {
			l.Next = 0
		}
		slot = l.Next
		old := l.Records[slot]
		if old.LeaseID != "" && l.byLease[old.LeaseID] == slot {
			delete(l.byLease, old.LeaseID)
		}
		if l.byAttempt[old.Attempt] == slot {
			delete(l.byAttempt, old.Attempt)
		}
		l.Records[slot] = rec
		l.Next = (slot + 1) % l.Limit
	} else {
		l.Records = append(l.Records, rec)
	}
	if leaseID != "" {
		l.byLease[leaseID] = slot
	}
	l.byAttempt[attempt] = slot
}

func resetCompleted(l *CompletedLedger) {
	l.Records = nil
	l.Next = 0
	clear(l.byLease)
	clear(l.byAttempt)
}

// PauseHandoffKey identifies one paused attempt's handoff record.
type PauseHandoffKey struct {
	ProcessID  string `json:"process_id"`
	LeaseID    string `json:"lease_id,omitempty"`
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
	Attempt    uint64 `json:"attempt"`
}

// PauseHandoffResult is the retained result of a pause checkpoint handoff.
type PauseHandoffResult struct {
	Accepted   bool   `json:"accepted"`
	HTTPStatus int    `json:"http_status"`
	Reason     string `json:"reason,omitempty"`
}

// NormalizedStatus returns the effective HTTP status for the handoff result.
func (r PauseHandoffResult) NormalizedStatus() int {
	if r.Accepted {
		return HTTPStatusOK
	}
	if r.HTTPStatus >= 400 {
		return r.HTTPStatus
	}
	return HTTPStatusBadGateway
}

// NormalizedReason returns the effective non-empty failure reason.
func (r PauseHandoffResult) NormalizedReason() string {
	if !r.Accepted && r.Reason == "" {
		return "pause checkpoint handoff was not confirmed"
	}
	return r.Reason
}

// PauseHandoffEntry pairs a handoff key with its retained result.
type PauseHandoffEntry struct {
	Key    PauseHandoffKey    `json:"key"`
	Result PauseHandoffResult `json:"result"`
}

// PauseHandoffLedger stores retained pause handoff results in strict FIFO
// order with a bounded capacity.
type PauseHandoffLedger struct {
	Limit   int                 `json:"limit"`
	Entries []PauseHandoffEntry `json:"entries,omitempty"`
	byKey   map[PauseHandoffKey]int
}

func newPauseHandoffLedger(limit int) PauseHandoffLedger {
	return PauseHandoffLedger{
		Limit: limit,
		byKey: make(map[PauseHandoffKey]int),
	}
}

// Lookup resolves a retained handoff result. An exact key match wins;
// otherwise a fuzzy match on process/task/generation plus any non-empty
// lease ID or non-zero attempt is searched newest-first for determinism.
func (l PauseHandoffLedger) Lookup(key PauseHandoffKey) (PauseHandoffResult, bool) {
	if idx, ok := l.byKey[key]; ok && idx >= 0 && idx < len(l.Entries) && l.Entries[idx].Key == key {
		return l.Entries[idx].Result, true
	}
	if key.LeaseID == "" && key.Attempt == 0 {
		return PauseHandoffResult{}, false
	}
	for i := len(l.Entries) - 1; i >= 0; i-- {
		entry := l.Entries[i]
		if entry.Key.ProcessID != key.ProcessID || entry.Key.TaskID != key.TaskID || entry.Key.Generation != key.Generation {
			continue
		}
		if key.LeaseID != "" && entry.Key.LeaseID != key.LeaseID {
			continue
		}
		if key.Attempt != 0 && entry.Key.Attempt != key.Attempt {
			continue
		}
		return entry.Result, true
	}
	return PauseHandoffResult{}, false
}

// Clone returns a deep copy of the ledger.
func (l PauseHandoffLedger) Clone() PauseHandoffLedger {
	out := l
	out.Entries = slices.Clone(l.Entries)
	if l.byKey != nil {
		out.byKey = maps.Clone(l.byKey)
	}
	return out
}

func recordPauseHandoff(l *PauseHandoffLedger, key PauseHandoffKey, res PauseHandoffResult) {
	if l.Limit <= 0 {
		l.Limit = DefaultLedgerLimit
	}
	if l.byKey == nil {
		l.byKey = make(map[PauseHandoffKey]int)
	}
	if idx, ok := l.byKey[key]; ok && idx >= 0 && idx < len(l.Entries) && l.Entries[idx].Key == key {
		l.Entries[idx].Result = res
		return
	}
	for len(l.Entries) >= l.Limit {
		last := len(l.Entries) - 1
		copy(l.Entries, l.Entries[1:])
		l.Entries[last] = PauseHandoffEntry{}
		l.Entries = l.Entries[:last]
		rebuildPauseIndex(l)
	}
	l.Entries = append(l.Entries, PauseHandoffEntry{Key: key, Result: res})
	l.byKey[key] = len(l.Entries) - 1
}

func removePauseHandoff(l *PauseHandoffLedger, key PauseHandoffKey) {
	idx, ok := l.byKey[key]
	if !ok || idx < 0 || idx >= len(l.Entries) || l.Entries[idx].Key != key {
		return
	}
	copy(l.Entries[idx:], l.Entries[idx+1:])
	l.Entries[len(l.Entries)-1] = PauseHandoffEntry{}
	l.Entries = l.Entries[:len(l.Entries)-1]
	rebuildPauseIndex(l)
}

func resetPauseHandoff(l *PauseHandoffLedger) {
	l.Entries = nil
	clear(l.byKey)
}

func rebuildPauseIndex(l *PauseHandoffLedger) {
	if l.byKey == nil {
		l.byKey = make(map[PauseHandoffKey]int)
	} else {
		clear(l.byKey)
	}
	for i, entry := range l.Entries {
		l.byKey[entry.Key] = i
	}
}

func pauseKeyForEntry(entry ActiveEntry) PauseHandoffKey {
	return PauseHandoffKey{
		ProcessID:  entry.ProcessID,
		LeaseID:    entry.LeaseID,
		TaskID:     entry.TaskID,
		Generation: entry.Generation,
		Attempt:    entry.Attempt,
	}
}

func pauseKeyForControl(req ControlReq, fallbackProcessID string) PauseHandoffKey {
	processID := req.ProcessID
	if processID == "" {
		processID = fallbackProcessID
	}
	return PauseHandoffKey{
		ProcessID:  processID,
		LeaseID:    req.LeaseID,
		TaskID:     req.TaskID,
		Generation: req.Generation,
		Attempt:    req.Attempt,
	}
}
