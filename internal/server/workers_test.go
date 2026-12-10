package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/spec"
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
					"kata.driver":           "docker,nerdctl",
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
				// Deliberately unsorted: the view contract requires ascending order.
				Taints: []string{"upgrading", "canary"},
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
			LastRejections:     registry.PlacementRejections{Constraint: 2, Device: 1, ActiveDrain: 1, Tainted: 4},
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
	require.Equal(t, "docker,nerdctl", gpu.Attributes["kata.driver"])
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
	require.Equal(t, server.PlacementRejectionsView{Constraint: 2, Device: 1, ActiveDrain: 1, Tainted: 4}, claim.LastRejections)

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

// --------------------------------------------------------------------------- slice 148

// mutableWorkerRegistry is a stateful stand-in for the ProcessRegistryActor boundary. It satisfies
// both WorkerLister and WorkerTaintUpdater so the write handlers can be driven without Dapr.
type mutableWorkerRegistry struct {
	mu        sync.Mutex
	processes map[string]registry.ProcessRecord
	updates   int
	listErr   error
	updateErr error
}

func newMutableWorkerRegistry(records ...registry.ProcessRecord) *mutableWorkerRegistry {
	m := &mutableWorkerRegistry{processes: make(map[string]registry.ProcessRecord, len(records))}
	for _, record := range records {
		m.processes[record.ProcessID] = record
	}
	return m
}

func (m *mutableWorkerRegistry) ListProcesses(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.listErr != nil {
		return nil, m.listErr
	}
	resp := &registry.ListProcessesResp{}
	for _, record := range m.processes {
		record.Taints = append([]string{}, record.Taints...)
		resp.Processes = append(resp.Processes, record)
	}
	return resp, nil
}

func (m *mutableWorkerRegistry) UpdateTaints(_ context.Context, req *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updates++
	if m.updateErr != nil {
		return nil, m.updateErr
	}
	record, ok := m.processes[req.ProcessID]
	if !ok {
		return nil, registry.ErrWorkerNotFound
	}
	if record.Status == registry.StatusDead {
		return nil, registry.ErrWorkerDead
	}
	previous := append([]string{}, record.Taints...)
	next := append([]string{}, req.Taints...)
	if req.Mode != registry.TaintUpdateModeSet {
		next = append([]string{}, previous...)
	}
	next = append(next, req.Add...)
	remove := make(map[string]struct{}, len(req.Remove))
	for _, token := range req.Remove {
		remove[token] = struct{}{}
	}
	kept := next[:0]
	for _, token := range next {
		if _, dropped := remove[token]; !dropped {
			kept = append(kept, token)
		}
	}
	normalized, err := spec.NormalizeTaintSet(kept)
	if err != nil {
		return nil, err
	}
	record.Taints = normalized
	m.processes[req.ProcessID] = record
	return &registry.UpdateTaintsResp{
		ProcessID: req.ProcessID,
		Taints:    append([]string{}, normalized...),
		Tainted:   len(normalized) > 0,
		Updated:   true,
	}, nil
}

func workerTaintFixture() []registry.ProcessRecord {
	return []registry.ProcessRecord{
		{
			ProcessID:      "gpu-1",
			AppID:          "sofa-worker",
			Status:         registry.StatusHealthy,
			MaxConcurrency: 4,
			ActiveSlots:    1,
		},
		{
			ProcessID:      "idle-1",
			AppID:          "sofa-worker",
			Status:         registry.StatusHealthy,
			MaxConcurrency: 8,
			ActiveSlots:    0,
			Taints:         []string{"upgrading"},
		},
		{
			ProcessID:      "dead-1",
			AppID:          "sofa-worker",
			Status:         registry.StatusDead,
			MaxConcurrency: 1,
		},
	}
}

func doWorkerRequest(t *testing.T, srv *server.Server, method, path, body, token, origin string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, req)
	return rec
}

