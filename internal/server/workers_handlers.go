package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
)

// WorkerLister is the consumer-owned boundary over ProcessRegistryActor.ListProcesses. The
// registry client stub satisfies it structurally, so the server never imports a transport.
type WorkerLister interface {
	ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error)
}

// WorkerTaintUpdater is the optional write boundary over ProcessRegistryActor.UpdateTaints. It is a
// separate interface so read-only listers keep satisfying Config.Workers; handlers answer 503 when
// the configured registry cannot write taints.
type WorkerTaintUpdater interface {
	UpdateTaints(ctx context.Context, req *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error)
}

// WorkerTaintsResponse is the authoritative projection returned by PUT/PATCH taint updates and by
// the `sofa_update_worker_taints` MCP tool. Taint slices are always non-nil so clients never see null.
type WorkerTaintsResponse struct {
	ProcessID      string   `json:"process_id"`
	Status         string   `json:"status"`
	Taints         []string `json:"taints"`
	PreviousTaints []string `json:"previous_taints"`
	ActiveSlots    int      `json:"active_slots"`
	MaxConcurrency int      `json:"max_concurrency"`
	Drained        bool     `json:"drained"`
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
	Taints            []string              `json:"taints"`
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

// PlacementRejectionsView always carries all seven funnel dimensions, even when zero.
type PlacementRejectionsView struct {
	UnhealthyOrDead int `json:"unhealthy_or_dead"`
	HostDisabled    int `json:"host_disabled"`
	Constraint      int `json:"constraint"`
	CPUMemory       int `json:"cpu_memory"`
	Device          int `json:"device"`
	ActiveDrain     int `json:"active_drain"`
	Tainted         int `json:"tainted"`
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
		Taints:       normalizedWorkerTaints(record.Taints),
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
			Tainted:         claim.LastRejections.Tainted,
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
		case "os", "arch", "hostname", "ip", "runtime", "cpu.nested_virt", "kata.driver":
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

// maxWorkerTaintsBodyBytes bounds a taint request body; a taint set is at most 64 tokens of 128 bytes.
const maxWorkerTaintsBodyBytes int64 = 64 << 10

type putWorkerTaintsRequest struct {
	// Taints is a pointer so a missing `taints` member can be told apart from `"taints": []`, which
	// is the documented way to clear every taint.
	Taints *[]string `json:"taints"`
}

type patchWorkerTaintsRequest struct {
	Add    []string `json:"add"`
	Remove []string `json:"remove"`
}

func (s *Server) handlePutWorkerTaints(w http.ResponseWriter, r *http.Request) {
	var body putWorkerTaintsRequest
	if err := decodeWorkerTaintsJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	if body.Taints == nil {
		writeJSONError(w, http.StatusBadRequest, `"taints" is required and must be a list of taint tokens`)
		return
	}
	resp, apiErr := s.updateWorkerTaints(r.Context(), &registry.UpdateTaintsReq{
		ProcessID: chi.URLParam(r, "process_id"),
		Mode:      registry.TaintUpdateModeSet,
		Taints:    *body.Taints,
	})
	if apiErr != nil {
		writeJSON(w, apiErr.Status, apiErr.Payload)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePatchWorkerTaints(w http.ResponseWriter, r *http.Request) {
	var body patchWorkerTaintsRequest
	if err := decodeWorkerTaintsJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	processID := chi.URLParam(r, "process_id")
	if len(body.Add) == 0 && len(body.Remove) == 0 {
		// An empty patch is a documented no-op: no actor call, no lifecycle event.
		resp, apiErr := s.currentWorkerTaints(r.Context(), processID)
		if apiErr != nil {
			writeJSON(w, apiErr.Status, apiErr.Payload)
			return
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	resp, apiErr := s.updateWorkerTaints(r.Context(), &registry.UpdateTaintsReq{
		ProcessID: processID,
		Mode:      registry.TaintUpdateModeAdd,
		Add:       body.Add,
		Remove:    body.Remove,
	})
	if apiErr != nil {
		writeJSON(w, apiErr.Status, apiErr.Payload)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// updateWorkerTaints is the single orchestration entry shared by the REST PUT/PATCH handlers and the
// `sofa_update_worker_taints` MCP tool, so validation, sentinel mapping and the drained projection can
// never diverge between the two surfaces.
func (s *Server) updateWorkerTaints(ctx context.Context, req *registry.UpdateTaintsReq) (*WorkerTaintsResponse, *apiError) {
	lister, updater, apiErr := s.workerTaintPorts()
	if apiErr != nil {
		return nil, apiErr
	}
	if req == nil {
		return nil, badRequestAPIError("taint update request is required")
	}
	processID := strings.TrimSpace(req.ProcessID)
	if processID == "" {
		return nil, badRequestAPIError("process_id must not be empty")
	}
	mode := registry.TaintUpdateMode(strings.TrimSpace(string(req.Mode)))
	if mode == "" {
		mode = registry.TaintUpdateModeSet
	}
	switch mode {
	case registry.TaintUpdateModeSet, registry.TaintUpdateModeAdd, registry.TaintUpdateModeRemove:
	default:
		return nil, badRequestAPIError(fmt.Sprintf(
			"invalid taint update mode %q: must be one of set, add or remove", req.Mode))
	}
	tokens := append([]string{}, req.Taints...)
	if mode != registry.TaintUpdateModeSet {
		tokens = append(append(tokens, req.Add...), req.Remove...)
	}
	if mode != registry.TaintUpdateModeSet && len(tokens) == 0 {
		return nil, badRequestAPIError("taints must not be empty for an add or remove update")
	}
	if _, err := spec.NormalizeTaintSet(tokens); err != nil {
		return nil, badRequestAPIError(err.Error())
	}
	for _, added := range req.Add {
		for _, removed := range req.Remove {
			if added == removed {
				return nil, badRequestAPIError(fmt.Sprintf(
					"taint %q cannot be added and removed in the same update", added))
			}
		}
	}

	before, found, err := findWorkerRecord(ctx, lister, processID)
	if err != nil {
		return nil, internalAPIError(err)
	}
	if !found {
		return nil, workerNotFoundAPIError(processID)
	}
	if before.Status == registry.StatusDead {
		return nil, workerDeadAPIError(processID)
	}
	previous := normalizedWorkerTaints(before.Taints)

	resp, err := updater.UpdateTaints(ctx, req)
	if err != nil {
		return nil, workerTaintsWriteAPIError(err)
	}
	taints := []string{}
	if resp != nil {
		taints = normalizedWorkerTaints(resp.Taints)
	}

	// The actor response carries only the taint set, so status/capacity are read back from the
	// registry. A failed read-back must not turn a committed mutation into an error response.
	record := before
	if after, stillPresent, readErr := findWorkerRecord(ctx, lister, processID); readErr == nil && stillPresent {
		record = after
	}
	return buildWorkerTaintsResponse(record, taints, previous), nil
}

// currentWorkerTaints projects the current taint state without mutating anything.
func (s *Server) currentWorkerTaints(ctx context.Context, processID string) (*WorkerTaintsResponse, *apiError) {
	lister, _, apiErr := s.workerTaintPorts()
	if apiErr != nil {
		return nil, apiErr
	}
	trimmed := strings.TrimSpace(processID)
	if trimmed == "" {
		return nil, badRequestAPIError("process_id must not be empty")
	}
	record, found, err := findWorkerRecord(ctx, lister, trimmed)
	if err != nil {
		return nil, internalAPIError(err)
	}
	if !found {
		return nil, workerNotFoundAPIError(trimmed)
	}
	taints := normalizedWorkerTaints(record.Taints)
	return buildWorkerTaintsResponse(record, taints, taints), nil
}

func (s *Server) workerTaintPorts() (WorkerLister, WorkerTaintUpdater, *apiError) {
	lister := s.cfg.Workers
	if lister == nil {
		return nil, nil, serviceUnavailableAPIError("process registry is not configured")
	}
	updater, ok := lister.(WorkerTaintUpdater)
	if !ok {
		return nil, nil, serviceUnavailableAPIError("process registry does not support taint updates")
	}
	return lister, updater, nil
}

func findWorkerRecord(ctx context.Context, lister WorkerLister, processID string) (registry.ProcessRecord, bool, error) {
	snapshot, err := lister.ListProcesses(ctx, &registry.ListProcessesReq{})
	if err != nil {
		return registry.ProcessRecord{}, false, err
	}
	if snapshot == nil {
		return registry.ProcessRecord{}, false, nil
	}
	for _, record := range snapshot.Processes {
		if record.ProcessID == processID {
			return record, true, nil
		}
	}
	return registry.ProcessRecord{}, false, nil
}

func buildWorkerTaintsResponse(record registry.ProcessRecord, taints, previous []string) *WorkerTaintsResponse {
	return &WorkerTaintsResponse{
		ProcessID:      record.ProcessID,
		Status:         string(record.Status),
		Taints:         taints,
		PreviousTaints: previous,
		ActiveSlots:    record.ActiveSlots,
		MaxConcurrency: record.MaxConcurrency,
		Drained:        record.Status != registry.StatusDead && record.ActiveSlots == 0 && len(taints) > 0,
	}
}

// normalizedWorkerTaints always returns a non-nil ascending set so JSON never emits null.
func normalizedWorkerTaints(tokens []string) []string {
	normalized, err := spec.NormalizeTaintSet(tokens)
	if err != nil || normalized == nil {
		return []string{}
	}
	return normalized
}

// decodeWorkerTaintsJSON enforces the strict taint-body contract: one JSON object, bounded size and
// no unknown members, so a typo can never silently clear or preserve a taint set.
func decodeWorkerTaintsJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxWorkerTaintsBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

func workerTaintsWriteAPIError(err error) *apiError {
	switch {
	case errors.Is(err, registry.ErrWorkerNotFound):
		return &apiError{
			Status:  http.StatusNotFound,
			Payload: errorPayload(registry.ErrWorkerNotFound.Error()),
			Cause:   registry.ErrWorkerNotFound,
		}
	case errors.Is(err, registry.ErrWorkerDead):
		return &apiError{
			Status:  http.StatusConflict,
			Payload: errorPayload(registry.ErrWorkerDead.Error()),
			Cause:   registry.ErrWorkerDead,
		}
	default:
		return internalAPIError(err)
	}
}

func badRequestAPIError(message string) *apiError {
	return &apiError{Status: http.StatusBadRequest, Payload: errorPayload(message)}
}

func serviceUnavailableAPIError(message string) *apiError {
	return &apiError{Status: http.StatusServiceUnavailable, Payload: errorPayload(message)}
}

func internalAPIError(err error) *apiError {
	return &apiError{Status: http.StatusInternalServerError, Payload: errorPayload(err.Error())}
}

func workerNotFoundAPIError(processID string) *apiError {
	return &apiError{
		Status:  http.StatusNotFound,
		Payload: errorPayload(fmt.Sprintf("worker %q not found", processID)),
		Cause:   registry.ErrWorkerNotFound,
	}
}

func workerDeadAPIError(processID string) *apiError {
	return &apiError{
		Status:  http.StatusConflict,
		Payload: errorPayload(fmt.Sprintf("worker %q is dead and cannot be updated", processID)),
		Cause:   registry.ErrWorkerDead,
	}
}
