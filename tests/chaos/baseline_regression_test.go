//go:build chaos

package chaos

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/tests/chaos/composeutil"
)

const (
	chaosRegistryActorType = "ProcessRegistryActor"
	chaosRegistryActorID   = "global"
	gpuFaultMarkerPath     = "/tmp/gpu-fault"
	fastClockSwitchEnv     = "SOFA_CHAOS_FAST_CLOCK"

	chaosWorkloadMilliCPU = 100
	chaosWorkloadMemory   = 128 << 20
)

// chaosWorkersPayload is the subset of GET /api/v1/workers the baseline gate needs.
type chaosWorkersPayload struct {
	Workers           []chaosWorkerRow    `json:"workers"`
	PendingQueueDepth int                 `json:"pending_queue_depth"`
	PendingClaims     []chaosPendingClaim `json:"pending_claims"`
}

type chaosPendingClaim struct {
	LeaseKey string `json:"lease_key"`
}

type chaosWorkerRow struct {
	ProcessID    string           `json:"process_id"`
	AppID        string           `json:"app_id"`
	Status       string           `json:"status"`
	Resources    chaosResources   `json:"resources"`
	ActiveLeases []chaosLeaseRow  `json:"active_leases"`
	Devices      []chaosDeviceRow `json:"devices"`
}

