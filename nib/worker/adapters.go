package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/google/uuid"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/daprhost"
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

// StartExecution implements TaskClient.
func (c DaprTaskClient) StartExecution(ctx context.Context, req *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	var resp task.StartExecutionResp
	if err := c.invoke(ctx, req.TaskID, "StartExecution", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// EmitTaskEvent publishes one fenced task event on the shared Dapr PubSub topic.
func (c DaprTaskClient) EmitTaskEvent(ctx context.Context, event task.TaskEvent) error {
	if c.ClientProvider == nil {
		return errors.New("nib worker: dapr client provider is nil")
	}
	client := c.ClientProvider()
	if client == nil {
		return errors.New("nib worker: dapr client unavailable")
	}
	if event.EventID == "" {
		event.EventID = uuid.NewString()
	}
	return client.PublishEvent(ctx, daprhost.PubSubComponentName, task.TopicTaskLogs, event)
}

// DaprSidecarEventSink publishes sidecar streaming events on the shared Dapr PubSub boundary.
type DaprSidecarEventSink struct {
	ClientProvider DaprClientProvider
}

// EmitSidecarEvent publishes one sidecar streaming event to SidecarEventsTopic.
func (s DaprSidecarEventSink) EmitSidecarEvent(ctx context.Context, event SidecarEvent) error {
	if s.ClientProvider == nil {
		return errors.New("nib worker: dapr client provider is nil")
	}
	client := s.ClientProvider()
	if client == nil {
		return errors.New("nib worker: dapr client unavailable")
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	return client.PublishEvent(ctx, daprhost.PubSubComponentName, SidecarEventsTopic, event)
}

// DaprShutdownPublisher publishes graceful-shutdown lifecycle events to the
// nib.worker.shutdown PubSub topic.
type DaprShutdownPublisher struct {
	ClientProvider DaprClientProvider
}

// PublishShutdownEvent implements WorkerShutdownPublisher.
func (p DaprShutdownPublisher) PublishShutdownEvent(ctx context.Context, event registry.WorkerShutdownEvent) error {
	if p.ClientProvider == nil {
		return errors.New("nib worker: dapr client provider is nil")
	}
	client := p.ClientProvider()
	if client == nil {
		return errors.New("nib worker: dapr client unavailable")
	}
	if event.EventID == "" {
		event.EventID = uuid.NewString()
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	return client.PublishEvent(ctx, daprhost.PubSubComponentName, registry.TopicWorkerShutdown, event)
}

// Checkpoint implements TaskClient.
func (c DaprTaskClient) Checkpoint(ctx context.Context, req *task.CheckpointReq) (*task.CheckpointResp, error) {
	var resp task.CheckpointResp
	if err := c.invoke(ctx, req.TaskID, "Checkpoint", req, &resp); err != nil {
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
