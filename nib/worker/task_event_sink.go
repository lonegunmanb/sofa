package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type taskEventFanout struct {
	sinks []executor.EventSink
}

func (f *taskEventFanout) Emit(ctx context.Context, event executor.Event) error {
	var firstErr error
	for _, sink := range f.sinks {
		if sink == nil {
			continue
		}
		if err := sink.Emit(ctx, event); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func newTaskRuntimeEventSink(w *TaskWorker, act *activeTask, archive executor.EventSink) executor.EventSink {
	var sinks []executor.EventSink
	if archive != nil {
		sinks = append(sinks, archive)
	}
	if w.opts.EventSink != nil {
		sinks = append(sinks, w.opts.EventSink)
	}
	if w.opts.TaskEventSink != nil {
		sinks = append(sinks, &taskEventForwarder{worker: w, act: act, sink: w.opts.TaskEventSink})
	}
	switch len(sinks) {
	case 0:
		return nil
	case 1:
		return sinks[0]
	default:
		return &taskEventFanout{sinks: sinks}
	}
}

type taskEventForwarder struct {
	worker *TaskWorker
	act    *activeTask
	sink   TaskEventSink
}

func (f *taskEventForwarder) Emit(ctx context.Context, event executor.Event) error {
	ev := taskEventForAssignment(f.worker, f.act, event.Type, event.Payload, event.CreatedAt)
	ev.EventID = taskEventIDForPayload(ev, event.Payload)
	if err := f.sink.EmitTaskEvent(ctx, ev); err != nil {
		slog.Debug("nib worker: emit task event",
			"task_id", ev.TaskID,
			"generation", ev.Generation,
			"attempt", ev.Attempt,
			"type", ev.Type,
			"error", err,
		)
	}
	return nil
}

func (w *TaskWorker) emitTaskStarted(act *activeTask) {
	if w == nil || act == nil || w.opts.TaskEventSink == nil {
		return
	}
	ev := taskEventForAssignment(w, act, task.TaskEventTaskStarted, json.RawMessage(`{"status":"RUNNING"}`), w.opts.Clock())
	ev.EventID = fmt.Sprintf("%s:g%d:a%d:started", ev.TaskID, ev.Generation, ev.Attempt)
	ctx, cancel := context.WithTimeout(act.ctx, protocol.DefaultStepRPCTimeout)
	defer cancel()
	if err := w.opts.TaskEventSink.EmitTaskEvent(ctx, ev); err != nil {
		slog.Warn("nib worker: emit task_started event",
			"task_id", ev.TaskID,
			"generation", ev.Generation,
			"attempt", ev.Attempt,
			"error", err,
		)
	}
}

func taskEventForAssignment(
	w *TaskWorker,
	act *activeTask,
	eventType string,
	payload json.RawMessage,
	createdAt time.Time,
) task.TaskEvent {
	assign := act.assign
	runID, nodeAddr, epoch := assignmentRouting(assign)
	if strings.TrimSpace(eventType) == "" {
		eventType = "executor.event"
	}
	if createdAt.IsZero() {
		createdAt = w.opts.Clock()
	}
	return task.TaskEvent{
		Namespace:     strings.TrimSpace(assign.Spec.Owner.Namespace),
		AuthNamespace: assign.Spec.Owner.Namespace,
		TaskID:        assign.TaskID,
		Generation:    assign.Generation,
		Attempt:       assign.Attempt,
		LeaseID:       assign.LeaseID,
		ProcessID:     w.ProcessID(),
		AppID:         w.appID,
		RunID:         runID,
		NodeAddr:      nodeAddr,
		Epoch:         epoch,
		Type:          eventType,
		Payload:       append(json.RawMessage(nil), payload...),
		CreatedAt:     createdAt.UTC(),
	}
}

func assignmentRouting(assign executor.AssignedTask) (string, string, uint64) {
	var meta struct {
		RunID    string `json:"run_id"`
		NodeAddr string `json:"node_addr"`
		Epoch    uint64 `json:"epoch"`
	}
	_ = json.Unmarshal(assign.Spec.Payload, &meta)
	runID := strings.TrimSpace(meta.RunID)
	nodeAddr := strings.TrimSpace(meta.NodeAddr)
	if runID == "" {
		runID = strings.TrimSpace(assign.Spec.Owner.ID)
	}
	if nodeAddr == "" {
		nodeAddr = strings.TrimSpace(assign.Spec.Owner.SubID)
	}
	return runID, nodeAddr, meta.Epoch
}

func taskEventIDForPayload(ev task.TaskEvent, payload json.RawMessage) string {
	var decoded struct {
		EventID string `json:"event_id"`
	}
	if len(payload) > 0 && json.Unmarshal(payload, &decoded) == nil {
		if id := strings.TrimSpace(decoded.EventID); id != "" {
			return fmt.Sprintf("%s:g%d:a%d:%s:%s", ev.TaskID, ev.Generation, ev.Attempt, ev.Type, id)
		}
	}
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%s\x00%d\x00%d\x00%s\x00%s\x00", ev.TaskID, ev.Generation, ev.Attempt, ev.Type, ev.CreatedAt.UTC().Format(time.RFC3339Nano))
	_, _ = hash.Write(payload)
	return fmt.Sprintf("%s:g%d:a%d:%s:%x", ev.TaskID, ev.Generation, ev.Attempt, ev.Type, hash.Sum(nil)[:12])
}
