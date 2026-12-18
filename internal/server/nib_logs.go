package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
)

func nibTaskEventNotFound(err error) bool {
	var apiErr *nibclient.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

func (s *Server) hasNibTaskEventReader() bool {
	_, ok := s.nibProxy().taskEventReader()
	return ok
}

func (s *Server) fetchNibNodeTaskEvents(
	ctx context.Context,
	sum *run.NodeRunSummary,
	epoch uint64,
	tailLines int,
) ([]string, bool, bool, error) {
	if sum == nil || strings.TrimSpace(sum.TaskID) == "" {
		return nil, false, false, nil
	}
	resp, supported, err := s.nibProxy().getTaskEvents(ctx, tasktypes.GetTaskEventsReq{
		TaskID:     strings.TrimSpace(sum.TaskID),
		Generation: sum.Generation,
		Epoch:      epoch,
		TailLines:  tailLines,
	})
	if !supported {
		return nil, false, false, nil
	}
	if err != nil {
		if nibTaskEventNotFound(err) {
			return nil, false, false, nil
		}
		return nil, false, false, err
	}
	if resp == nil || !resp.Found {
		return nil, false, false, nil
	}
	lines := taskdomain.TaskLogEventLines(resp.Events)
	truncated := resp.Truncated || resp.Total > len(resp.Events)
	return lines, truncated, true, nil
}

// tryWriteNibNodeLogs projects retained nib task events into the node-log
// response. It returns false when no nib task projection is available and the
// caller should use the legacy blob archive path.
func (s *Server) tryWriteNibNodeLogs(
	w http.ResponseWriter,
	ctx context.Context,
	sum *run.NodeRunSummary,
	nodeAddr string,
	epoch uint64,
	tailLines int,
) bool {
	lines, truncated, handled, err := s.fetchNibNodeTaskEvents(ctx, sum, epoch, tailLines)
	if !handled && err == nil {
		return false
	}
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return true
	}
	if epoch > 0 && len(lines) == 0 {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("logs not found for %s epoch %d", nodeAddr, epoch))
		return true
	}
	var body []byte
	if len(lines) > 0 {
		body = []byte(strings.Join(lines, "\n") + "\n")
	}
	writeNodeLogs(w, body, truncated)
	return true
}
