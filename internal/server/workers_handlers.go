package server

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
)

// WorkerLister is the consumer-owned boundary over ProcessRegistryActor.ListProcesses. The
// registry client stub satisfies it structurally, so the server never imports a transport.
type WorkerLister interface {
	ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error)
}

// WorkersResponse is the read-only fleet snapshot served by GET /api/v1/workers.
type WorkersResponse struct {
	Workers           []WorkerView       `json:"workers"`
	PendingQueueDepth int                `json:"pending_queue_depth"`
	PendingClaims     []PendingClaimView `json:"pending_claims"`
	ActiveDrain       *ActiveDrainView   `json:"active_drain,omitempty"`
}

// WorkerView is one registered process with its capacity, leases and expanded devices.
type WorkerView struct {
	ProcessID         string                `json:"process_id"`
	AppID             string                `json:"app_id"`
	Status            string                `json:"status"`
	AllowHostSandbox  bool                  `json:"allow_host_sandbox"`
	SupportedRuntimes []string              `json:"supported_runtimes"`
	NestedVirt        bool                  `json:"nested_virt"`
	Attributes        map[string]string     `json:"attributes"`
	Resources         ResourcesView         `json:"resources"`
	ActiveLeases      []LeaseView           `json:"active_leases"`
	Devices           []DeviceView          `json:"devices"`
	ReservedForDrain  *ReservedForDrainView `json:"reserved_for_drain,omitempty"`
}

// ResourcesView mirrors the registry capacity fields; used_* is summed from this process's leases.
type ResourcesView struct {
	TotalMilliCPU          int64  `json:"total_milli_cpu"`
	AllocatableMilliCPU    int64  `json:"allocatable_milli_cpu"`
	UsedMilliCPU           int64  `json:"used_milli_cpu"`
	TotalMemoryBytes       uint64 `json:"total_memory_bytes"`
	AllocatableMemoryBytes uint64 `json:"allocatable_memory_bytes"`
	UsedMemoryBytes        uint64 `json:"used_memory_bytes"`
	ActiveSlots            int    `json:"active_slots"`
	MaxConcurrency         int    `json:"max_concurrency"`
}

// LeaseView is one allocated execution slot.
type LeaseView struct {
	LeaseKey    string   `json:"lease_key"`
	RunID       string   `json:"run_id,omitempty"`
	NodeAddr    string   `json:"node_addr,omitempty"`
	MilliCPU    int64    `json:"milli_cpu"`
	MemoryBytes uint64   `json:"memory_bytes"`
	DeviceIDs   []string `json:"device_ids,omitempty"`
}

// DeviceView is one expanded device instance. ID is always the registry-reported UUID.
type DeviceView struct {
	Vendor      string `json:"vendor"`
	Type        string `json:"type"`
	Model       string `json:"model,omitempty"`
	ID          string `json:"id"`
	MemoryBytes uint64 `json:"memory_bytes"`
	IsMIG       bool   `json:"is_mig"`
	Healthy     bool   `json:"healthy"`
	HealthDesc  string `json:"health_desc,omitempty"`
	LeasedByKey string `json:"leased_by_key,omitempty"`
	RunID       string `json:"run_id,omitempty"`
	NodeAddr    string `json:"node_addr,omitempty"`
}

// ReservedForDrainView describes the single queue-#1 drain reservation shadowing a process.
type ReservedForDrainView struct {
	LeaseKey          string `json:"lease_key"`
	RunID             string `json:"run_id,omitempty"`
	NodeAddr          string `json:"node_addr,omitempty"`
	MilliCPU          int64  `json:"milli_cpu"`
	MemoryBytes       uint64 `json:"memory_bytes"`
	RequestedGPUCount int    `json:"requested_gpu_count"`
}

// PlacementRejectionsView always carries all six funnel dimensions, even when zero.
type PlacementRejectionsView struct {
	UnhealthyOrDead int `json:"unhealthy_or_dead"`
	HostDisabled    int `json:"host_disabled"`
	Constraint      int `json:"constraint"`
	CPUMemory       int `json:"cpu_memory"`
	Device          int `json:"device"`
	ActiveDrain     int `json:"active_drain"`
}

// PendingClaimView is one queued claim with its most recent rejection funnel.
type PendingClaimView struct {
	LeaseKey           string                  `json:"lease_key"`
	RunID              string                  `json:"run_id,omitempty"`
	NodeAddr           string                  `json:"node_addr,omitempty"`
	MilliCPU           int64                   `json:"milli_cpu"`
	MemoryBytes        uint64                  `json:"memory_bytes"`
	RequestedGPUCount  int                     `json:"requested_gpu_count"`
	RequiredArch       string                  `json:"required_arch,omitempty"`
	RequireHostSandbox bool                    `json:"require_host_sandbox"`
	RequestedAt        string                  `json:"requested_at,omitempty"`
	Attempts           int                     `json:"attempts"`
	LastRejections     PlacementRejectionsView `json:"last_rejections"`
}

