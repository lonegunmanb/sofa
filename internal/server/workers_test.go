package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/third_party/wontonsched"
	"github.com/stretchr/testify/require"
)

// fakeWorkerLister is the consumer-owned test double for server.WorkerLister.
type fakeWorkerLister struct {
	mu    sync.Mutex
	resp  *registry.ListProcessesResp
	err   error
	reqs  []*registry.ListProcessesReq
	block chan struct{}
}

func (f *fakeWorkerLister) ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	block, err, resp := f.block, f.err, f.resp
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func workersFixture() *registry.ListProcessesResp {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return &registry.ListProcessesResp{
		Processes: []registry.ProcessRecord{
			{
				ProcessID:              "gpu-1",
				AppID:                  "sofa-worker",
				MaxConcurrency:         2,
				ActiveSlots:            1,
				Arch:                   "amd64",
				TotalMilliCPU:          8000,
				AllocatableMilliCPU:    8000,
				TotalMemoryBytes:       32 << 30,
				AllocatableMemoryBytes: 32 << 30,
				Attributes: map[string]string{
					"os":                    "linux",
					"arch":                  "amd64",
					"hostname":              "gpu-1-host",
					"ip":                    "10.0.0.11",
					"runtime":               "docker,podman",
					"cpu.nested_virt":       "true",
					"cpu.cores":             "8",
					"memory.total":          "34359738368",
					"meta.pool":             "gpu-ci",
					"env.SECRET_TOKEN":      "super-secret",
					"AWS_SECRET_ACCESS_KEY": "nope",
				},
				Devices: []wontonsched.NodeDeviceGroup{{
					Vendor:     "nvidia",
					Type:       "gpu",
					Model:      "A100",
					Attributes: map[string]string{"memory": "42949672960", "is_mig": "false"},
					Instances: []wontonsched.DeviceInstance{
						{ID: "GPU-aaaa", Healthy: true},
						{ID: "GPU-bbbb", Healthy: false, HealthDesc: "ecc error"},
					},
				}},
				AllowHostSandbox: true,
				Status:           registry.StatusHealthy,
			},
			{
				ProcessID:              "cpu-1",
				AppID:                  "sofa-worker",
				MaxConcurrency:         8,
				ActiveSlots:            2,
				Arch:                   "amd64",
				TotalMilliCPU:          16000,
				AllocatableMilliCPU:    16000,
				TotalMemoryBytes:       16 << 30,
				AllocatableMemoryBytes: 16 << 30,
				Attributes: map[string]string{
					"os":              "linux",
					"arch":            "amd64",
					"hostname":        "cpu-1-host",
					"runtime":         "docker",
					"cpu.nested_virt": "false",
				},
				Status: registry.StatusHealthy,
			},
			{
				ProcessID:              "dead-1",
				AppID:                  "sofa-worker",
				MaxConcurrency:         1,
				TotalMilliCPU:          4000,
				AllocatableMilliCPU:    4000,
				TotalMemoryBytes:       8 << 30,
				AllocatableMemoryBytes: 8 << 30,
				Attributes:             map[string]string{"os": "linux", "hostname": "dead-1-host"},
				Status:                 registry.StatusDead,
			},
		},
		// Deliberately returned out of order: the handler must impose the contract ordering.
		Leases: []registry.SlotLease{
			{
				LeaseID: "l-node", LeaseKey: "node-run-1", ProcessID: "cpu-1", AppID: "sofa-worker",
				OwnerActorType: "NodeActor", OwnerActorID: "node-1", RunID: "run-1", NodeAddr: "worker.build",
				MilliCPU: 1500, MemoryBytes: 1 << 30, AcquiredAt: base.Add(2 * time.Minute),
			},
			{
				LeaseID: "l-merge", LeaseKey: "merge-run-1", ProcessID: "cpu-1", AppID: "sofa-worker",
				OwnerActorType: "MergeActor", OwnerActorID: "merge-1", RunID: "run-1", NodeAddr: "worker.merge",
				MilliCPU: 2000, MemoryBytes: 2 << 30, AcquiredAt: base.Add(time.Minute),
			},
			{
				LeaseID: "l-gpu", LeaseKey: "node-run-9", ProcessID: "gpu-1", AppID: "sofa-worker",
				OwnerActorType: "NodeActor", OwnerActorID: "node-9", RunID: "run-9", NodeAddr: "worker.train",
				MilliCPU: 500, MemoryBytes: 4 << 30, DeviceIDs: []string{"GPU-aaaa"},
				AcquiredAt: base.Add(3 * time.Minute),
			},
			{
				LeaseID: "l-dead", LeaseKey: "node-run-dead", ProcessID: "dead-1", AppID: "sofa-worker",
				OwnerActorType: "NodeActor", OwnerActorID: "node-dead", RunID: "run-dead", NodeAddr: "worker.dead",
				MilliCPU: 999, MemoryBytes: 1 << 30, AcquiredAt: base,
			},
		},
		PendingQueue: []registry.PendingClaim{{
			LeaseKey:           "claim-run-3",
			OwnerActorType:     "NodeActor",
			OwnerActorID:       "node-3",
			RunID:              "run-3",
			NodeAddr:           "worker.train",
			MilliCPU:           8000,
			MemoryBytes:        4 << 30,
			RequestedDevices:   []wontonsched.RequestedDevice{{Name: "nvidia/gpu", Count: 2}},
			RequiredArch:       "amd64",
			RequireHostSandbox: true,
			RequestedAt:        base,
			LastAttemptAt:      base.Add(time.Minute),
			Attempts:           3,
			LastRejections:     registry.PlacementRejections{Constraint: 2, Device: 1, ActiveDrain: 1},
		}},
		ActiveDrain: &registry.DrainReservation{
			LeaseKey:         "drain-run-2",
			RunID:            "run-2",
			NodeAddr:         "worker.seed",
			TargetProcessID:  "cpu-1",
			MilliCPU:         4000,
			MemoryBytes:      2 << 30,
			RequestedDevices: []wontonsched.RequestedDevice{{Name: "nvidia/gpu", Count: 2}},
			ReservedAt:       base,
		},
	}
}

