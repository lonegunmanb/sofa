package worker

import (
	"context"
	"errors"
	"net/http"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const defaultPauseHandoffLedgerLimit = 4096

type pauseHandoffKey struct {
	processID  string
	leaseID    string
	taskID     string
	generation uint64
	attempt    uint64
}

type pauseHandoffResult struct {
	accepted bool
	status   int
	reason   string
}

func (r pauseHandoffResult) response(processID string) ControlTaskResp {
	resp := ControlTaskResp{
		Accepted:  r.accepted,
		Found:     true,
		ProcessID: processID,
		Reason:    r.reason,
	}
	if !r.accepted && resp.Reason == "" {
		resp.Reason = "pause checkpoint handoff was not confirmed"
	}
	return resp
}

func (r pauseHandoffResult) httpStatus() int {
	if r.accepted {
		return http.StatusOK
	}
	if r.status >= http.StatusBadRequest {
		return r.status
	}
	return http.StatusBadGateway
}

type pauseHandoffLedger struct {
	limit int
	next  int
	keys  []pauseHandoffKey
	byKey map[pauseHandoffKey]pauseHandoffResult
}

func newPauseHandoffLedger(limit int) *pauseHandoffLedger {
	if limit <= 0 {
		limit = defaultPauseHandoffLedgerLimit
	}
	return &pauseHandoffLedger{
		limit: limit,
		byKey: make(map[pauseHandoffKey]pauseHandoffResult),
	}
}

func (l *pauseHandoffLedger) reset() {
	if l == nil {
		return
	}
	l.next = 0
	l.keys = nil
	clear(l.byKey)
}

func (l *pauseHandoffLedger) record(key pauseHandoffKey, result pauseHandoffResult) {
	if l == nil || l.limit <= 0 {
		return
	}
	if _, exists := l.byKey[key]; !exists {
		l.appendKey(key)
	}
	l.byKey[key] = result
}

func (l *pauseHandoffLedger) appendKey(key pauseHandoffKey) {
	if len(l.keys) < l.limit {
		l.keys = append(l.keys, key)
		return
	}
	delete(l.byKey, l.keys[l.next])
	l.keys[l.next] = key
	l.next = (l.next + 1) % l.limit
}

func (l *pauseHandoffLedger) lookup(key pauseHandoffKey) (pauseHandoffResult, bool) {
	if l == nil {
		return pauseHandoffResult{}, false
	}
	if result, ok := l.byKey[key]; ok {
		return result, true
	}
	if key.leaseID == "" && key.attempt == 0 {
		return pauseHandoffResult{}, false
	}
	for candidate, result := range l.byKey {
		if candidate.processID != key.processID || candidate.taskID != key.taskID ||
			candidate.generation != key.generation {
			continue
		}
		if key.leaseID != "" && candidate.leaseID != key.leaseID {
			continue
		}
		if key.attempt != 0 && candidate.attempt != key.attempt {
			continue
		}
		return result, true
	}
	return pauseHandoffResult{}, false
}

func (l *pauseHandoffLedger) remove(key pauseHandoffKey) {
	if l == nil {
		return
	}
	if _, ok := l.byKey[key]; !ok {
		return
	}
	delete(l.byKey, key)
	for index, candidate := range l.keys {
		if candidate != key {
			continue
		}
		l.keys = append(l.keys[:index], l.keys[index+1:]...)
		if len(l.keys) < l.limit {
			l.next = 0
		}
		return
	}
}

func pauseHandoffKeyForAssign(assign executor.AssignedTask, fallbackProcessID string) pauseHandoffKey {
	processID := assign.ProcessID
	if processID == "" {
		processID = fallbackProcessID
	}
	return pauseHandoffKey{
		processID:  processID,
		leaseID:    assign.LeaseID,
		taskID:     assign.TaskID,
		generation: assign.Generation,
		attempt:    assign.Attempt,
	}
}

func pauseHandoffKeyForControl(req ControlTaskReq, fallbackProcessID string) pauseHandoffKey {
	processID := req.ProcessID
	if processID == "" {
		processID = fallbackProcessID
	}
	return pauseHandoffKey{
		processID:  processID,
		leaseID:    req.LeaseID,
		taskID:     req.TaskID,
		generation: req.Generation,
		attempt:    req.Attempt,
	}
}

func pauseHandoffFailure(err error) pauseHandoffResult {
	if err == nil {
		return pauseHandoffResult{
			status: http.StatusBadGateway,
			reason: "pause checkpoint was not accepted by the task actor",
		}
	}
	status := http.StatusBadGateway
	if errors.Is(err, context.DeadlineExceeded) {
		status = http.StatusGatewayTimeout
	}
	return pauseHandoffResult{status: status, reason: err.Error()}
}
