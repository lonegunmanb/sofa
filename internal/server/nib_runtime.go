package server

import (
	"context"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
)

func (s *Server) nibTaskBacked(sum *run.NodeRunSummary) bool {
	return sum != nil && strings.TrimSpace(sum.TaskID) != "" && s.hasNibTaskEventReader()
}

func (s *Server) applyNibNodeRuntime(
	ctx context.Context,
	sum *run.NodeRunSummary,
	boardOnly bool,
	detail *NodeDetailResponse,
) {
	if boardOnly || detail == nil || sum == nil || !s.nibTaskBacked(sum) {
		return
	}
	req := tasktypes.GetTaskEventsReq{
		TaskID:     strings.TrimSpace(sum.TaskID),
		Generation: sum.Generation,
	}
	if detail.CurrentEpoch > 0 {
		req.Epoch = detail.CurrentEpoch
	}
	resp, supported, err := s.nibProxy().getTaskEvents(ctx, req)
	if !supported || err != nil || resp == nil || !resp.Found || len(resp.Events) == 0 {
		return
	}
	events := resp.Events
	if req.Epoch == 0 {
		newest := newestTaskLogEpoch(events)
		if newest > 0 {
			detail.CurrentEpoch = newest
			events = filterTaskLogEpoch(events, newest)
		}
	} else {
		events = filterTaskLogEpoch(events, req.Epoch)
	}
	lines := taskdomain.TaskLogEventLines(events)
	if len(lines) == 0 {
		return
	}
	digest, err := summarizeSessionRuntime(strings.NewReader(strings.Join(lines, "\n") + "\n"))
	if err != nil || digest == nil {
		return
	}
	detail.ActivePhase = SessionPhase(digest.activePhase)
	applySessionRuntime(detail.WorkerSession, "worker", digest)
	applySessionRuntime(detail.QCSession, "qc", digest)
}

func newestTaskLogEpoch(events []tasktypes.TaskLogEvent) uint64 {
	var newest uint64
	for _, event := range events {
		if event.Epoch > newest {
			newest = event.Epoch
		}
	}
	return newest
}

func filterTaskLogEpoch(events []tasktypes.TaskLogEvent, epoch uint64) []tasktypes.TaskLogEvent {
	filtered := make([]tasktypes.TaskLogEvent, 0, len(events))
	for _, event := range events {
		if event.Epoch == epoch {
			filtered = append(filtered, event)
		}
	}
	return filtered
}