// UnmarshalJSON accepts both the nib server shape (flat resources counters and
// devices[].instances[]) and the sofa control-plane shape (nested resources and
// flat per-instance devices[]).
func (row *chaosWorkerRow) UnmarshalJSON(data []byte) error {
	var wire struct {
		ProcessID      string              `json:"process_id"`
		AppID          string              `json:"app_id"`
		Status         string              `json:"status"`
		ActiveSlots    int                 `json:"active_slots"`
		MaxConcurrency int                 `json:"max_concurrency"`
		UsedMilliCPU   int64               `json:"used_milli_cpu"`
		Resources      *chaosResources     `json:"resources"`
		ActiveLeases   []chaosLeaseRow     `json:"active_leases"`
		Devices        []chaosDeviceRecord `json:"devices"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	row.ProcessID = wire.ProcessID
	row.AppID = wire.AppID
	row.Status = wire.Status
	row.ActiveLeases = wire.ActiveLeases
	if wire.Resources != nil {
		row.Resources = *wire.Resources
	} else {
		row.Resources = chaosResources{
			ActiveSlots:    wire.ActiveSlots,
			MaxConcurrency: wire.MaxConcurrency,
			UsedMilliCPU:   wire.UsedMilliCPU,
		}
	}
	row.Devices = make([]chaosDeviceRow, 0, len(wire.Devices))
	for _, device := range wire.Devices {
		if len(device.Instances) == 0 {
			row.Devices = append(row.Devices, chaosDeviceRow{
				Vendor:     device.Vendor,
				Type:       device.Type,
				ID:         device.ID,
				Healthy:    device.Healthy,
				HealthDesc: device.HealthDesc,
			})
			continue
		}
		for _, instance := range device.Instances {
			row.Devices = append(row.Devices, chaosDeviceRow{
				Vendor:     device.Vendor,
				Type:       device.Type,
				ID:         instance.ID,
				Healthy:    instance.Healthy,
				HealthDesc: instance.HealthDesc,
			})
		}
	}
	return nil
}

type chaosResources struct {
	ActiveSlots    int   `json:"active_slots"`
	MaxConcurrency int   `json:"max_concurrency"`
	UsedMilliCPU   int64 `json:"used_milli_cpu"`
}

type chaosDeviceRecord struct {
	Vendor     string                `json:"vendor"`
	Type       string                `json:"type"`
	ID         string                `json:"id"`
	Healthy    bool                  `json:"healthy"`
	HealthDesc string                `json:"health_desc"`
	Instances  []chaosDeviceInstance `json:"instances"`
}

type chaosDeviceInstance struct {
	ID         string `json:"id"`
	Healthy    bool   `json:"healthy"`
	HealthDesc string `json:"health_desc"`
}

type chaosLeaseRow struct {
	LeaseKey  string   `json:"lease_key"`
	DeviceIDs []string `json:"device_ids"`
}

type chaosDeviceRow struct {
	Vendor     string `json:"vendor"`
	Type       string `json:"type"`
	ID         string `json:"id"`
	Healthy    bool   `json:"healthy"`
	HealthDesc string `json:"health_desc"`
}

func chaosCPAPI() string { return envOr("SOFA_CHAOS_CP_API", defaultCPAPI) }

func chaosCPDaprHTTP() string { return envOr("SOFA_CHAOS_CP_DAPR_HTTP", defaultCPDaprHTTP) }

// daprActorPost performs one Dapr actor HTTP invocation and returns the raw status and body.
// Discovery, placement and app-token injection stay Dapr's job; the test never talks to the app
// directly, so it exercises the same admission path as a real legacy NodeActor.
func daprActorPost(ctx context.Context, actorType, actorID, method string, payload any) (int, []byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, fmt.Errorf("encode %s request: %w", method, err)
	}
	endpoint := strings.TrimRight(chaosCPDaprHTTP(), "/") +
		"/v1.0/actors/" + url.PathEscape(actorType) + "/" + url.PathEscape(actorID) +
		"/method/" + url.PathEscape(method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, fmt.Errorf("build %s request: %w", method, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("dapr actor %s/%s %s: %w", actorType, actorID, method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if readErr != nil {
		return resp.StatusCode, nil, fmt.Errorf("read %s response: %w", method, readErr)
	}
	return resp.StatusCode, raw, nil
}

func mustActorRPC(t *testing.T, ctx context.Context, actorType, actorID, method string, in, out any) {
	t.Helper()
	status, raw, err := daprActorPost(ctx, actorType, actorID, method, in)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	if status < 200 || status >= 300 {
		t.Fatalf("%s: status %d: %s", method, status, strings.TrimSpace(string(raw)))
	}
	if out == nil {
		return
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("%s: decode response: %v (%s)", method, err, raw)
	}
}

func claimChaosSlot(ctx context.Context, key string, devices []wontonsched.RequestedDevice) (*registry.ClaimSlotResp, error) {
	req := &registry.ClaimSlotReq{
		LeaseKey:         key,
		OwnerActorType:   "ChaosTest",
		OwnerActorID:     key,
		RunID:            "chaos-slice195",
		NodeAddr:         key,
		MilliCPU:         chaosWorkloadMilliCPU,
		MemoryBytes:      chaosWorkloadMemory,
		RequestedDevices: devices,
	}
	status, raw, err := daprActorPost(ctx, chaosRegistryActorType, chaosRegistryActorID, "ClaimSlot", req)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("ClaimSlot %s: status %d: %s", key, status, strings.TrimSpace(string(raw)))
	}
	var resp registry.ClaimSlotResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("ClaimSlot %s: decode: %w", key, err)
	}
	return &resp, nil
}

func releaseChaosSlot(ctx context.Context, key string) (bool, error) {
	status, raw, err := daprActorPost(ctx, chaosRegistryActorType, chaosRegistryActorID,
		"ReleaseSlot", &registry.ReleaseSlotReq{LeaseKey: key})
	if err != nil {
		return false, err
	}
	if status < 200 || status >= 300 {
		return false, fmt.Errorf("ReleaseSlot %s: status %d: %s", key, status, strings.TrimSpace(string(raw)))
	}
	var resp registry.ReleaseSlotResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return false, fmt.Errorf("ReleaseSlot %s: decode: %w", key, err)
	}
	return resp.Released, nil
}

func fetchChaosWorkers(ctx context.Context) (*chaosWorkersPayload, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(chaosCPAPI(), "/")+"/api/v1/workers", nil)
	if err != nil {
		return nil, fmt.Errorf("build workers request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+envOr("SOFA_CHAOS_API_TOKEN", "chaos-api-token"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("workers API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read workers API: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("workers API status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var payload chaosWorkersPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode workers API: %w", err)
	}
	return &payload, nil
}

func workerRowsForApp(rows []chaosWorkerRow, appID string) []chaosWorkerRow {
	out := make([]chaosWorkerRow, 0, 2)
	for _, row := range rows {
		if row.AppID == appID {
			out = append(out, row)
		}
	}
	return out
}

func healthyRows(rows []chaosWorkerRow) []chaosWorkerRow {
	out := make([]chaosWorkerRow, 0, len(rows))
	for _, row := range rows {
		if row.Status == "HEALTHY" {
			out = append(out, row)
		}
	}
	return out
}

func singleHealthyRow(rows []chaosWorkerRow) (chaosWorkerRow, bool) {
	healthy := healthyRows(rows)
	if len(healthy) != 1 {
		return chaosWorkerRow{}, false
	}
	return healthy[0], true
}

func healthyGPUDeviceIDs(row chaosWorkerRow) []string {
	ids := make([]string, 0, len(row.Devices))
	for _, device := range row.Devices {
		if device.Healthy && strings.EqualFold(device.Vendor, "nvidia") && strings.EqualFold(device.Type, "gpu") {
			ids = append(ids, device.ID)
		}
	}
	return ids
}

func hasUnhealthyDevice(row chaosWorkerRow) bool {
	for _, device := range row.Devices {
		if !device.Healthy {
			return true
		}
	}
	return false
}

func leaseKeyPresent(rows []chaosWorkerRow, key string) bool {
	for _, row := range rows {
		for _, lease := range row.ActiveLeases {
			if lease.LeaseKey == key {
				return true
			}
		}
	}
	return false
}

func pendingClaimPresent(payload *chaosWorkersPayload, key string) bool {
	for _, claim := range payload.PendingClaims {
		if claim.LeaseKey == key {
			return true
		}
	}
	return false
}

func waitForAppCondition(ctx context.Context, appID string, accept func([]chaosWorkerRow) (bool, string)) ([]chaosWorkerRow, error) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	last := "no observation yet"
	for {
		payload, err := fetchChaosWorkers(ctx)
		if err == nil {
			rows := workerRowsForApp(payload.Workers, appID)
			ok, why := accept(rows)
			if ok {
				return rows, nil
			}
			last = why
		} else {
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%s: last observation %s: %w", appID, last, ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitExactlyOneHealthyApp(t *testing.T, ctx context.Context, appID string, extra func(chaosWorkerRow) error) chaosWorkerRow {
	t.Helper()
	rows, err := waitForAppCondition(ctx, appID, func(rows []chaosWorkerRow) (bool, string) {
		healthy := healthyRows(rows)
		if len(healthy) != 1 {
			return false, fmt.Sprintf("healthy rows=%d", len(healthy))
		}
		if extra != nil {
			if err := extra(healthy[0]); err != nil {
				return false, err.Error()
			}
		}
		return true, ""
	})
	if err != nil {
		t.Fatalf("wait for %s: %v", appID, err)
	}
	return healthyRows(rows)[0]
}

// settleChaosCluster waits until both workers have exactly one healthy record, no active lease and
// no queued claim, so a prior restart's stale record cannot poison this test's placement.
func settleChaosCluster(t *testing.T, ctx context.Context) {
	t.Helper()
	for _, app := range []string{"worker-1", "worker-2"} {
		_, err := waitForAppCondition(ctx, app, func(rows []chaosWorkerRow) (bool, string) {
			healthy := healthyRows(rows)
			leases := 0
			for _, row := range rows {
				leases += len(row.ActiveLeases)
			}
			if len(healthy) != 1 {
				return false, fmt.Sprintf("healthy rows=%d", len(healthy))
			}
			if leases != 0 {
				return false, fmt.Sprintf("active leases=%d", leases)
			}
			return true, ""
		})
		if err != nil {
			t.Fatalf("settle %s: %v", app, err)
		}
	}
	payload, err := fetchChaosWorkers(ctx)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if payload.PendingQueueDepth != 0 {
		t.Fatalf("pending queue depth = %d after settle, want 0", payload.PendingQueueDepth)
	}
}

func waitClaimGranted(t *testing.T, ctx context.Context, key string, devices []wontonsched.RequestedDevice) *registry.ClaimSlotResp {
	t.Helper()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	last := "no attempt yet"
	for {
		resp, err := claimChaosSlot(ctx, key, devices)
		if err == nil && resp.Granted {
			return resp
		}
		if err != nil {
			last = err.Error()
		} else {
			last = fmt.Sprintf("granted=%v pending=%v reason=%q", resp.Granted, resp.Pending, resp.Reason)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("claim %s never granted: %s: %v", key, last, ctx.Err())
		case <-ticker.C:
		}
	}
}

func releaseOnCleanup(t *testing.T, keys ...string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for _, key := range keys {
			_, _ = releaseChaosSlot(ctx, key)
		}
	})
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func killChaosService(t *testing.T, ctx context.Context, backend composeutil.Backend, dir, composeFile, service string) {
	t.Helper()
	out, err := backend.Kill(ctx, composeutil.SystemRunner(), dir, composeFile, service)
	if err != nil {
		t.Logf("kill %s returned (container may already be stopped): %v: %s", service, err, strings.TrimSpace(string(out)))
	}
	if err := sleepContext(ctx, time.Second); err != nil {
		t.Fatalf("kill %s: %v", service, err)
	}
}

func startChaosService(t *testing.T, ctx context.Context, backend composeutil.Backend, dir, composeFile, service string) {
	t.Helper()
	var lastErr error
	for attempt := 0; attempt < 6; attempt++ {
		out, err := backend.Up(ctx, composeutil.SystemRunner(), dir, composeFile, service)
		if err == nil {
			return
		}
		lastErr = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		if err := sleepContext(ctx, 2*time.Second); err != nil {
			t.Fatalf("start %s: %v", service, err)
		}
	}
	t.Fatalf("start %s: %v", service, lastErr)
}

func restartChaosService(t *testing.T, ctx context.Context, backend composeutil.Backend, dir, composeFile, service string) {
	t.Helper()
	killChaosService(t, ctx, backend, dir, composeFile, service)
	if err := sleepContext(ctx, 2*time.Second); err != nil {
		t.Fatalf("restart %s: %v", service, err)
	}
	startChaosService(t, ctx, backend, dir, composeFile, service)
}

func composeExec(t *testing.T, ctx context.Context, backend composeutil.Backend, dir, composeFile, service string, argv ...string) {
	t.Helper()
	if out, err := backend.Exec(ctx, composeutil.SystemRunner(), dir, composeFile, service, argv...); err != nil {
		t.Fatalf("exec %s %v: %v: %s", service, argv, err, strings.TrimSpace(string(out)))
	}
}

func newChaosKey(prefix string) string {
	return fmt.Sprintf("chaos195-%s-%d", prefix, time.Now().UnixNano())
}

func gpuRequest(count int) []wontonsched.RequestedDevice {
	return []wontonsched.RequestedDevice{{Name: "nvidia/gpu", Count: count}}
}

func assertLeaseDeviceOnWorker(t *testing.T, resp *registry.ClaimSlotResp, workerDeviceIDs []string) {
	t.Helper()
	if len(resp.DeviceIDs) != 1 {
		t.Fatalf("lease %s device ids = %v, want exactly 1", resp.LeaseKey, resp.DeviceIDs)
	}
	if len(resp.AllocatedDevices) != 1 {
		t.Fatalf("lease %s allocated devices = %v, want exactly 1", resp.LeaseKey, resp.AllocatedDevices)
	}
	if resp.AllocatedDevices[0].ID != resp.DeviceIDs[0] {
		t.Fatalf("allocated device id %q != device_ids[0] %q", resp.AllocatedDevices[0].ID, resp.DeviceIDs[0])
	}
	if !chaosContains(workerDeviceIDs, resp.DeviceIDs[0]) {
		t.Fatalf("lease device %q is not in the granting worker's healthy set %v", resp.DeviceIDs[0], workerDeviceIDs)
	}
}

// assertLeaseOwnedByApp proves the workers projection attributes the lease (and its device) to the
// grant's app id and to no other worker, which is the lease-level card isolation the executor
// relies on when it exports CUDA_VISIBLE_DEVICES.
func assertLeaseOwnedByApp(t *testing.T, ctx context.Context, resp *registry.ClaimSlotResp) {
	t.Helper()
	payload, err := fetchChaosWorkers(ctx)
	if err != nil {
		t.Fatalf("workers view for %s: %v", resp.LeaseKey, err)
	}
	found := false
	for _, row := range workerRowsForApp(payload.Workers, resp.AppID) {
		for _, lease := range row.ActiveLeases {
			if lease.LeaseKey != resp.LeaseKey {
				continue
			}
			found = true
			for _, id := range resp.DeviceIDs {
				if !chaosContains(lease.DeviceIDs, id) {
					t.Fatalf("worker view lease %s device ids %v miss granted %q", resp.LeaseKey, lease.DeviceIDs, id)
				}
			}
		}
	}
	if !found {
		t.Fatalf("lease %s is not attributed to granted app %q", resp.LeaseKey, resp.AppID)
	}
	for _, row := range workerRowsForApp(payload.Workers, otherWorker(resp.AppID)) {
		for _, lease := range row.ActiveLeases {
			if lease.LeaseKey == resp.LeaseKey {
				t.Fatalf("lease %s also appears on %q", resp.LeaseKey, row.AppID)
			}
		}
	}
}

func chaosContains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func otherWorker(appID string) string {
	if appID == "worker-1" {
		return "worker-2"
	}
	return "worker-1"
}

func proxyForWorker(appID string) string {
	if appID == "worker-2" {
		return "toxi_w2_dapr"
	}
	return "toxi_w1_dapr"
}

// TestBaselineDualMachineFullLoadScheduling proves two saturated workers absorb one claim each,
// a third claim is queued instead of oversubscribing, and releasing the two leases lets the queued
// claim in. This is the legacy admission behaviour every later slice must preserve.
func TestBaselineDualMachineFullLoadScheduling(t *testing.T) {
	_, _ = ensureStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	settleChaosCluster(t, ctx)

	keyA := newChaosKey("dual-a")
	keyB := newChaosKey("dual-b")
	keyC := newChaosKey("dual-c")
	releaseOnCleanup(t, keyA, keyB, keyC)

	first := waitClaimGranted(t, ctx, keyA, nil)
	second := waitClaimGranted(t, ctx, keyB, nil)
	if first.AppID == "" || second.AppID == "" {
		t.Fatalf("grant missing app id: %q / %q", first.AppID, second.AppID)
	}
	if first.AppID == second.AppID {
		t.Fatalf("both leases landed on %q; max_concurrency=1 must force the second worker", first.AppID)
	}

	third, err := claimChaosSlot(ctx, keyC, nil)
	if err != nil {
		t.Fatalf("third claim: %v", err)
	}
	if third.Granted || !third.Pending {
		t.Fatalf("third claim = granted:%v pending:%v, want queued", third.Granted, third.Pending)
	}

	payload, err := fetchChaosWorkers(ctx)
	if err != nil {
		t.Fatalf("workers view: %v", err)
	}
	for _, app := range []string{"worker-1", "worker-2"} {
		row, ok := singleHealthyRow(workerRowsForApp(payload.Workers, app))
		if !ok {
			t.Fatalf("%s: want exactly one healthy record", app)
		}
		if row.Resources.MaxConcurrency != 1 {
			t.Fatalf("%s max_concurrency = %d, want 1", app, row.Resources.MaxConcurrency)
		}
		if row.Resources.ActiveSlots != 1 {
			t.Fatalf("%s active_slots = %d, want 1 while fully loaded", app, row.Resources.ActiveSlots)
		}
		if row.Resources.UsedMilliCPU <= 0 {
			t.Fatalf("%s used_milli_cpu = %d, want > 0 while loaded", app, row.Resources.UsedMilliCPU)
		}
	}
	if payload.PendingQueueDepth < 1 {
		t.Fatalf("pending_queue_depth = %d, want >= 1", payload.PendingQueueDepth)
	}
	if !pendingClaimPresent(payload, keyC) {
		t.Fatalf("queued claim %q missing from pending_claims", keyC)
	}

	for _, key := range []string{keyA, keyB} {
		released, err := releaseChaosSlot(ctx, key)
		if err != nil || !released {
			t.Fatalf("release %s: released=%v err=%v", key, released, err)
		}
	}
	granted := waitClaimGranted(t, ctx, keyC, nil)
	if granted.AppID == "" {
		t.Fatalf("drained claim %q has no app id", keyC)
	}

	payload, err = fetchChaosWorkers(ctx)
	if err != nil {
		t.Fatalf("workers view after drain: %v", err)
	}
	for _, app := range []string{"worker-1", "worker-2"} {
		row, ok := singleHealthyRow(workerRowsForApp(payload.Workers, app))
		if !ok {
			t.Fatalf("%s: want exactly one healthy record after drain", app)
		}
		if row.Resources.ActiveSlots > row.Resources.MaxConcurrency {
			t.Fatalf("%s oversubscribed: active_slots=%d max=%d", app, row.Resources.ActiveSlots, row.Resources.MaxConcurrency)
		}
	}
}

// TestBaselineVirtualGPUCardIsolation proves each concurrent GPU claim is granted on a distinct
// worker with exactly one device that belongs to that worker's own reported healthy inventory.
func TestBaselineVirtualGPUCardIsolation(t *testing.T) {
	_, _ = ensureStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	settleChaosCluster(t, ctx)

	payload, err := fetchChaosWorkers(ctx)
	if err != nil {
		t.Fatalf("workers view: %v", err)
	}
	healthyByApp := map[string][]string{}
	for _, app := range []string{"worker-1", "worker-2"} {
		row, ok := singleHealthyRow(workerRowsForApp(payload.Workers, app))
		if !ok {
			t.Fatalf("%s: want exactly one healthy record", app)
		}
		ids := healthyGPUDeviceIDs(row)
		if len(ids) != 2 {
			t.Fatalf("%s healthy GPUs = %v, want the 2 read-only stub cards", app, ids)
		}
		for _, id := range ids {
			if strings.TrimSpace(id) == "" {
				t.Fatalf("%s reported an empty GPU id", app)
			}
		}
		healthyByApp[app] = ids
	}

	keyA := newChaosKey("gpu-a")
	keyB := newChaosKey("gpu-b")
	releaseOnCleanup(t, keyA, keyB)

	first := waitClaimGranted(t, ctx, keyA, gpuRequest(1))
	second := waitClaimGranted(t, ctx, keyB, gpuRequest(1))
	if first.AppID == "" || second.AppID == "" {
		t.Fatalf("GPU grant missing app id: %q / %q", first.AppID, second.AppID)
	}
	if first.AppID == second.AppID {
		t.Fatalf("both GPU leases landed on %q; max_concurrency=1 must split them", first.AppID)
	}
	assertLeaseDeviceOnWorker(t, first, healthyByApp[first.AppID])
	assertLeaseDeviceOnWorker(t, second, healthyByApp[second.AppID])
	assertLeaseOwnedByApp(t, ctx, first)
	assertLeaseOwnedByApp(t, ctx, second)
}

// TestBaselineGPUCardLossDegradation drives the real /tmp/gpu-fault marker through a fresh worker
// probe, proves no GPU lease is placed on a worker with zero healthy cards, then removes the marker
// and proves the worker reports both cards again and accepts a GPU lease.
func TestBaselineGPUCardLossDegradation(t *testing.T) {
	backend, dir := ensureStack(t)
	composeFile := composeutil.File(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	settleChaosCluster(t, ctx)

	composeExec(t, ctx, backend, dir, composeFile, "worker-1", "touch", gpuFaultMarkerPath)
	restartChaosService(t, ctx, backend, dir, composeFile, "worker-1")
	degraded := waitExactlyOneHealthyApp(t, ctx, "worker-1", func(row chaosWorkerRow) error {
		if count := len(healthyGPUDeviceIDs(row)); count != 0 {
			return fmt.Errorf("healthy GPUs = %d, want 0 after card loss", count)
		}
		if !hasUnhealthyDevice(row) {
			return fmt.Errorf("faulted worker reported no unhealthy device")
		}
		return nil
	})
	if len(degraded.Devices) == 0 {
		t.Fatalf("faulted worker reported no devices at all")
	}

	keyA := newChaosKey("gpu-fault-a")
	keyB := newChaosKey("gpu-fault-b")
	releaseOnCleanup(t, keyA, keyB)

	occupier := waitClaimGranted(t, ctx, keyA, gpuRequest(1))
	if occupier.AppID != "worker-2" {
		t.Fatalf("GPU lease landed on %q while worker-1 has no healthy GPU", occupier.AppID)
	}
	blocked, err := claimChaosSlot(ctx, keyB, gpuRequest(1))
	if err != nil {
		t.Fatalf("claim against degraded worker: %v", err)
	}
	if blocked.Granted {
		t.Fatalf("GPU lease %q placed on a worker with zero healthy cards", keyB)
	}

	composeExec(t, ctx, backend, dir, composeFile, "worker-1", "rm", "-f", gpuFaultMarkerPath)
	restartChaosService(t, ctx, backend, dir, composeFile, "worker-1")
	healed := waitExactlyOneHealthyApp(t, ctx, "worker-1", func(row chaosWorkerRow) error {
		if count := len(healthyGPUDeviceIDs(row)); count != 2 {
			return fmt.Errorf("healthy GPUs = %d, want 2 after recovery", count)
		}
		return nil
	})

	granted := waitClaimGranted(t, ctx, keyB, gpuRequest(1))
	if granted.AppID != "worker-1" {
		t.Fatalf("recovered GPU lease landed on %q, want worker-1 (worker-2 is occupied)", granted.AppID)
	}
	assertLeaseDeviceOnWorker(t, granted, healthyGPUDeviceIDs(healed))
	assertLeaseOwnedByApp(t, ctx, granted)
}

// TestBaselineKill9Takeover kills a leased worker, proves its lease is purged on DEAD, proves a
// replacement claim runs on the survivor, then restarts the worker and proves it is schedulable.
func TestBaselineKill9Takeover(t *testing.T) {
	backend, dir := ensureStack(t)
	composeFile := composeutil.File(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	settleChaosCluster(t, ctx)

	keyA := newChaosKey("kill-a")
	keyB := newChaosKey("kill-b")
	keyC := newChaosKey("kill-c")
	releaseOnCleanup(t, keyA, keyB, keyC)

	lease := waitClaimGranted(t, ctx, keyA, nil)
	victim := lease.AppID
	if victim != "worker-1" && victim != "worker-2" {
		t.Fatalf("lease landed on unexpected app %q", victim)
	}
	survivor := otherWorker(victim)

	killChaosService(t, ctx, backend, dir, composeFile, victim)
	_, err := waitForAppCondition(ctx, victim, func(rows []chaosWorkerRow) (bool, string) {
		if len(healthyRows(rows)) != 0 {
			return false, "victim still has a healthy record"
		}
		if leaseKeyPresent(rows, keyA) {
			return false, "killed worker's lease is still active"
		}
		return true, ""
	})
	if err != nil {
		t.Fatalf("victim never DEAD with a purged lease: %v", err)
	}

	replacement := waitClaimGranted(t, ctx, keyB, nil)
	if replacement.AppID != survivor {
		t.Fatalf("replacement lease landed on %q, want survivor %q", replacement.AppID, survivor)
	}

	startChaosService(t, ctx, backend, dir, composeFile, victim)
	waitExactlyOneHealthyApp(t, ctx, victim, nil)

	if released, err := releaseChaosSlot(ctx, keyB); err != nil || !released {
		t.Fatalf("release replacement %s: released=%v err=%v", keyB, released, err)
	}
	recovered := waitClaimGranted(t, ctx, keyC, nil)
	if recovered.AppID == "" {
		t.Fatalf("post-restart claim %q has no app id", keyC)
	}
}

// TestBaselineBlackholeTakeover cuts a worker's daprd proxy, proves the same DEAD + lease purge +
// takeover as kill -9, then restores the network and proves the surviving process self-fences and
// re-registers as HEALTHY.
func TestBaselineBlackholeTakeover(t *testing.T) {
	_, _ = ensureStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	toxi := composeutil.NewToxiproxyClient(envOr("SOFA_CHAOS_TOXIPROXY_API", composeutil.DefaultToxiproxyAPI))
	if err := toxi.WaitReady(ctx); err != nil {
		t.Fatalf("toxiproxy ready: %v", err)
	}
	defer func() {
		resetCtx, resetCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer resetCancel()
		_ = toxi.Reset(resetCtx)
	}()
	settleChaosCluster(t, ctx)

	keyA := newChaosKey("blackhole-a")
	keyB := newChaosKey("blackhole-b")
	releaseOnCleanup(t, keyA, keyB)

	lease := waitClaimGranted(t, ctx, keyA, nil)
	victim := lease.AppID
	if victim != "worker-1" && victim != "worker-2" {
		t.Fatalf("lease landed on unexpected app %q", victim)
	}
	proxy := proxyForWorker(victim)
	if err := toxi.SetEnabled(ctx, proxy, false); err != nil {
		t.Fatalf("blackhole %s: %v", proxy, err)
	}

	_, err := waitForAppCondition(ctx, victim, func(rows []chaosWorkerRow) (bool, string) {
		if len(healthyRows(rows)) != 0 {
			return false, "blackholed worker still has a healthy record"
		}
		if leaseKeyPresent(rows, keyA) {
			return false, "blackholed worker's lease is still active"
		}
		return true, ""
	})
	if err != nil {
		t.Fatalf("blackholed worker never DEAD with a purged lease: %v", err)
	}

	replacement := waitClaimGranted(t, ctx, keyB, nil)
	if replacement.AppID != otherWorker(victim) {
		t.Fatalf("replacement landed on %q, want %q", replacement.AppID, otherWorker(victim))
	}

	if err := toxi.SetEnabled(ctx, proxy, true); err != nil {
		t.Fatalf("restore %s: %v", proxy, err)
	}
	waitExactlyOneHealthyApp(t, ctx, victim, nil)
}

// TestBaselineRedisBlipRecovery disables the Redis proxy for a storage/event flash and proves the
// control plane stays up and a retried claim is granted after recovery.
func TestBaselineRedisBlipRecovery(t *testing.T) {
	_, _ = ensureStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	toxi := composeutil.NewToxiproxyClient(envOr("SOFA_CHAOS_TOXIPROXY_API", composeutil.DefaultToxiproxyAPI))
	if err := toxi.WaitReady(ctx); err != nil {
		t.Fatalf("toxiproxy ready: %v", err)
	}
	defer func() {
		resetCtx, resetCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer resetCancel()
		_ = toxi.Reset(resetCtx)
	}()
	settleChaosCluster(t, ctx)

	if err := toxi.SetEnabled(ctx, "toxi_redis", false); err != nil {
		t.Fatalf("disable toxi_redis: %v", err)
	}
	if err := sleepContext(ctx, 1500*time.Millisecond); err != nil {
		t.Fatalf("redis blip wait: %v", err)
	}
	if err := toxi.SetEnabled(ctx, "toxi_redis", true); err != nil {
		t.Fatalf("enable toxi_redis: %v", err)
	}

	healthCtx, healthCancel := context.WithTimeout(ctx, 20*time.Second)
	defer healthCancel()
	req, err := http.NewRequestWithContext(healthCtx, http.MethodGet, strings.TrimRight(chaosCPAPI(), "/")+"/healthz", nil)
	if err != nil {
		t.Fatalf("build health request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("healthz after redis blip: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz after redis blip = %d, want 200", resp.StatusCode)
	}

	key := newChaosKey("redis-recover")
	releaseOnCleanup(t, key)
	granted := waitClaimGranted(t, ctx, key, nil)
	if granted.AppID == "" {
		t.Fatalf("post-blip claim %q has no app id", key)
	}
}

// TestBaselineFailoverTiming records the fast-clock failover baseline consumed by slice 216.
// It is skipped unless the operator explicitly opts in with SOFA_CHAOS_FAST_CLOCK=1.
func TestBaselineFailoverTiming(t *testing.T) {
	if os.Getenv(fastClockSwitchEnv) != "1" {
		t.Skip("set " + fastClockSwitchEnv + "=1 with the documented NIB_REGISTRY_* fast-clock values to record the Stage-H timing baseline")
	}
	backend, dir := ensureStack(t)
	composeFile := composeutil.File(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	settleChaosCluster(t, ctx)

	key := newChaosKey("timing")
	releaseOnCleanup(t, key)
	lease := waitClaimGranted(t, ctx, key, nil)
	victim := lease.AppID
	if victim != "worker-1" && victim != "worker-2" {
		t.Fatalf("lease landed on unexpected app %q", victim)
	}

	killChaosService(t, ctx, backend, dir, composeFile, victim)
	failoverStart := time.Now()
	if _, err := waitForAppCondition(ctx, victim, func(rows []chaosWorkerRow) (bool, string) {
		if len(healthyRows(rows)) != 0 {
			return false, "victim still healthy"
		}
		return true, ""
	}); err != nil {
		t.Fatalf("timing: failover detection: %v", err)
	}
	failover := time.Since(failoverStart)

	restartStart := time.Now()
	startChaosService(t, ctx, backend, dir, composeFile, victim)
	waitExactlyOneHealthyApp(t, ctx, victim, nil)
	restart := time.Since(restartStart)

	t.Logf("CHAOS_BASELINE_TIMING failover=%s restart=%s heartbeat=%s suspect=%s probe=%s dead_threshold=%s",
		failover.Round(time.Millisecond), restart.Round(time.Millisecond),
		envOr("NIB_REGISTRY_HEARTBEAT_INTERVAL", "default"),
		envOr("NIB_REGISTRY_SUSPECT_TIMEOUT", "default"),
		envOr("NIB_REGISTRY_PROBE_INTERVAL", "default"),
		envOr("NIB_REGISTRY_DEAD_THRESHOLD", "default"))
	if failover > 30*time.Second {
		t.Fatalf("fast-clock failover detection = %s, want <= 30s (design target ~2s)", failover)
	}
}

// TestBaselineZZStackResetForSiblingSuites tears the project down (including volumes, therefore the
// registry state) and brings it back up after the restart-heavy baseline gate. The legacy registry
// retains DEAD process records for 24h; without this reset, slice 194's app-id-scoped helpers could
// read a DEAD record first when the whole tagged suite runs in one binary. This keeps every sibling
// suite running against a pristine registry, exactly as if it were the only test binary.
func TestBaselineZZStackResetForSiblingSuites(t *testing.T) {
	backend, dir := ensureStack(t)
	composeFile := composeutil.File(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	if out, err := backend.Down(ctx, composeutil.SystemRunner(), dir, composeFile); err != nil {
		t.Fatalf("reset stack down: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := backend.Up(ctx, composeutil.SystemRunner(), dir, composeFile); err != nil {
		t.Fatalf("reset stack up: %v: %s", err, strings.TrimSpace(string(out)))
	}
	settleChaosCluster(t, ctx)
}

// TestChaosWorkerRowDecodesNibAndControlPlaneShapes pins backward compatibility for both the
// nib server workers projection (nested devices[].instances[], flat resources) and the sofa
// control-plane projection (flat devices[], nested resources).
func TestChaosWorkerRowDecodesNibAndControlPlaneShapes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		payload  string
		wantMax  int
		wantUsed int64
		wantGPUs []string
		wantBad  bool
	}{
		{
			name: "nib_nested_instances",
			payload: `{"process_id":"p1","app_id":"worker-1","status":"HEALTHY",
				"active_slots":1,"max_concurrency":1,"used_milli_cpu":100,
				"devices":[{"vendor":"nvidia","type":"gpu","model":"A100","instances":[
					{"id":"GPU-1","healthy":true},{"id":"GPU-2","healthy":false,"health_desc":"lost"}]}]}`,
			wantMax:  1,
			wantUsed: 100,
			wantGPUs: []string{"GPU-1"},
			wantBad:  true,
		},
		{
			name: "sofa_control_plane_flat_devices",
			payload: `{"process_id":"p2","app_id":"worker-2","status":"HEALTHY",
				"resources":{"active_slots":1,"max_concurrency":1,"used_milli_cpu":50},
				"devices":[{"vendor":"nvidia","type":"gpu","id":"GPU-3","healthy":true},
					{"vendor":"nvidia","type":"gpu","id":"GPU-4","healthy":true}]}`,
			wantMax:  1,
			wantUsed: 50,
			wantGPUs: []string{"GPU-3", "GPU-4"},
			wantBad:  false,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var row chaosWorkerRow
			if err := json.Unmarshal([]byte(tc.payload), &row); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if row.Resources.MaxConcurrency != tc.wantMax || row.Resources.UsedMilliCPU != tc.wantUsed {
				t.Fatalf("resources = %+v, want max=%d used=%d", row.Resources, tc.wantMax, tc.wantUsed)
			}
			got := healthyGPUDeviceIDs(row)
			if strings.Join(got, ",") != strings.Join(tc.wantGPUs, ",") {
				t.Fatalf("healthy GPUs = %v, want %v", got, tc.wantGPUs)
			}
			if hasUnhealthyDevice(row) != tc.wantBad {
				t.Fatalf("hasUnhealthyDevice = %v, want %v", hasUnhealthyDevice(row), tc.wantBad)
			}
		})
	}
}