func decodeWorkerTaints(t *testing.T, rec *httptest.ResponseRecorder) server.WorkerTaintsResponse {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp server.WorkerTaintsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.Taints)
	return resp
}

func TestListWorkersTaintsProjection(t *testing.T) {
	srv, _, _ := newTestServer(t, func(c *server.Config) {
		c.Workers = &fakeWorkerLister{resp: workersFixture()}
	})

	rec := getWorkers(t, srv, "", "test-secret-token-123")
	require.Equal(t, http.StatusOK, rec.Code)

	var payload struct {
		Workers []map[string]json.RawMessage `json:"workers"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))

	byID := map[string]map[string]json.RawMessage{}
	for _, worker := range payload.Workers {
		var id string
		require.NoError(t, json.Unmarshal(worker["process_id"], &id))
		byID[id] = worker
	}

	require.Equal(t, `["canary","upgrading"]`, string(byID["gpu-1"]["taints"]),
		"taints must be normalized ascending")
	require.Equal(t, "[]", string(byID["cpu-1"]["taints"]),
		"an untainted worker must serialize taints as [] rather than null")
}

func TestPutWorkerTaints(t *testing.T) {
	registryFake := newMutableWorkerRegistry(workerTaintFixture()...)
	srv, _, _ := newTestServer(t, func(c *server.Config) {
		c.Workers = registryFake
	})
	const path = "/api/v1/workers/gpu-1/taints"

	t.Run("replace on a busy worker", func(t *testing.T) {
		resp := decodeWorkerTaints(t, doWorkerRequest(t, srv, http.MethodPut, path,
			`{"taints":["upgrading"]}`, "test-secret-token-123", ""))
		require.Equal(t, "gpu-1", resp.ProcessID)
		require.Equal(t, "HEALTHY", resp.Status)
		require.Equal(t, []string{"upgrading"}, resp.Taints)
		require.Empty(t, resp.PreviousTaints)
		require.Equal(t, 1, resp.ActiveSlots)
		require.Equal(t, 4, resp.MaxConcurrency)
		require.False(t, resp.Drained, "a busy worker is not drained even when tainted")
	})

	t.Run("an idle worker is drained once tainted", func(t *testing.T) {
		resp := decodeWorkerTaints(t, doWorkerRequest(t, srv, http.MethodPut,
			"/api/v1/workers/idle-1/taints", `{"taints":["canary"]}`, "test-secret-token-123", ""))
		require.Equal(t, []string{"canary"}, resp.Taints)
		require.Equal(t, []string{"upgrading"}, resp.PreviousTaints)
		require.True(t, resp.Drained)
	})

	t.Run("emptying the set clears the taints", func(t *testing.T) {
		resp := decodeWorkerTaints(t, doWorkerRequest(t, srv, http.MethodPut,
			"/api/v1/workers/idle-1/taints", `{"taints":[]}`, "test-secret-token-123", ""))
		require.NotNil(t, resp.Taints)
		require.Empty(t, resp.Taints)
		require.Equal(t, []string{"canary"}, resp.PreviousTaints)
		require.False(t, resp.Drained)
	})

	for name, body := range map[string]string{
		"missing taints field": `{}`,
		"null taints":          `{"taints":null}`,
		"invalid token":        `{"taints":["bad taint"]}`,
		"unknown field":        `{"taints":["ok"],"extra":1}`,
		"malformed json":       `{`,
	} {
		t.Run(name, func(t *testing.T) {
			rec := doWorkerRequest(t, srv, http.MethodPut, path, body, "test-secret-token-123", "")
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		})
	}

	t.Run("more than the 64-token limit", func(t *testing.T) {
		tokens := make([]string, 0, 65)
		for i := 0; i < 65; i++ {
			tokens = append(tokens, fmt.Sprintf("t%d", i))
		}
		body, err := json.Marshal(map[string][]string{"taints": tokens})
		require.NoError(t, err)
		rec := doWorkerRequest(t, srv, http.MethodPut, path, string(body), "test-secret-token-123", "")
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})

	t.Run("unknown worker", func(t *testing.T) {
		rec := doWorkerRequest(t, srv, http.MethodPut, "/api/v1/workers/ghost/taints",
			`{"taints":["x"]}`, "test-secret-token-123", "")
		require.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("dead worker", func(t *testing.T) {
		rec := doWorkerRequest(t, srv, http.MethodPut, "/api/v1/workers/dead-1/taints",
			`{"taints":["x"]}`, "test-secret-token-123", "")
		require.Equal(t, http.StatusConflict, rec.Code)
	})

	t.Run("auth and origin gates", func(t *testing.T) {
		require.Equal(t, http.StatusUnauthorized,
			doWorkerRequest(t, srv, http.MethodPut, path, `{"taints":["x"]}`, "", "").Code)
		require.Equal(t, http.StatusForbidden,
			doWorkerRequest(t, srv, http.MethodPut, path, `{"taints":["x"]}`, "test-secret-token-123",
				"https://evil.example").Code)
	})
}

func TestPatchWorkerTaints(t *testing.T) {
	registryFake := newMutableWorkerRegistry(workerTaintFixture()...)
	srv, _, _ := newTestServer(t, func(c *server.Config) {
		c.Workers = registryFake
	})
	path := "/api/v1/workers/idle-1/taints"

	merged := decodeWorkerTaints(t, doWorkerRequest(t, srv, http.MethodPatch, path,
		`{"add":["b","a"],"remove":["upgrading"]}`, "test-secret-token-123", ""))
	require.Equal(t, []string{"a", "b"}, merged.Taints)
	require.Equal(t, []string{"upgrading"}, merged.PreviousTaints)

	before := registryFake.updates
	noop := decodeWorkerTaints(t, doWorkerRequest(t, srv, http.MethodPatch, path, `{}`,
		"test-secret-token-123", ""))
	require.Equal(t, []string{"a", "b"}, noop.Taints)
	require.Equal(t, before, registryFake.updates, "an empty patch must not call UpdateTaints")

	for name, body := range map[string]string{
		"add and remove the same token": `{"add":["a"],"remove":["a"]}`,
		"invalid token":                 `{"add":["bad taint"]}`,
		"unknown field":                 `{"taints":["x"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			rec := doWorkerRequest(t, srv, http.MethodPatch, path, body, "test-secret-token-123", "")
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		})
	}

	require.Equal(t, http.StatusNotFound, doWorkerRequest(t, srv, http.MethodPatch,
		"/api/v1/workers/ghost/taints", `{"add":["a"]}`, "test-secret-token-123", "").Code)
	require.Equal(t, http.StatusConflict, doWorkerRequest(t, srv, http.MethodPatch,
		"/api/v1/workers/dead-1/taints", `{"add":["a"]}`, "test-secret-token-123", "").Code)
	require.Equal(t, http.StatusUnauthorized, doWorkerRequest(t, srv, http.MethodPatch,
		path, `{"add":["a"]}`, "", "").Code)
	require.Equal(t, http.StatusForbidden, doWorkerRequest(t, srv, http.MethodPatch,
		path, `{"add":["a"]}`, "test-secret-token-123", "https://evil.example").Code)
}

func TestWorkerTaintsWriteBoundaryUnavailable(t *testing.T) {
	t.Run("registry not configured", func(t *testing.T) {
		srv, _, _ := newTestServer(t, nil)
		rec := doWorkerRequest(t, srv, http.MethodPut, "/api/v1/workers/gpu-1/taints",
			`{"taints":["x"]}`, "test-secret-token-123", "")
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("read-only lister", func(t *testing.T) {
		srv, _, _ := newTestServer(t, func(c *server.Config) {
			c.Workers = &fakeWorkerLister{resp: workersFixture()}
		})
		rec := doWorkerRequest(t, srv, http.MethodPut, "/api/v1/workers/gpu-1/taints",
			`{"taints":["x"]}`, "test-secret-token-123", "")
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})
}
