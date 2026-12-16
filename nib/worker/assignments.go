package worker

import "github.com/lonegunmanb/sofa/nib/worker/executor"

// defaultAssignmentLedgerLimit bounds the per-process history of completed
// assignment identities retained for start_task deduplication.
const defaultAssignmentLedgerLimit = 4096

type attemptIdentity struct {
	taskID     string
	generation uint64
	attempt    uint64
}

func attemptIdentityForStart(req StartTaskReq) attemptIdentity {
	return attemptIdentity{taskID: req.TaskID, generation: req.Generation, attempt: req.Attempt}
}

func attemptIdentityForAssign(assign executor.AssignedTask) attemptIdentity {
	return attemptIdentity{taskID: assign.TaskID, generation: assign.Generation, attempt: assign.Attempt}
}

type assignmentRecord struct {
	processID string
	leaseID   string
	attempt   attemptIdentity
}

// assignmentLedger retains a bounded, process-fence-scoped history of completed
// assignment identities so retried start_task requests return the duplicate
// result instead of invoking an executor again. Callers hold TaskWorker.mu.
type assignmentLedger struct {
	limit     int
	next      int
	records   []*assignmentRecord
	byLease   map[string]*assignmentRecord
	byAttempt map[attemptIdentity]*assignmentRecord
}

func newAssignmentLedger(limit int) *assignmentLedger {
	if limit <= 0 {
		limit = defaultAssignmentLedgerLimit
	}
	return &assignmentLedger{
		limit:     limit,
		byLease:   make(map[string]*assignmentRecord),
		byAttempt: make(map[attemptIdentity]*assignmentRecord),
	}
}

func (l *assignmentLedger) reset() {
	if l == nil {
		return
	}
	l.next = 0
	l.records = nil
	clear(l.byLease)
	clear(l.byAttempt)
}

func (l *assignmentLedger) matches(processID, leaseID string, attempt attemptIdentity) bool {
	if l == nil {
		return false
	}
	if leaseID != "" {
		if rec, ok := l.byLease[leaseID]; ok && rec.processID == processID {
			return true
		}
	}
	if rec, ok := l.byAttempt[attempt]; ok && rec.processID == processID {
		return true
	}
	return false
}

func (l *assignmentLedger) record(processID string, assign executor.AssignedTask) {
	if l == nil || l.limit <= 0 {
		return
	}
	attempt := attemptIdentityForAssign(assign)
	if l.matches(processID, assign.LeaseID, attempt) {
		return
	}
	l.insert(&assignmentRecord{processID: processID, leaseID: assign.LeaseID, attempt: attempt})
}

func (l *assignmentLedger) insert(rec *assignmentRecord) {
	if len(l.records) < l.limit {
		l.records = append(l.records, rec)
	} else {
		l.remove(l.records[l.next])
		l.records[l.next] = rec
		l.next = (l.next + 1) % l.limit
	}
	if rec.leaseID != "" {
		l.byLease[rec.leaseID] = rec
	}
	l.byAttempt[rec.attempt] = rec
}

func (l *assignmentLedger) remove(rec *assignmentRecord) {
	if rec == nil {
		return
	}
	if rec.leaseID != "" && l.byLease[rec.leaseID] == rec {
		delete(l.byLease, rec.leaseID)
	}
	if l.byAttempt[rec.attempt] == rec {
		delete(l.byAttempt, rec.attempt)
	}
}
