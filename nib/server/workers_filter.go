package server

import (
	"sort"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/sched"
)

func buildWorkersResponse(resp *registry.ListProcessesResp, includeDead bool) client.WorkersResponse {
	return buildWorkersResponseForPrincipal(resp, includeDead, wildcardAdminPrincipal())
}

// buildWorkersResponseForPrincipal projects the cluster worker snapshot while
// keeping aggregate load metrics intact for every authenticated principal and
// hiding detail rows from namespaces the principal cannot access. A nil
// principal is treated as fully scoped (fail-closed).
func buildWorkersResponseForPrincipal(
	resp *registry.ListProcessesResp,
	includeDead bool,
	principal *AuthPrincipal,
) client.WorkersResponse {
	out := client.WorkersResponse{
		Workers:       make([]client.WorkerView, 0),
		PendingClaims: make([]client.WorkerPendingClaimView, 0),
	}
	if resp == nil {
		return out
	}
	full := principal != nil && principal.IsWildcard()
	leasesByProcess := groupWorkerLeases(resp.Leases)
	out.ActiveDrain = visibleActiveDrain(resp.ActiveDrain, principal, full)
	for _, proc := range resp.Processes {
		if !includeDead && proc.Status == registry.StatusDead {
			continue
		}
		leases := sortedWorkerLeases(leasesByProcess[proc.ProcessID])
		out.Workers = append(out.Workers, buildWorkerView(proc, leases, resp.ActiveDrain, principal, full))
	}
	sort.SliceStable(out.Workers, func(i, j int) bool {
		return out.Workers[i].ProcessID < out.Workers[j].ProcessID
	})
	out.PendingQueueDepth = len(resp.PendingQueue)
	for i := range resp.PendingQueue {
		claim := &resp.PendingQueue[i]
		if full || ownerNamespaceVisible(claim.OwnerNamespace, principal) {
			out.PendingClaims = append(out.PendingClaims, workerPendingClaimView(claim))
		}
	}
	return out
}

func ownerNamespaceVisible(namespace string, principal *AuthPrincipal) bool {
	return namespace != "" && principal != nil && principal.AllowsNamespace(namespace)
}

func visibleActiveDrain(
	drain *registry.DrainReservation,
	principal *AuthPrincipal,
	full bool,
) *client.WorkerActiveDrainView {
	if drain == nil {
		return nil
	}
	if !full && !ownerNamespaceVisible(drain.OwnerNamespace, principal) {
		return nil
	}
	return workerActiveDrainView(drain)
}

func buildWorkerView(
	proc registry.ProcessRecord,
	leases []registry.SlotLease,
	drain *registry.DrainReservation,
	principal *AuthPrincipal,
	full bool,
) client.WorkerView {
	view := workerViewFromRecord(proc)
	view.ActiveLeases = make([]client.WorkerLeaseView, 0, len(leases))
	for _, lease := range leases {
		view.UsedMilliCPU += lease.MilliCPU
		view.UsedMemoryBytes += lease.MemoryBytes
		if full || ownerNamespaceVisible(lease.OwnerNamespace, principal) {
			view.ActiveLeases = append(view.ActiveLeases, workerLeaseView(lease))
		}
	}
	if drain != nil && drain.TargetProcessID == proc.ProcessID &&
		(full || ownerNamespaceVisible(drain.OwnerNamespace, principal)) {
		view.ReservedForDrain = workerReservedForDrain(drain)
	}
	return view
}

func groupWorkerLeases(leases []registry.SlotLease) map[string][]registry.SlotLease {
	grouped := make(map[string][]registry.SlotLease, len(leases))
	for _, lease := range leases {
		grouped[lease.ProcessID] = append(grouped[lease.ProcessID], lease)
	}
	return grouped
}

func sortedWorkerLeases(leases []registry.SlotLease) []registry.SlotLease {
	sort.SliceStable(leases, func(i, j int) bool {
		if leases[i].AcquiredAt.Equal(leases[j].AcquiredAt) {
			return leases[i].LeaseKey < leases[j].LeaseKey
		}
		return leases[i].AcquiredAt.Before(leases[j].AcquiredAt)
	})
	return leases
}

