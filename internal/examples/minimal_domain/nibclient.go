package minimaldomain

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

// miniNibTaskClient is the example's in-process nib task boundary. RunActor submits every worker
// task through this explicit client; the example then maps the nib identity onto its single
// NodeActor just as the full server mode maps it onto a TaskActor.
type miniNibTaskClient struct {
	controller *miniNodeController
	mu         sync.Mutex
	requests   map[string]*node.StartOrResumeReq
}

func newMiniNibTaskClient(controller *miniNodeController) *miniNibTaskClient {
	return &miniNibTaskClient{controller: controller, requests: make(map[string]*node.StartOrResumeReq)}
}

func (c *miniNibTaskClient) SubmitTask(
	ctx context.Context,
	spec model.TaskSpec,
	_ nibclient.SubmitTaskOptions,
) (*task.SubmitTaskResp, error) {
	req, err := startRequestFromTaskSpec(spec)
	if err != nil {
		return nil, err
	}
	c.remember(spec.TaskID, req)
	resp, err := c.controller.StartOrResume(ctx, req.RunID, req.NodeAddr, req)
	if err != nil || resp == nil {
		return nil, err
	}
	return &task.SubmitTaskResp{
		Accepted:   resp.Accepted,
		TaskID:     spec.TaskID,
		Generation: spec.Generation,
		Status:     miniTaskStatus(resp.Status),
		Reason:     resp.ErrorMessage,
	}, nil
}

func (c *miniNibTaskClient) GetTask(
	ctx context.Context,
	taskID string,
	generation uint64,
) (*task.GetTaskResp, error) {
	startReq, ok := c.lookup(taskID)
	if !ok {
		return nil, &nibclient.APIError{StatusCode: 404, Code: "TASK_NOT_FOUND", Message: "task not found"}
	}
	status := model.TaskStatusQueued
	if st, err := c.controller.GetNodeState(ctx, startReq.RunID, startReq.NodeAddr); err == nil && st != nil {
		status = miniTaskStatus(st.Status)
	}
	return &task.GetTaskResp{
		Found:      true,
		Spec:       model.TaskSpec{TaskID: taskID, Generation: generation},
		Generation: generation,
		Status:     status,
	}, nil
}

func (c *miniNibTaskClient) PauseTask(
	ctx context.Context,
	req task.PauseTaskReq,
) (*task.PauseTaskResp, error) {
	startReq, ok := c.lookup(req.TaskID)
	if !ok {
		return &task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPaused}, nil
	}
	resp, err := c.controller.PauseNode(ctx, startReq.RunID, startReq.NodeAddr, &node.PauseNodeReq{Reason: req.Reason})
	if err != nil || resp == nil {
		return nil, err
	}
	status := model.TaskStatusPaused
	if resp.PausePending {
		status = model.TaskStatusPausing
	}
	return &task.PauseTaskResp{Accepted: true, Status: status}, nil
}

func (c *miniNibTaskClient) ResumeTask(
	ctx context.Context,
	req task.ResumeTaskReq,
) (*task.ResumeTaskResp, error) {
	startReq, ok := c.lookup(req.TaskID)
	if !ok {
		return nil, &nibclient.APIError{StatusCode: 404, Code: "TASK_NOT_FOUND", Message: "task not found"}
	}
	resp, err := c.controller.StartOrResume(ctx, startReq.RunID, startReq.NodeAddr, startReq)
	if err != nil || resp == nil {
		return nil, err
	}
	return &task.ResumeTaskResp{
		Accepted: resp.Accepted,
		Status:   miniTaskStatus(resp.Status),
		Reason:   resp.ErrorMessage,
	}, nil
}

func (c *miniNibTaskClient) CancelTask(
	ctx context.Context,
	req task.CancelTaskReq,
) (*task.CancelTaskResp, error) {
	startReq, ok := c.lookup(req.TaskID)
	if !ok {
		return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
	}
	if _, err := c.controller.PauseNode(ctx, startReq.RunID, startReq.NodeAddr, &node.PauseNodeReq{
		Reason: req.Reason,
		Force:  true,
	}); err != nil {
		return nil, err
	}
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (c *miniNibTaskClient) remember(taskID string, req *node.StartOrResumeReq) {
	c.mu.Lock()
	c.requests[taskID] = req
	c.mu.Unlock()
}

func (c *miniNibTaskClient) lookup(taskID string) (*node.StartOrResumeReq, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	req, ok := c.requests[taskID]
	return req, ok
}

func startRequestFromTaskSpec(spec model.TaskSpec) (*node.StartOrResumeReq, error) {
	payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
	if err != nil {
		return nil, err
	}
	workerRaw, err := json.Marshal(miniNodeConfig{
		Address:  payload.NodeAddr,
		Topic:    payload.Prompt,
		Question: payload.SystemPrompt,
	})
	if err != nil {
		return nil, err
	}
	envKeys := make([]string, 0, len(spec.SecretRefs))
	for _, ref := range spec.SecretRefs {
		envKeys = append(envKeys, ref.Name)
	}
	return &node.StartOrResumeReq{
		RunID:           payload.RunID,
		NodeAddr:        payload.NodeAddr,
		RequiredEnvKeys: envKeys,
		Auth:            payload.Auth,
		RepoURL:         payload.RepoURL,
		BasedSource:     payload.BasedSource,
		BaseSHA:         payload.BaseSHA,
		Worker:          workerRaw,
		SystemPrompt:    payload.SystemPrompt,
		Prompt:          payload.Prompt,
		QCPrompt:        payload.QCPrompt,
		Sandboxes:       payload.Sandboxes,
		Harnesses:       payload.Harnesses,
		ModelProviders:  payload.ModelProviders,
		MCPServers:      payload.MCPServers,
		MCPResources:    payload.MCPResources,
		Tools:           payload.Tools,
		ToolEnvs:        payload.ToolEnvs,
		Imports:         payload.Imports,
		BundlePath:      payload.BundleDir,
	}, nil
}

func miniTaskStatus(status node.NodeStatus) model.TaskStatus {
	switch status {
	case node.StatusQueuedSlot:
		return model.TaskStatusQueued
	case node.StatusRunning:
		return model.TaskStatusRunning
	case node.StatusPaused:
		return model.TaskStatusPaused
	case node.StatusWaitingHuman:
		return model.TaskStatusWaitingHuman
	case node.StatusSucceeded:
		return model.TaskStatusSucceeded
	case node.StatusFailed:
		return model.TaskStatusFailed
	default:
		return model.TaskStatusQueued
	}
}
