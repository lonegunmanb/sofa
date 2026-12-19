package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	daprclient "github.com/dapr/go-sdk/client"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
)

// daprLeaseLister reads live slot leases through the ProcessRegistryActor boundary using the
// worker's Dapr client provider.
type daprLeaseLister struct {
	clientProvider func() daprclient.Client
}

func (l daprLeaseLister) ListProcesses(
	ctx context.Context,
	req *registry.ListProcessesReq,
) (*registry.ListProcessesResp, error) {
	if l.clientProvider == nil {
		return nil, errors.New("cli: dapr client provider is nil")
	}
	client := l.clientProvider()
	if client == nil {
		return nil, errors.New("cli: dapr client unavailable")
	}
	return runner.ListSlotLeases(ctx, client, req)
}

func leaseListerFromRegistry(reg nibworker.RegistryClient) runner.LeaseLister {
	if reg == nil {
		return nil
	}
	if lister, ok := reg.(runner.LeaseLister); ok {
		return lister
	}
	switch typed := reg.(type) {
	case nibworker.DaprRegistryClient:
		if typed.ClientProvider != nil {
			return daprLeaseLister{clientProvider: typed.ClientProvider}
		}
	case *observedWorkerRegistry:
		if typed != nil {
			return leaseListerFromRegistry(typed.inner)
		}
	}
	return nil
}

// leaseKeyForNode mirrors the lease key a NodeActor claims so a one-shot can look up the exact
// grant that governs the node execution it serves. The epoch fences the lease.
func leaseKeyForNode(runID, nodeAddr string, epoch uint64) string {
	return fmt.Sprintf("%s/%s/e%d", strings.TrimSpace(runID), strings.TrimSpace(nodeAddr), epoch)
}

func cloneAllocatedDevices(devices []sandboxspec.AllocatedDevice) []sandboxspec.AllocatedDevice {
	if len(devices) == 0 {
		return nil
	}
	return append([]sandboxspec.AllocatedDevice(nil), devices...)
}

func (r *workerOneShotRoutes) resolveOneShotDevices(
	ctx context.Context,
	runID, nodeAddr string,
	epoch uint64,
	explicit []sandboxspec.AllocatedDevice,
) []sandboxspec.AllocatedDevice {
	if len(explicit) > 0 {
		return cloneAllocatedDevices(explicit)
	}
	if r == nil || r.leaseLister == nil || strings.TrimSpace(runID) == "" || strings.TrimSpace(nodeAddr) == "" {
		return nil
	}
	listCtx := ctx
	if listCtx == nil {
		listCtx = context.Background()
	}
	resp, err := r.leaseLister.ListProcesses(listCtx, &registry.ListProcessesReq{})
	if err != nil {
		r.warnOneShotWithoutLeaseView(runID, nodeAddr, epoch, err.Error())
		return nil
	}
	if resp == nil {
		r.warnOneShotWithoutLeaseView(runID, nodeAddr, epoch, "registry returned no lease view")
		return nil
	}
	key := leaseKeyForNode(runID, nodeAddr, epoch)
	for _, lease := range resp.Leases {
		if strings.TrimSpace(lease.LeaseKey) == key {
			return cloneAllocatedDevices(lease.AllocatedDevices)
		}
	}
	return nil
}

func (r *workerOneShotRoutes) warnOneShotWithoutLeaseView(runID, nodeAddr string, epoch uint64, reason string) {
	if r == nil || r.warnf == nil {
		return
	}
	r.warnf("cannot read the live slot lease (%s); one-shot %s/%s (epoch %d) runs without a leased device allocation",
		reason, runID, nodeAddr, epoch)
}
