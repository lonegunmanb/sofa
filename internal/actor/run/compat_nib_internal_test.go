package run

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

func withCompatNibClient(opts RunOptions) RunOptions {
	if opts.NibClient == nil && opts.NibBridge == nil && opts.NodeController != nil {
		opts.NibClient = &probeCompatNibClient{ctrl: opts.NodeController, reqs: make(map[string]*node.StartOrResumeReq), stat: make(map[string]model.TaskStatus)}
	}
	return opts
}

type probeCompatNibClient struct {
	ctrl NodeController
	mu   sync.Mutex
	reqs map[string]*node.StartOrResumeReq
	stat map[string]model.TaskStatus
}

func (c *probeCompatNibClient) SubmitTask(ctx context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	req, err := probeStartReqFromTaskSpec(spec)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.reqs[spec.TaskID] = req
	c.mu.Unlock()
	resp, err := c.ctrl.StartOrResume(ctx, req.RunID, req.NodeAddr, req)
	if err != nil || resp == nil {
		return nil, err
	}
	respTask := &task.SubmitTaskResp{
		Accepted: resp.Accepted, TaskID: spec.TaskID, Generation: spec.Generation,
		Status: probeTaskStatusFromNode(resp.Status), Reason: resp.ErrorMessage,
	}
	c.mu.Lock()
	c.stat[spec.TaskID] = respTask.Status
	c.mu.Unlock()
	return respTask, nil
}

func (c *probeCompatNibClient) GetTask(_ context.Context, taskID string, generation uint64) (*task.GetTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	status, ok := c.stat[taskID]
	if !ok {
		return &task.GetTaskResp{Found: false, Reason: "NOT_FOUND"}, nil
	}
	return &task.GetTaskResp{Found: true, Generation: generation, Status: status}, nil
}

func (c *probeCompatNibClient) PauseTask(ctx context.Context, req task.PauseTaskReq) (*task.PauseTaskResp, error) {
	startReq, ok := c.lookup(req.TaskID)
	if !ok {
		return &task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPaused}, nil
	}
	resp, err := c.ctrl.PauseNode(ctx, startReq.RunID, startReq.NodeAddr, &node.PauseNodeReq{Reason: req.Reason})
	if err != nil || resp == nil {
		return nil, err
	}
	status := model.TaskStatusPaused
	if resp.PausePending {
		status = model.TaskStatusPausing
	}
	c.mu.Lock()
	c.stat[req.TaskID] = status
	c.mu.Unlock()
	return &task.PauseTaskResp{Accepted: true, Status: status}, nil
}

func (c *probeCompatNibClient) ResumeTask(ctx context.Context, req task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	startReq, ok := c.lookup(req.TaskID)
	if !ok {
		return &task.ResumeTaskResp{Accepted: false, Status: model.TaskStatusPaused, Reason: "task not found"}, nil
	}
	resp, err := c.ctrl.StartOrResume(ctx, startReq.RunID, startReq.NodeAddr, startReq)
	if err != nil || resp == nil {
		return nil, err
	}
	resumeResp := &task.ResumeTaskResp{Accepted: resp.Accepted, Status: probeTaskStatusFromNode(resp.Status), Reason: resp.ErrorMessage}
	c.mu.Lock()
	c.stat[req.TaskID] = resumeResp.Status
	c.mu.Unlock()
	return resumeResp, nil
}

func (c *probeCompatNibClient) CancelTask(ctx context.Context, req task.CancelTaskReq) (*task.CancelTaskResp, error) {
	startReq, ok := c.lookup(req.TaskID)
	if !ok {
		return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
	}
	if _, err := c.ctrl.PauseNode(ctx, startReq.RunID, startReq.NodeAddr, &node.PauseNodeReq{Reason: req.Reason, Force: true}); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.stat[req.TaskID] = model.TaskStatusCanceled
	c.mu.Unlock()
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (c *probeCompatNibClient) lookup(taskID string) (*node.StartOrResumeReq, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	req, ok := c.reqs[taskID]
	return req, ok
}

func probeStartReqFromTaskSpec(spec model.TaskSpec) (*node.StartOrResumeReq, error) {
	payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
	if err != nil {
		return nil, err
	}
	workerRaw, err := json.Marshal(payload.Worker)
	if err != nil {
		return nil, err
	}
	envKeys := make([]string, 0, len(spec.SecretRefs))
	for _, ref := range spec.SecretRefs {
		envKeys = append(envKeys, ref.Name)
	}
	planKey, planSHA := probeTaskSpecPlanArchive(spec.Inputs)
	return &node.StartOrResumeReq{
		RunID: payload.RunID, NodeAddr: payload.NodeAddr, RequiredEnvKeys: envKeys,
		Auth:    git.AuthConfig{TokenRef: payload.Auth.TokenRef, SSHKeyRef: payload.Auth.SSHKeyRef},
		RepoURL: payload.RepoURL, BasedSource: payload.BasedSource, BaseSHA: payload.BaseSHA,
		Worker: workerRaw, SystemPrompt: payload.SystemPrompt, Prompt: payload.Prompt,
		QCPrompt: payload.QCPrompt, Sandboxes: payload.Sandboxes, Harnesses: payload.Harnesses,
		ModelProviders: payload.ModelProviders, MCPServers: payload.MCPServers,
		MCPResources: payload.MCPResources, Tools: payload.Tools, ToolEnvs: payload.ToolEnvs,
		Imports: payload.Imports, PlanBlobKey: planKey, PlanSHA256: planSHA, BundlePath: payload.BundleDir,
	}, nil
}

func probeTaskSpecPlanArchive(inputs []model.ArtifactRef) (string, string) {
	for _, input := range inputs {
		if strings.TrimSpace(input.Name) == "plan" {
			return strings.TrimSpace(input.BlobKey), strings.TrimSpace(input.Digest)
		}
	}
	return "", ""
}

func probeTaskStatusFromNode(status node.NodeStatus) model.TaskStatus {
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