func getWorkers(t *testing.T, srv *server.Server, query, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/workers"+query, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, req)
	return rec
}

func decodeWorkers(t *testing.T, rec *httptest.ResponseRecorder) server.WorkersResponse {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	var resp server.WorkersResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return resp
}

func findWorker(t *testing.T, resp server.WorkersResponse, processID string) server.WorkerView {
	t.Helper()
	for _, w := range resp.Workers {
		if w.ProcessID == processID {
			return w
		}
	}
	t.Fatalf("worker %q not found in %+v", processID, resp.Workers)
	return server.WorkerView{}
}

func TestListWorkersSnapshot(t *testing.T) {
	srv, _, _ := newTestServer(t, func(c *server.Config) {
		c.Workers = &fakeWorkerLister{resp: workersFixture()}
	})

	resp := decodeWorkers(t, getWorkers(t, srv, "", "test-secret-token-123"))

	// DEAD is hidden by default, and the surviving workers are sorted by process_id.
	require.Len(t, resp.Workers, 2)
	require.Equal(t, "cpu-1", resp.Workers[0].ProcessID)
	require.Equal(t, "gpu-1", resp.Workers[1].ProcessID)

	cpu := findWorker(t, resp, "cpu-1")
	require.Equal(t, "sofa-worker", cpu.AppID)
	require.Equal(t, "HEALTHY", cpu.Status)
	require.False(t, cpu.AllowHostSandbox)
	require.Equal(t, int64(16000), cpu.Resources.AllocatableMilliCPU)
	require.Equal(t, int64(16000), cpu.Resources.TotalMilliCPU)
	require.Equal(t, int64(3500), cpu.Resources.UsedMilliCPU)
	require.Equal(t, uint64(16<<30), cpu.Resources.AllocatableMemoryBytes)
	require.Equal(t, uint64(3<<30), cpu.Resources.UsedMemoryBytes)
	require.Equal(t, 2, cpu.Resources.ActiveSlots)
	require.Equal(t, 8, cpu.Resources.MaxConcurrency)
	require.Empty(t, cpu.Devices)
	require.Equal(t, "cpu-1-host", cpu.Attributes["hostname"])
	require.Equal(t, "linux", cpu.Attributes["os"])

	// active_leases are sorted by acquired_at, not by lease key or input order.
	require.Len(t, cpu.ActiveLeases, 2)
	require.Equal(t, "merge-run-1", cpu.ActiveLeases[0].LeaseKey)
	require.Equal(t, "node-run-1", cpu.ActiveLeases[1].LeaseKey)
	require.Equal(t, "worker.merge", cpu.ActiveLeases[0].NodeAddr)
	require.Equal(t, int64(2000), cpu.ActiveLeases[0].MilliCPU)

	// The drain reservation attaches to exactly the target process.
	require.NotNil(t, cpu.ReservedForDrain)
	require.Equal(t, "drain-run-2", cpu.ReservedForDrain.LeaseKey)
	require.Equal(t, 2, cpu.ReservedForDrain.RequestedGPUCount)

	gpu := findWorker(t, resp, "gpu-1")
	require.True(t, gpu.AllowHostSandbox)
	require.Equal(t, int64(500), gpu.Resources.UsedMilliCPU)
	require.Nil(t, gpu.ReservedForDrain)
	require.Len(t, gpu.Devices, 2)

	healthy := gpu.Devices[0]
	require.Equal(t, "nvidia", healthy.Vendor)
	require.Equal(t, "gpu", healthy.Type)
	require.Equal(t, "A100", healthy.Model)
	require.Equal(t, "GPU-aaaa", healthy.ID)
	require.True(t, healthy.Healthy)
	require.False(t, healthy.IsMIG)
	require.Equal(t, uint64(42949672960), healthy.MemoryBytes)
	require.Equal(t, "node-run-9", healthy.LeasedByKey)
	require.Equal(t, "run-9", healthy.RunID)
	require.Equal(t, "worker.train", healthy.NodeAddr)

	unhealthy := gpu.Devices[1]
	require.Equal(t, "GPU-bbbb", unhealthy.ID)
	require.False(t, unhealthy.Healthy)
	require.Equal(t, "ecc error", unhealthy.HealthDesc)
	require.Empty(t, unhealthy.LeasedByKey)

	// attributes allow-list: ip + runtime + meta.* survive, credentials and unrelated keys do not.
	require.Equal(t, "docker,podman", gpu.Attributes["runtime"])
	require.Equal(t, "gpu-ci", gpu.Attributes["meta.pool"])
	require.Equal(t, "10.0.0.11", gpu.Attributes["ip"])
	for _, forbidden := range []string{"env.SECRET_TOKEN", "AWS_SECRET_ACCESS_KEY", "cpu.cores", "memory.total"} {
		require.NotContains(t, gpu.Attributes, forbidden)
	}

	// supported_runtimes is a sorted, de-duplicated, host-aware runtime set.
	require.Equal(t, []string{"docker", "host", "podman"}, gpu.SupportedRuntimes)
	require.True(t, gpu.NestedVirt)
	require.Equal(t, "true", gpu.Attributes["cpu.nested_virt"])

	require.Equal(t, []string{"docker"}, cpu.SupportedRuntimes)
	require.False(t, cpu.NestedVirt)
	require.Equal(t, "false", cpu.Attributes["cpu.nested_virt"])

	require.Equal(t, 1, resp.PendingQueueDepth)
	require.Len(t, resp.PendingClaims, 1)
	claim := resp.PendingClaims[0]
	require.Equal(t, "claim-run-3", claim.LeaseKey)
	require.Equal(t, "run-3", claim.RunID)
	require.Equal(t, 2, claim.RequestedGPUCount)
	require.Equal(t, "amd64", claim.RequiredArch)
	require.True(t, claim.RequireHostSandbox)
	require.Equal(t, 3, claim.Attempts)
	require.Equal(t, server.PlacementRejectionsView{Constraint: 2, Device: 1, ActiveDrain: 1}, claim.LastRejections)

	require.NotNil(t, resp.ActiveDrain)
	require.Equal(t, "cpu-1", resp.ActiveDrain.TargetProcessID)
	require.Equal(t, "drain-run-2", resp.ActiveDrain.LeaseKey)
	require.Equal(t, 2, resp.ActiveDrain.RequestedGPUCount)
}

