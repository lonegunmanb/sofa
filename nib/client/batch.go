package client

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// SubmitTasksRequest is the POST /api/v1/tasks:batch payload.
type SubmitTasksRequest struct {
	Tasks          []model.TaskSpec  `json:"tasks"`
	IssuedAt       time.Time         `json:"issued_at,omitzero"`
	SubmitDeadline time.Time         `json:"submit_deadline,omitzero"`
	Run            *UpsertRunRequest `json:"run,omitempty"`
}

// SubmitTasksResponse contains one result per submitted task, in input order.
type SubmitTasksResponse struct {
	Tasks []task.SubmitTaskResp `json:"tasks"`
}

type submitTasksWire struct {
	Tasks          []submitTaskWire  `json:"tasks"`
	IssuedAt       time.Time         `json:"issued_at,omitzero"`
	SubmitDeadline time.Time         `json:"submit_deadline,omitzero"`
	Run            *UpsertRunRequest `json:"run,omitempty"`
}

type submitTaskWire struct {
	model.TaskSpec
	Payload json.RawMessage `json:"payload,omitempty"`
}

// SubmitTasks submits a batch of tasks in one namespace. Missing IssuedAt
// defaults to now and missing SubmitDeadline defaults to IssuedAt plus
// MaxSubmitLifetime; a supplied deadline is never extended.
func (c *Client) SubmitTasks(
	ctx context.Context,
	specs []model.TaskSpec,
	opts SubmitTaskOptions,
) (*SubmitTasksResponse, error) {
	req := SubmitTasksRequest{Tasks: specs, IssuedAt: opts.IssuedAt, SubmitDeadline: opts.SubmitDeadline}
	defaultSubmitTasksWindow(&req)
	wire := submitTasksWire{
		Tasks:          make([]submitTaskWire, len(req.Tasks)),
		IssuedAt:       req.IssuedAt,
		SubmitDeadline: req.SubmitDeadline,
		Run:            req.Run,
	}
	for i, spec := range req.Tasks {
		wire.Tasks[i] = submitTaskWire{TaskSpec: spec, Payload: spec.Payload}
	}
	var resp SubmitTasksResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/tasks:batch", &wire, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SubmitTasksWithRun submits a batch with optional run metadata.
func (c *Client) SubmitTasksWithRun(context.Context, []model.TaskSpec, *UpsertRunRequest, SubmitTaskOptions) (*SubmitTasksResponse, error) {
	return nil, errRunsPending
}

func defaultSubmitTasksWindow(req *SubmitTasksRequest) {
	if req.IssuedAt.IsZero() {
		req.IssuedAt = time.Now().UTC()
	}
	if req.SubmitDeadline.IsZero() {
		req.SubmitDeadline = req.IssuedAt.Add(task.MaxSubmitLifetime)
	}
}