func workerLeaseView(lease registry.SlotLease) client.WorkerLeaseView {
	return client.WorkerLeaseView{
		OwnerNamespace: lease.OwnerNamespace,
		LeaseKey:       lease.LeaseKey,
		RunID:          lease.RunID,
		NodeAddr:       lease.NodeAddr,
		MilliCPU:       lease.MilliCPU,
		MemoryBytes:    lease.MemoryBytes,
		DeviceIDs:      append([]string(nil), lease.DeviceIDs...),
	}
}

func workerReservedForDrain(drain *registry.DrainReservation) *client.WorkerReservedForDrain {
	if drain == nil {
		return nil
	}
	return &client.WorkerReservedForDrain{
		OwnerNamespace:    drain.OwnerNamespace,
		LeaseKey:          drain.LeaseKey,
		RunID:             drain.RunID,
		NodeAddr:          drain.NodeAddr,
		MilliCPU:          drain.MilliCPU,
		MemoryBytes:       drain.MemoryBytes,
		RequestedGPUCount: requestedWorkerDeviceCount(drain.RequestedDevices),
	}
}

func workerActiveDrainView(drain *registry.DrainReservation) *client.WorkerActiveDrainView {
	if drain == nil {
		return nil
	}
	return &client.WorkerActiveDrainView{
		OwnerNamespace:    drain.OwnerNamespace,
		LeaseKey:          drain.LeaseKey,
		RunID:             drain.RunID,
		NodeAddr:          drain.NodeAddr,
		TargetProcessID:   drain.TargetProcessID,
		MilliCPU:          drain.MilliCPU,
		MemoryBytes:       drain.MemoryBytes,
		RequestedGPUCount: requestedWorkerDeviceCount(drain.RequestedDevices),
		ReservedAt:        drain.ReservedAt,
	}
}

func workerPendingClaimView(claim *registry.PendingClaim) client.WorkerPendingClaimView {
	return client.WorkerPendingClaimView{
		OwnerNamespace:     claim.OwnerNamespace,
		LeaseKey:           claim.LeaseKey,
		RunID:              claim.RunID,
		NodeAddr:           claim.NodeAddr,
		MilliCPU:           claim.MilliCPU,
		MemoryBytes:        claim.MemoryBytes,
		RequestedGPUCount:  requestedWorkerDeviceCount(claim.RequestedDevices),
		RequiredArch:       claim.RequiredArch,
		RequireHostSandbox: claim.RequireHostSandbox,
		RequestedAt:        claim.RequestedAt,
		Attempts:           claim.Attempts,
		LastRejections: client.WorkerPlacementRejections{
			UnhealthyOrDead: claim.LastRejections.UnhealthyOrDead,
			HostDisabled:    claim.LastRejections.HostDisabled,
			Constraint:      claim.LastRejections.Constraint,
			CPUMemory:       claim.LastRejections.CPUMemory,
			Device:          claim.LastRejections.Device,
			ActiveDrain:     claim.LastRejections.ActiveDrain,
			Tainted:         claim.LastRejections.Tainted,
		},
	}
}

func requestedWorkerDeviceCount(devices []sched.RequestedDevice) int {
	total := 0
	for _, device := range devices {
		if device.Count > 0 {
			total += device.Count
		}
	}
	return total
}

func workerViewFromRecord(proc registry.ProcessRecord) client.WorkerView {
	return client.WorkerView{
		ProcessID:              proc.ProcessID,
		AppID:                  proc.AppID,
		Status:                 string(proc.Status),
		ActiveSlots:            proc.ActiveSlots,
		MaxConcurrency:         proc.MaxConcurrency,
		Arch:                   proc.Arch,
		TotalMilliCPU:          proc.TotalMilliCPU,
		AllocatableMilliCPU:    proc.AllocatableMilliCPU,
		TotalMemoryBytes:       proc.TotalMemoryBytes,
		AllocatableMemoryBytes: proc.AllocatableMemoryBytes,
		Attributes:             cloneStringMap(proc.Attributes),
		Devices:                append([]sched.NodeDeviceGroup(nil), proc.Devices...),
		AllowHostSandbox:       proc.AllowHostSandbox,
		SupportedExecutors:     append([]string(nil), proc.SupportedExecutors...),
		Taints:                 append([]string(nil), proc.Taints...),
		RegisteredAt:           proc.RegisteredAt,
		LastHeartbeatAt:        proc.LastHeartbeatAt,
	}
}