func TestListWorkersDeadFiltering(t *testing.T) {
	srv, _, _ := newTestServer(t, func(c *server.Config) {
		c.Workers = &fakeWorkerLister{resp: workersFixture()}
	})

	def := decodeWorkers(t, getWorkers(t, srv, "", "test-secret-token-123"))
	for _, w := range def.Workers {
		require.NotEqual(t, "DEAD", w.Status)
		require.NotEqual(t, "dead-1", w.ProcessID)
	}

	all := decodeWorkers(t, getWorkers(t, srv, "?include_dead=true", "test-secret-token-123"))
	require.Len(t, all.Workers, 3)
	require.Equal(t, []string{"cpu-1", "dead-1", "gpu-1"}, []string{
		all.Workers[0].ProcessID, all.Workers[1].ProcessID, all.Workers[2].ProcessID,
	})
	require.Equal(t, "DEAD", all.Workers[1].Status)

	// A record without any runtime attribute advertises an empty, non-nil slice so the raw
	// JSON carries `[]` and never `null`.
	dead := findWorker(t, all, "dead-1")
	require.NotNil(t, dead.SupportedRuntimes)
	require.Empty(t, dead.SupportedRuntimes)
	require.False(t, dead.NestedVirt)

	rec := getWorkers(t, srv, "?include_dead=true", "test-secret-token-123")
	require.Contains(t, rec.Body.String(), `"supported_runtimes":[]`)
	require.NotContains(t, rec.Body.String(), `"supported_runtimes":null`)

	// `1` is accepted as true, `false`/garbage as false.
	require.Len(t, decodeWorkers(t, getWorkers(t, srv, "?include_dead=1", "test-secret-token-123")).Workers, 3)
	require.Len(t, decodeWorkers(t, getWorkers(t, srv, "?include_dead=false", "test-secret-token-123")).Workers, 2)
}

