package task

import (
	"context"
	"errors"
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/actorrt"
)

// ReportTaskEvent appends one fenced batch of executor log events to the
// bounded task ledger. The write is idempotent by event_id and only accepts
// the exact active attempt fence.
func (a *TaskActor) ReportTaskEvent(ctx context.Context, req *tasktypes.ReportTaskEventReq) (*tasktypes.ReportTaskEventResp, error) {
	if req == nil {
		return nil, errors.New("TaskActor: ReportTaskEvent request is nil")
	}
	a.turnMu.Lock()
	sm := a.GetStateManager()
	env0, err := a.loadEnvelope(ctx)
	if err != nil {
		a.turnMu.Unlock()
		return nil, err
	}
	nextDom, cloneErr := actorrt.CloneDomain(env0.Domain)
	if cloneErr != nil {
		a.turnMu.Unlock()
		return nil, cloneErr
	}
	resp := taskdomain.ReportTaskEvents(&nextDom, req, a.depsClock())
	if !resp.Accepted || resp.Reported == 0 {
		a.turnMu.Unlock()
		return resp, nil
	}
	if err := a.saveEnvelope(ctx, sm, env0.Control, nextDom, env0.Outbox, env0.NextOutboxSeq); err != nil {
		a.turnMu.Unlock()
		return nil, err
	}
	rec := nextDom.Task
	a.turnMu.Unlock()
	flushErr := a.flushOutbox(ctx, sm)
	if deps := a.deps(); deps != nil {
		deps.notifyTaskLogEvents(rec, resp.Appended)
	}
	if flushErr != nil {
		return nil, flushErr
	}
	return resp, nil
}

// GetTaskEvents serves the bounded task-event ledger for one generation.
func (a *TaskActor) GetTaskEvents(ctx context.Context, req *tasktypes.GetTaskEventsReq) (*tasktypes.GetTaskEventsResp, error) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	env, err := a.loadEnvelope(ctx)
	if err != nil {
		return nil, err
	}
	return taskdomain.QueryTaskEvents(&env.Domain, req), nil
}

func (a *TaskActor) depsClock() time.Time {
	if deps := a.deps(); deps != nil && deps.clock != nil {
		return deps.clock()
	}
	return time.Now().UTC()
}
