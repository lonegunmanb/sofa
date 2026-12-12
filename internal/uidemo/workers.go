package uidemo

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
)

// DemoWorkers implements server.WorkerLister and server.WorkerTaintUpdater with a realistic
// heterogeneous cluster snapshot whose taint sets can be mutated from the dashboard.
type DemoWorkers struct {
	now func() time.Time

	mu     sync.Mutex
	taints map[string][]string
}

// NewDemoWorkers returns a WorkerLister seeded with CPU, GPU/MIG, draining, and pending-claim fixtures.
func NewDemoWorkers(now func() time.Time) *DemoWorkers {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &DemoWorkers{
		now: now,
		// One worker starts tainted so the dashboard can demonstrate the taint pills, the
		// placement-rejection funnel and the clear-taint action without any setup.
		taints: map[string][]string{
			"worker-gpu-h100-01": {"canary"},
		},
	}
}

// UpdateTaints mirrors the ProcessRegistryActor domain semantics for the in-memory demo fleet.
func (w *DemoWorkers) UpdateTaints(_ context.Context, req *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error) {
	if req == nil {
		return nil, errors.New("uidemo: update taints request is nil")
	}
	processID := strings.TrimSpace(req.ProcessID)
	if processID == "" {
		return nil, errors.New("uidemo: process_id is required for a taint update")
	}
	if !isDemoWorker(processID) {
		return nil, registry.ErrWorkerNotFound
	}
	mode := req.Mode
	if mode == "" {
		mode = registry.TaintUpdateModeSet
	}
	switch mode {
	case registry.TaintUpdateModeSet, registry.TaintUpdateModeAdd, registry.TaintUpdateModeRemove:
	default:
		return nil, errors.New("uidemo: taint update mode must be set, add or remove")
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	previous := append([]string{}, w.taints[processID]...)
	next := append([]string{}, req.Taints...)
	if mode != registry.TaintUpdateModeSet {
		next = append([]string{}, previous...)
	}
	next = append(next, req.Add...)
	if len(req.Remove) > 0 {
		kept := next[:0]
		for _, token := range next {
			drop := false
			for _, removed := range req.Remove {
				if token == removed {
					drop = true
					break
				}
			}
			if !drop {
				kept = append(kept, token)
			}
		}
		next = kept
	}
	normalized, err := spec.NormalizeTaintSet(next)
	if err != nil {
		return nil, err
	}
	w.taints[processID] = normalized
	taints := append([]string{}, normalized...)
	return &registry.UpdateTaintsResp{
		ProcessID: processID,
		Taints:    taints,
		Tainted:   len(taints) > 0,
		Updated:   !sameDemoTaints(previous, taints),
	}, nil
}

func isDemoWorker(processID string) bool {
	switch processID {
	case "worker-gpu-h100-01", "worker-cpu-build-02", "worker-arm64-mac-03":
		return true
	default:
		return false
	}
}

func sameDemoTaints(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (w *DemoWorkers) ListProcesses(_ context.Context, _ *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	now := w.now()
	gpuNode := demoGPUProcessRecord(now)
	cpuNode := demoCPUProcessRecord(now)
	suspectNode := demoSuspectProcessRecord(now)
	leases := demoSlotLeases(now, gpuNode, cpuNode, suspectNode)
	activeDrain := demoActiveDrain(now, gpuNode)
	pendingQueue := demoPendingClaims(now, activeDrain)

	resp := &registry.ListProcessesResp{
		Processes:    []registry.ProcessRecord{gpuNode, cpuNode, suspectNode},
		Leases:       leases,
		PendingQueue: pendingQueue,
		ActiveDrain:  activeDrain,
	}
	w.mu.Lock()
	for i := range resp.Processes {
		if tokens, ok := w.taints[resp.Processes[i].ProcessID]; ok {
			resp.Processes[i].Taints = append([]string{}, tokens...)
		}
	}
	w.mu.Unlock()
	return resp, nil
}

const demoGiB = uint64(1 << 30)

func demoGPUProcessRecord(now time.Time) registry.ProcessRecord {
	return registry.ProcessRecord{
		ProcessID:              "worker-gpu-h100-01",
		AppID:                  "sofa-worker-gpu-01",
		MaxConcurrency:         8,
		ActiveSlots:            3,
		Arch:                   "linux/amd64",
		TotalMilliCPU:          64000,
		AllocatableMilliCPU:    60000,
		TotalMemoryBytes:       256 * demoGiB,
		AllocatableMemoryBytes: 240 * demoGiB,
		Attributes: map[string]string{
			"os":              "linux",
			"arch":            "amd64",
			"hostname":        "gpu-h100-01",
			"ip":              "10.24.8.11",
			"runtime":         "docker,katacontainer,nerdctl,podman",
			"cpu.nested_virt": "true",
			"meta.region":     "us-west-2",
			"meta.pool":       "gpu-inference",
		},
		Devices: []wontonsched.NodeDeviceGroup{
			{
				Vendor:     "nvidia",
				Type:       "gpu",
				Model:      "NVIDIA H100 80GB HBM3",
				Attributes: map[string]string{"memory_mb": "81920"},
				Instances: []wontonsched.DeviceInstance{
					{ID: "GPU-9f41a2b0-h100-0", Healthy: true},
					{ID: "GPU-9f41a2b0-h100-1", Healthy: true},
					{ID: "GPU-9f41a2b0-h100-2", Healthy: false, HealthDesc: "ECC uncorrectable page retirement"},
				},
			},
			{
				Vendor:     "nvidia",
				Type:       "gpu",
				Model:      "MIG 3g.40gb",
				Attributes: map[string]string{"memory_mb": "40960", "mig": "true"},
				Instances: []wontonsched.DeviceInstance{
					{ID: "MIG-40gb-slice-0", Healthy: true},
					{ID: "MIG-40gb-slice-1", Healthy: true},
				},
			},
		},
		AllowHostSandbox: false,
		Status:           registry.StatusHealthy,
		RegisteredAt:     now.Add(-6 * time.Hour),
		LastHeartbeatAt:  now.Add(-2 * time.Second),
	}
}

func demoCPUProcessRecord(now time.Time) registry.ProcessRecord {
	return registry.ProcessRecord{
		ProcessID:              "worker-cpu-build-02",
		AppID:                  "sofa-worker-cpu-02",
		MaxConcurrency:         12,
		ActiveSlots:            4,
		Arch:                   "linux/amd64",
		TotalMilliCPU:          32000,
		AllocatableMilliCPU:    30000,
		TotalMemoryBytes:       64 * demoGiB,
		AllocatableMemoryBytes: 60 * demoGiB,
		Attributes: map[string]string{
			"os":              "linux",
			"arch":            "amd64",
			"hostname":        "cpu-build-02",
			"ip":              "10.24.8.22",
			"runtime":         "docker,host,nerdctl,podman",
			"cpu.nested_virt": "false",
			"meta.region":     "us-west-2",
			"meta.pool":       "general-ci",
		},
		AllowHostSandbox: true,
		Status:           registry.StatusHealthy,
		RegisteredAt:     now.Add(-14 * time.Hour),
		LastHeartbeatAt:  now.Add(-1 * time.Second),
	}
}

func demoSuspectProcessRecord(now time.Time) registry.ProcessRecord {
	return registry.ProcessRecord{
		ProcessID:              "worker-arm64-mac-03",
		AppID:                  "sofa-worker-mac-03",
		MaxConcurrency:         4,
		ActiveSlots:            1,
		Arch:                   "darwin/arm64",
		TotalMilliCPU:          12000,
		AllocatableMilliCPU:    10000,
		TotalMemoryBytes:       36 * demoGiB,
		AllocatableMemoryBytes: 32 * demoGiB,
		Attributes: map[string]string{
			"os":              "darwin",
			"arch":            "arm64",
			"hostname":        "arm64-mac-03",
			"ip":              "10.24.9.45",
			"runtime":         "host,podman",
			"cpu.nested_virt": "false",
			"meta.region":     "office-lab",
			"meta.pool":       "apple-silicon",
		},
		Devices: []wontonsched.NodeDeviceGroup{
			{
				Vendor:     "apple",
				Type:       "gpu",
				Model:      "Apple M3 Max 40-Core",
				Attributes: map[string]string{"memory_mb": "24576"},
				Instances: []wontonsched.DeviceInstance{
					{ID: "APPLE-M3MAX-0", Healthy: true},
				},
			},
		},
		AllowHostSandbox:    true,
		Status:              registry.StatusSuspect,
		RegisteredAt:        now.Add(-3 * time.Hour),
		LastHeartbeatAt:     now.Add(-18 * time.Second),
		ConsecutiveFailures: 2,
		LastProbeError:      "context deadline exceeded (ping timeout 2s)",
	}
}

func demoSlotLeases(now time.Time, gpuNode, cpuNode, suspectNode registry.ProcessRecord) []registry.SlotLease {
	return []registry.SlotLease{
		{
			LeaseID:     "lease-001",
			LeaseKey:    RunIDInteractive + "|" + InteractiveRunningNode + "|2",
			ProcessID:   gpuNode.ProcessID,
			AppID:       gpuNode.AppID,
			RunID:       RunIDInteractive,
			NodeAddr:    InteractiveRunningNode,
			MilliCPU:    8000,
			MemoryBytes: 32 * demoGiB,
			DeviceIDs:   []string{"GPU-9f41a2b0-h100-0"},
			AcquiredAt:  now.Add(-4 * time.Minute),
		},
		{
			LeaseID:     "lease-002",
			LeaseKey:    RunIDComplex + "|module.backend.worker.api_service|2",
			ProcessID:   gpuNode.ProcessID,
			AppID:       gpuNode.AppID,
			RunID:       RunIDComplex,
			NodeAddr:    "module.backend.worker.api_service",
			MilliCPU:    6000,
			MemoryBytes: 16 * demoGiB,
			DeviceIDs:   []string{"MIG-40gb-slice-0"},
			AcquiredAt:  now.Add(-9 * time.Minute),
		},
		{
			LeaseID:     "lease-003",
			LeaseKey:    RunIDScale + "|dynamic_worker.compile_shards[\"shard-09\"]|1",
			ProcessID:   cpuNode.ProcessID,
			AppID:       cpuNode.AppID,
			RunID:       RunIDScale,
			NodeAddr:    `dynamic_worker.compile_shards["shard-09"]`,
			MilliCPU:    4000,
			MemoryBytes: 8 * demoGiB,
			AcquiredAt:  now.Add(-2 * time.Minute),
		},
		{
			LeaseID:     "lease-004",
			LeaseKey:    RunIDDiverged + "|worker.verify_override_patch|1",
			ProcessID:   suspectNode.ProcessID,
			AppID:       suspectNode.AppID,
			RunID:       RunIDDiverged,
			NodeAddr:    "worker.verify_override_patch",
			MilliCPU:    4000,
			MemoryBytes: 8 * demoGiB,
			DeviceIDs:   []string{"APPLE-M3MAX-0"},
			AcquiredAt:  now.Add(-6 * time.Minute),
		},
	}
}

func demoActiveDrain(now time.Time, gpuNode registry.ProcessRecord) *registry.DrainReservation {
	return &registry.DrainReservation{
		LeaseKey:        RunIDComplex + "|worker.train_eval_benchmark|1",
		RunID:           RunIDComplex,
		NodeAddr:        "worker.train_eval_benchmark",
		TargetProcessID: gpuNode.ProcessID,
		MilliCPU:        16000,
		MemoryBytes:     96 * demoGiB,
		RequestedDevices: []wontonsched.RequestedDevice{
			{Name: "nvidia/gpu", Count: 2},
		},
		ReservedAt: now.Add(-12 * time.Second),
	}
}

func demoPendingClaims(now time.Time, activeDrain *registry.DrainReservation) []registry.PendingClaim {
	return []registry.PendingClaim{
		{
			LeaseKey:       activeDrain.LeaseKey,
			OwnerActorType: "NodeActor",
			OwnerActorID:   "na-demo-train",
			RunID:          RunIDComplex,
			NodeAddr:       "worker.train_eval_benchmark",
			MilliCPU:       16000,
			MemoryBytes:    96 * demoGiB,
			RequestedDevices: []wontonsched.RequestedDevice{
				{Name: "nvidia/gpu", Count: 2},
			},
			RequiredArch:  "linux/amd64",
			RequestedAt:   now.Add(-24 * time.Second),
			LastAttemptAt: now.Add(-2 * time.Second),
			Attempts:      6,
			LastRejections: registry.PlacementRejections{
				UnhealthyOrDead: 1,
				Device:          1,
				CPUMemory:       1,
			},
		},
		{
			LeaseKey:           RunIDScale + "|worker.host_native_benchmark|1",
			OwnerActorType:     "NodeActor",
			OwnerActorID:       "na-demo-host",
			RunID:              RunIDScale,
			NodeAddr:           "worker.host_native_benchmark",
			MilliCPU:           8000,
			MemoryBytes:        16 * demoGiB,
			RequiredArch:       "linux/amd64",
			RequireHostSandbox: true,
			RequestedAt:        now.Add(-9 * time.Second),
			LastAttemptAt:      now.Add(-1 * time.Second),
			Attempts:           3,
			LastRejections: registry.PlacementRejections{
				HostDisabled: 1,
				ActiveDrain:  1,
			},
		},
	}
}