func TestListWorkersUnauthorized(t *testing.T) {
	srv, _, _ := newTestServer(t, func(c *server.Config) {
		c.Workers = &fakeWorkerLister{resp: workersFixture()}
	})

	rec := getWorkers(t, srv, "", "")
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.JSONEq(t, `{"error":"unauthorized"}`, rec.Body.String())

	rec = getWorkers(t, srv, "", "wrong-token")
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestListWorkersRegistryUnconfigured(t *testing.T) {
	srv, _, _ := newTestServer(t, nil)

	rec := getWorkers(t, srv, "", "test-secret-token-123")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	var body map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Contains(t, body["error"], "not configured")
}

func TestListWorkersRegistryError(t *testing.T) {
	srv, _, _ := newTestServer(t, func(c *server.Config) {
		c.Workers = &fakeWorkerLister{err: errors.New("actor unreachable")}
	})

	rec := getWorkers(t, srv, "", "test-secret-token-123")
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Contains(t, rec.Body.String(), "actor unreachable")
}

func TestListWorkersEmptyFleet(t *testing.T) {
	srv, _, _ := newTestServer(t, func(c *server.Config) {
		c.Workers = &fakeWorkerLister{resp: &registry.ListProcessesResp{}}
	})

	rec := getWorkers(t, srv, "", "test-secret-token-123")
	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, `{
		"workers": [],
		"pending_queue_depth": 0,
		"pending_claims": []
	}`, rec.Body.String())
}
