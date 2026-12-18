package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	daprclient "github.com/dapr/go-sdk/client"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
)

// DaprClientProvider returns the authenticated Dapr client for the current
// process, or nil while the sidecar is still starting.
type DaprClientProvider func() daprclient.Client

// DaprRegistryClient adapts a Dapr client to the ProcessRegistryActor boundary.
type DaprRegistryClient struct {
	ClientProvider DaprClientProvider
}

func (c DaprRegistryClient) stub() (*registry.ClientStub, error) {
	if c.ClientProvider == nil {
		return nil, errors.New("nib worker: dapr client provider is nil")
	}
	client := c.ClientProvider()
	if client == nil {
		return nil, errors.New("nib worker: dapr client unavailable")
	}
	return registry.NewClientStub(client), nil
}

// RegisterProcess implements RegistryClient.
func (c DaprRegistryClient) RegisterProcess(ctx context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	stub, err := c.stub()
	if err != nil {
		return nil, err
	}
	return stub.RegisterProcess(ctx, req)
}

// Heartbeat implements RegistryClient.
func (c DaprRegistryClient) Heartbeat(ctx context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	stub, err := c.stub()
	if err != nil {
		return nil, err
	}
	return stub.Heartbeat(ctx, req)
}

// ReportSuspect implements RegistryClient.
func (c DaprRegistryClient) ReportSuspect(ctx context.Context, req *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	stub, err := c.stub()
	if err != nil {
		return nil, err
	}
	return stub.ReportSuspect(ctx, req)
}

// DaprTaskClient adapts a Dapr client to the TaskActor boundary.
type DaprTaskClient struct {
	ClientProvider DaprClientProvider
}

func (c DaprTaskClient) invoke(ctx context.Context, taskID, method string, req, resp any) error {
	if c.ClientProvider == nil {
		return errors.New("nib worker: dapr client provider is nil")
	}
	client := c.ClientProvider()
	if client == nil {
		return errors.New("nib worker: dapr client unavailable")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("nib worker: encode %s request: %w", method, err)
	}
	raw, err := client.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: task.ActorType,
		ActorID:   taskID,
		Method:    method,
		Data:      body,
	})
	if err != nil {
		return fmt.Errorf("nib worker: invoke TaskActor %s: %w", method, err)
	}
	if raw != nil && len(raw.Data) > 0 {
		if err := json.Unmarshal(raw.Data, resp); err != nil {
			return fmt.Errorf("nib worker: decode TaskActor %s response: %w", method, err)
		}
	}
	return nil
}

// BindLease implements TaskClient.
func (c DaprTaskClient) BindLease(ctx context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	var resp task.BindLeaseResp
	if err := c.invoke(ctx, req.TaskID, "BindLease", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Checkpoint implements TaskClient.
func (c DaprTaskClient) Checkpoint(ctx context.Context, req *task.CheckpointReq) (*task.CheckpointResp, error) {
	var resp task.CheckpointResp
	if err := c.invoke(ctx, req.TaskID, "Checkpoint", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// MarkRunning implements TaskRunningMarker.
func (c DaprTaskClient) MarkRunning(ctx context.Context, req *task.MarkRunningReq) (*task.MarkRunningResp, error) {
	var resp task.MarkRunningResp
	if err := c.invoke(ctx, req.TaskID, "MarkRunning", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ReportTaskEvent implements TaskEventReporter.
func (c DaprTaskClient) ReportTaskEvent(ctx context.Context, req *task.ReportTaskEventReq) (*task.ReportTaskEventResp, error) {
	var resp task.ReportTaskEventResp
	if err := c.invoke(ctx, req.TaskID, "ReportTaskEvent", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CompleteTask implements TaskClient.
func (c DaprTaskClient) CompleteTask(ctx context.Context, req *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	var resp task.CompleteTaskResp
	if err := c.invoke(ctx, req.TaskID, "CompleteTask", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// WaitForHuman implements TaskClient.
func (c DaprTaskClient) WaitForHuman(ctx context.Context, req *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	var resp task.WaitForHumanResp
	if err := c.invoke(ctx, req.TaskID, "WaitForHuman", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SubmitDecision implements TaskClient.
func (c DaprTaskClient) SubmitDecision(ctx context.Context, req *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	var resp task.SubmitDecisionResp
	if err := c.invoke(ctx, req.TaskID, "SubmitDecision", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetTask implements TaskClient.
func (c DaprTaskClient) GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	var resp task.GetTaskResp
	if err := c.invoke(ctx, req.TaskID, "GetTask", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
