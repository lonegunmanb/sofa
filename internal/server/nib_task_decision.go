package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

// NibTaskDecisionDeliverer is the optional nib/client surface that forwards a
// durable board interjection to the active worker attempt. *nibclient.Client
// implements it.
type NibTaskDecisionDeliverer interface {
	EnqueueTaskDecision(ctx context.Context, taskID string, req worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error)
}

func (s *Server) deliverNibBoardInterjection(
	ctx context.Context,
	taskID string,
	taskResp *task.GetTaskResp,
	entry session.ConversationEntry,
) error {
	deliverer, ok := s.cfg.NibClient.(NibTaskDecisionDeliverer)
	if !ok || deliverer == nil || taskResp == nil || strings.TrimSpace(taskID) == "" {
		return nil
	}
	raw, err := json.Marshal(entry.Text)
	if err != nil {
		return fmt.Errorf("encode board interjection: %w", err)
	}
	req := worker.EnqueueDecisionReq{
		TaskID:     taskID,
		Generation: taskResp.Generation,
		Attempt:    taskResp.Attempt,
		LeaseID:    strings.TrimSpace(taskResp.LeaseID),
		Decision: executor.Decision{
			ID:                  entry.ID,
			Answer:              raw,
			Target:              entry.Target,
			WaitForConfirmation: entry.WaitForConfirmation,
			SourceKind:          string(entry.Source.EffectiveKind()),
			SourceClientName:    entry.Source.ClientName,
			PreserveID:          true,
		},
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := deliverer.EnqueueTaskDecision(callCtx, taskID, req)
	if err != nil {
		return fmt.Errorf("deliver board interjection to worker: %w", err)
	}
	if resp == nil {
		return fmt.Errorf("deliver board interjection: worker returned no response")
	}
	if !resp.Accepted || !resp.Found {
		reason := strings.TrimSpace(resp.Reason)
		if reason == "" {
			reason = "worker did not accept interjection"
		}
		return fmt.Errorf("deliver board interjection: %s", reason)
	}
	return nil
}
