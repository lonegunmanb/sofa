package runner

import (
	"context"
	"errors"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
)

type stubRegistryClient struct {
	stub *registry.ClientStub
}

// NewStubRegistryClient adapts a *registry.ClientStub to RegistryClient.
func NewStubRegistryClient(stub *registry.ClientStub) RegistryClient {
	return &stubRegistryClient{stub: stub}
}

// NewDaprRegistryClient builds a RegistryClient wired to ProcessRegistryActor("global") via client.
func NewDaprRegistryClient(client daprclient.Client) RegistryClient {
	return NewStubRegistryClient(registry.NewClientStub(client))
}

func (c *stubRegistryClient) RegisterProcess(ctx context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	return c.stub.RegisterProcess(ctx, req)
}

func (c *stubRegistryClient) Heartbeat(ctx context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return c.stub.Heartbeat(ctx, req)
}

func (c *stubRegistryClient) ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	return c.stub.ReleaseSlot(ctx, req)
}

// ListProcesses exposes the live slot leases so a one-shot action, trap probe or merge can resolve
// the allocation granted to the node execution it serves.
func (c *stubRegistryClient) ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	if c.stub == nil || c.stub.ListProcesses == nil {
		return nil, errors.New("runner: registry client has no ListProcesses implementation")
	}
	return c.stub.ListProcesses(ctx, req)
}

var _ LeaseLister = (*stubRegistryClient)(nil)

type daprPubSubPublisher struct {
	client daprclient.Client
}

// NewDaprPubSubPublisher adapts daprclient.Client to PubSubPublisher.
func NewDaprPubSubPublisher(client daprclient.Client) PubSubPublisher {
	return &daprPubSubPublisher{client: client}
}

func (p *daprPubSubPublisher) PublishEvent(ctx context.Context, pubsubName, topicName string, data any) error {
	return p.client.PublishEvent(ctx, pubsubName, topicName, data)
}