// ActiveDrainView is the queue-#1 reservation currently shadowing capacity.
type ActiveDrainView struct {
	LeaseKey          string `json:"lease_key"`
	RunID             string `json:"run_id,omitempty"`
	NodeAddr          string `json:"node_addr,omitempty"`
	TargetProcessID   string `json:"target_process_id"`
	MilliCPU          int64  `json:"milli_cpu"`
	MemoryBytes       uint64 `json:"memory_bytes"`
	RequestedGPUCount int    `json:"requested_gpu_count"`
	ReservedAt        string `json:"reserved_at,omitempty"`
}

func (s *Server) handleListWorkers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.cfg.Workers == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "process registry is not configured")
		return
	}

	snapshot, err := s.cfg.Workers.ListProcesses(r.Context(), &registry.ListProcessesReq{})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, buildWorkersResponse(snapshot, parseIncludeDead(r.URL.Query().Get("include_dead"))))
}

func parseIncludeDead(raw string) bool {
	return raw == "1" || strings.EqualFold(raw, "true")
}

func buildWorkersResponse(snapshot *registry.ListProcessesResp, includeDead bool) WorkersResponse {
	resp := WorkersResponse{
		Workers:       []WorkerView{},
		PendingClaims: []PendingClaimView{},
	}
	if snapshot == nil {
		return resp
	}

	leasesByProcess := make(map[string][]registry.SlotLease, len(snapshot.Processes))
	for _, lease := range snapshot.Leases {
		leasesByProcess[lease.ProcessID] = append(leasesByProcess[lease.ProcessID], lease)
	}

	drainTarget := ""
	var drainView *ActiveDrainView
	if snapshot.ActiveDrain != nil {
		drainTarget = snapshot.ActiveDrain.TargetProcessID
		drainView = buildActiveDrainView(snapshot.ActiveDrain)
	}

	for _, record := range snapshot.Processes {
		if !includeDead && record.Status == registry.StatusDead {
			continue
		}
		leases := leasesByProcess[record.ProcessID]
		sort.SliceStable(leases, func(i, j int) bool {
			if leases[i].AcquiredAt.Equal(leases[j].AcquiredAt) {
				return leases[i].LeaseKey < leases[j].LeaseKey
			}
			return leases[i].AcquiredAt.Before(leases[j].AcquiredAt)
		})

		view := buildWorkerView(record, leases)
		if snapshot.ActiveDrain != nil && record.ProcessID == drainTarget {
			view.ReservedForDrain = buildReservedForDrainView(snapshot.ActiveDrain)
		}
		resp.Workers = append(resp.Workers, view)
	}

	sort.SliceStable(resp.Workers, func(i, j int) bool {
		return resp.Workers[i].ProcessID < resp.Workers[j].ProcessID
	})

	for i := range snapshot.PendingQueue {
		resp.PendingClaims = append(resp.PendingClaims, buildPendingClaimView(&snapshot.PendingQueue[i]))
	}
	resp.PendingQueueDepth = len(snapshot.PendingQueue)
	resp.ActiveDrain = drainView
	return resp
}

func buildWorkerView(record registry.ProcessRecord, leases []registry.SlotLease) WorkerView {
	view := WorkerView{
		ProcessID:         record.ProcessID,
		AppID:             record.AppID,
		Status:            string(record.Status),
		AllowHostSandbox:  record.AllowHostSandbox,
		SupportedRuntimes: resolveSupportedRuntimes(record.Attributes, record.AllowHostSandbox),
		NestedVirt:        strings.EqualFold(strings.TrimSpace(record.Attributes["cpu.nested_virt"]), "true"),
		Attributes:        sanitizedAttributes(record.Attributes),
		Resources: ResourcesView{
			TotalMilliCPU:          record.TotalMilliCPU,
			AllocatableMilliCPU:    record.AllocatableMilliCPU,
			TotalMemoryBytes:       record.TotalMemoryBytes,
			AllocatableMemoryBytes: record.AllocatableMemoryBytes,
			ActiveSlots:            record.ActiveSlots,
			MaxConcurrency:         record.MaxConcurrency,
		},
		ActiveLeases: []LeaseView{},
		Devices:      []DeviceView{},
	}

	for _, lease := range leases {
		view.Resources.UsedMilliCPU += lease.MilliCPU
		view.Resources.UsedMemoryBytes += lease.MemoryBytes
		view.ActiveLeases = append(view.ActiveLeases, LeaseView{
			LeaseKey:    lease.LeaseKey,
			RunID:       lease.RunID,
			NodeAddr:    lease.NodeAddr,
			MilliCPU:    lease.MilliCPU,
			MemoryBytes: lease.MemoryBytes,
			DeviceIDs:   append([]string(nil), lease.DeviceIDs...),
		})
	}

	ownedDevices := make(map[string]registry.SlotLease, len(view.ActiveLeases))
	for _, lease := range leases {
		for _, deviceID := range lease.DeviceIDs {
			if _, exists := ownedDevices[deviceID]; !exists {
				ownedDevices[deviceID] = lease
			}
		}
	}

	for _, group := range record.Devices {
		groupMemory := parseDeviceMemory(group.Attributes["memory"])
		isMIG := strings.EqualFold(group.Attributes["is_mig"], "true")
		for _, instance := range group.Instances {
			device := DeviceView{
				Vendor:      group.Vendor,
				Type:        group.Type,
				Model:       group.Model,
				ID:          instance.ID,
				MemoryBytes: groupMemory,
				IsMIG:       isMIG,
				Healthy:     instance.Healthy,
				HealthDesc:  instance.HealthDesc,
			}
			if lease, leased := ownedDevices[instance.ID]; leased {
				device.LeasedByKey = lease.LeaseKey
				device.RunID = lease.RunID
				device.NodeAddr = lease.NodeAddr
			}
			view.Devices = append(view.Devices, device)
		}
	}

	return view
}

