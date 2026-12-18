package server

import (
	"encoding/json"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func (s *Server) withTaskTerminalEvents(prev gentask.TerminalNotifier) gentask.TerminalNotifier {
	return func(receipt task.TerminalReceipt, owner model.OwnerRef) {
		s.publishTaskTerminal(receipt, owner)
		if prev != nil {
			prev(receipt, owner)
		}
	}
}

func (s *Server) publishTaskTerminal(receipt task.TerminalReceipt, owner model.OwnerRef) {
	s.publishTaskEvent("task_terminal", map[string]any{
		"task_id":    receipt.TaskID,
		"generation": receipt.Generation,
		"status":     receipt.Status,
		"owner_ref":  owner,
		"terminal":   receipt,
	})
}

func (s *Server) withTaskEvents(prev gentask.TaskEventNotifier) gentask.TaskEventNotifier {
	return func(notification task.TaskEventNotification) {
		s.publishTaskNotification(notification)
		if prev != nil {
			prev(notification)
		}
	}
}

// TaskEventNotifier returns a notifier that projects committed TaskActor
// status and log events onto this server's hub. It lets an embedded control
// plane host TaskActor on a different Dapr service while keeping the nib
// server's WebSocket surface authoritative.
func (s *Server) TaskEventNotifier() gentask.TaskEventNotifier {
	return s.withTaskEvents(nil)
}

func (s *Server) publishTaskNotification(notification task.TaskEventNotification) {
	if s == nil || s.hub == nil || notification.Type == "" {
		return
	}
	ts := s.now()
	var payload any
	if notification.Type == "task_log" && notification.Event != nil {
		if !notification.Event.Timestamp.IsZero() {
			ts = notification.Event.Timestamp.UTC()
		}
		payload = map[string]any{
			"task_id":    notification.TaskID,
			"generation": notification.Generation,
			"status":     notification.Status,
			"event":      notification.Event,
		}
	} else {
		payload = map[string]any{
			"task_id":    notification.TaskID,
			"generation": notification.Generation,
			"status":     notification.Status,
			"run_id":     notification.RunID,
			"node_addr":  notification.NodeAddr,
			"epoch":      notification.Epoch,
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	s.hub.Publish(WSEvent{
		Topic:     TopicTaskEvents,
		Type:      notification.Type,
		RunID:     notification.RunID,
		NodeAddr:  notification.NodeAddr,
		Epoch:     notification.Epoch,
		Timestamp: ts,
		Payload:   raw,
	})
}
