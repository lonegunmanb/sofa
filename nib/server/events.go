package server

import (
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
	s.publishTaskEvent(owner.Namespace, "task_terminal", map[string]any{
		"task_id":    receipt.TaskID,
		"generation": receipt.Generation,
		"status":     receipt.Status,
		"owner_ref":  owner,
		"terminal":   receipt,
	})
}
