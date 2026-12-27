package client

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// SubmitTasksRequest is the POST /api/v1/tasks:batch payload.
type SubmitTasksRequest struct {
	Tasks          []model.TaskSpec `json:"tasks"`
	IssuedAt       time.Time        `json:"issued_at,omitzero"`
	SubmitDeadline time.Time        `json:"submit_deadline,omitzero"`
	Run            json.RawMessage  `json:"run,omitempty"`
}

// SubmitTasksResponse contains one result per submitted task, in input order.
type SubmitTasksResponse struct {
	Tasks []task.SubmitTaskResp `json:"tasks"`
}

// SubmitTasks submits a batch of tasks in one namespace.
func (*Client) SubmitTasks(context.Context, []model.TaskSpec, SubmitTaskOptions) (*SubmitTasksResponse, error) {
	return nil, errors.New("nib client: batch submission is not implemented")
}
