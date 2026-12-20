package client

import (
	"context"
	"net/http"
	"net/url"

	"github.com/lonegunmanb/sofa/nib/worker"
)

// EnqueueTaskDecision delivers one runtime decision or operator interjection
// to the active task attempt through the control-plane task route.
func (c *Client) EnqueueTaskDecision(ctx context.Context, taskID string, req worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error) {
	if req.TaskID == "" {
		req.TaskID = taskID
	}
	var resp worker.EnqueueDecisionResp
	path := "/api/v1/tasks/" + url.PathEscape(taskID) + "/decisions"
	if err := c.doJSON(ctx, http.MethodPost, path, &req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
