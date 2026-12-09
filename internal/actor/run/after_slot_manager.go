package run

import (
	"context"
	"errors"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
)

// daprAfterSlotManager routes after-chain slot claims to ProcessRegistryActor through Dapr. It is
// the default when a RunActor is built with a ClientProvider and no injected manager.
type daprAfterSlotManager struct {
	clientProvider func() daprclient.Client
}

// NewDaprAfterSlotManager returns the Dapr-backed after-chain slot manager. The TaskDispatcher
// needs it explicitly because it is not a RunActor and owns no ClientProvider of its own.
func NewDaprAfterSlotManager(clientProvider func() daprclient.Client) AfterSlotManager {
	return &daprAfterSlotManager{clientProvider: clientProvider}
}

// ClaimSlot implements AfterSlotManager.
func (m *daprAfterSlotManager) ClaimSlot(ctx context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	c := m.clientProvider()
	if c == nil {
		return nil, errors.New("run: dapr client unavailable for ProcessRegistryActor")
	}
	return registry.NewClientStub(c).ClaimSlot(ctx, req)
}

// ReleaseSlot implements AfterSlotManager.
func (m *daprAfterSlotManager) ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	c := m.clientProvider()
	if c == nil {
		return nil, errors.New("run: dapr client unavailable for ProcessRegistryActor")
	}
	return registry.NewClientStub(c).ReleaseSlot(ctx, req)
}