func buildReservedForDrainView(reservation *registry.DrainReservation) *ReservedForDrainView {
	if reservation == nil {
		return nil
	}
	return &ReservedForDrainView{
		LeaseKey:          reservation.LeaseKey,
		RunID:             reservation.RunID,
		NodeAddr:          reservation.NodeAddr,
		MilliCPU:          reservation.MilliCPU,
		MemoryBytes:       reservation.MemoryBytes,
		RequestedGPUCount: requestedDeviceCount(reservation.RequestedDevices),
	}
}

func buildActiveDrainView(reservation *registry.DrainReservation) *ActiveDrainView {
	if reservation == nil {
		return nil
	}
	return &ActiveDrainView{
		LeaseKey:          reservation.LeaseKey,
		RunID:             reservation.RunID,
		NodeAddr:          reservation.NodeAddr,
		TargetProcessID:   reservation.TargetProcessID,
		MilliCPU:          reservation.MilliCPU,
		MemoryBytes:       reservation.MemoryBytes,
		RequestedGPUCount: requestedDeviceCount(reservation.RequestedDevices),
		ReservedAt:        formatWorkerTime(reservation.ReservedAt),
	}
}

func buildPendingClaimView(claim *registry.PendingClaim) PendingClaimView {
	return PendingClaimView{
		LeaseKey:           claim.LeaseKey,
		RunID:              claim.RunID,
		NodeAddr:           claim.NodeAddr,
		MilliCPU:           claim.MilliCPU,
		MemoryBytes:        claim.MemoryBytes,
		RequestedGPUCount:  requestedDeviceCount(claim.RequestedDevices),
		RequiredArch:       claim.RequiredArch,
		RequireHostSandbox: claim.RequireHostSandbox,
		RequestedAt:        formatWorkerTime(claim.RequestedAt),
		Attempts:           claim.Attempts,
		LastRejections: PlacementRejectionsView{
			UnhealthyOrDead: claim.LastRejections.UnhealthyOrDead,
			HostDisabled:    claim.LastRejections.HostDisabled,
			Constraint:      claim.LastRejections.Constraint,
			CPUMemory:       claim.LastRejections.CPUMemory,
			Device:          claim.LastRejections.Device,
			ActiveDrain:     claim.LastRejections.ActiveDrain,
		},
	}
}

// resolveSupportedRuntimes turns the operator-supplied runtime attribute into the typed,
// deterministic runtime list served to API clients. Host sandbox support is folded in because it
// is a scheduling capability, not a container runtime. The result is never nil so the JSON field
// stays an array.
func resolveSupportedRuntimes(attrs map[string]string, allowHostSandbox bool) []string {
	seen := make(map[string]struct{})
	if raw := attrs["runtime"]; raw != "" {
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' }) {
			if tok := strings.TrimSpace(part); tok != "" {
				seen[tok] = struct{}{}
			}
		}
	}
	if allowHostSandbox {
		seen["host"] = struct{}{}
	}
	if len(seen) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(seen))
	for tok := range seen {
		out = append(out, tok)
	}
	sort.Strings(out)
	return out
}

// sanitizedAttributes is an allow-list: only platform facts and explicitly namespaced meta
// values leave the process boundary. Environment/credential keys can never be serialized.
func sanitizedAttributes(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for key, value := range in {
		switch key {
		case "os", "arch", "hostname", "ip", "runtime", "cpu.nested_virt":
			out[key] = value
		default:
			if strings.HasPrefix(key, "meta.") {
				out[key] = value
			}
		}
	}
	return out
}

func requestedDeviceCount(devices []wontonsched.RequestedDevice) int {
	total := 0
	for _, device := range devices {
		if device.Count > 0 {
			total += device.Count
		}
	}
	return total
}

func parseDeviceMemory(raw string) uint64 {
	if raw == "" {
		return 0
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0
	}
	return value
}

func formatWorkerTime(ts time.Time) string {
	if ts.IsZero() {
		return ""
	}
	return ts.UTC().Format(time.RFC3339)
}
