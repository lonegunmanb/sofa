package server

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
)

func TestUIContractParity_WorkerFleetFields(t *testing.T) {
	t.Parallel()
	h := newUIParityHarness(t)

	resp := uiGetWorkers(t, h, "")
	require.EqualValues(t, 1, resp["pending_queue_depth"])
	uiAssertActiveDrainView(t, h, uiMapField(t, resp, "active_drain"))
	uiAssertPendingClaimView(t, uiSliceMap(t, uiSliceField(t, resp, "pending_claims"), 0))
	workers := uiSliceField(t, resp, "workers")
	require.Len(t, workers, 2)
	uiAssertHealthyWorker(t, uiFindMap(workers, "process_id", "worker-one"))
	uiAssertSuspectWorker(t, uiFindMap(workers, "process_id", "worker-suspect"))

	resp = uiGetWorkers(t, h, "?include_dead=true")
	workers = uiSliceField(t, resp, "workers")
	require.Len(t, workers, 3)
	uiAssertDeadWorker(t, uiFindMap(workers, "process_id", "worker-dead"))
	require.Len(t, uiSliceField(t, uiGetWorkers(t, h, "?include_dead=1"), "workers"), 3)
	uiAssertEmptyFleetShapes(t, h)
}

func uiGetWorkers(t *testing.T, h *uiContractHarness, query string) map[string]any {
	t.Helper()
	status, raw := uiRequest(t, h, http.MethodGet, "/api/v1/workers"+query, "", true)
	require.Equal(t, http.StatusOK, status, "body=%s", raw)
	return uiJSONMap(t, raw)
}

func uiAssertActiveDrainView(t *testing.T, h *uiContractHarness, drain map[string]any) {
	t.Helper()
	assert.Equal(t, "drain-1", uiStringField(t, drain, "lease_key"))
	assert.Equal(t, "run-drain", uiStringField(t, drain, "run_id"))
	assert.Equal(t, "worker.drain", uiStringField(t, drain, "node_addr"))
	assert.Equal(t, "worker-one", uiStringField(t, drain, "target_process_id"))
	assert.EqualValues(t, 1000, drain["milli_cpu"])
	assert.EqualValues(t, 2<<30, drain["memory_bytes"])
	assert.EqualValues(t, 1, drain["requested_gpu_count"])
	assert.Equal(t, h.fixed.UTC().Format("2006-01-02T15:04:05Z"), uiStringField(t, drain, "reserved_at"))
}

func uiAssertPendingClaimView(t *testing.T, claim map[string]any) {
	t.Helper()
	assert.Equal(t, "claim-1", uiStringField(t, claim, "lease_key"))
	assert.Equal(t, "run-3", uiStringField(t, claim, "run_id"))
	assert.Equal(t, "worker.three", uiStringField(t, claim, "node_addr"))
	assert.EqualValues(t, 250, claim["milli_cpu"])
	assert.EqualValues(t, 256<<20, claim["memory_bytes"])
	assert.EqualValues(t, 2, claim["requested_gpu_count"])
	assert.Equal(t, "amd64", uiStringField(t, claim, "required_arch"))
	assert.Equal(t, true, uiBoolField(t, claim, "require_host_sandbox"))
	assert.EqualValues(t, 3, claim["attempts"])
	assert.Equal(t, "2026-01-02T03:04:05Z", uiStringField(t, claim, "requested_at"))
	rej := uiMapField(t, claim, "last_rejections")
	assert.EqualValues(t, 0, rej["unhealthy_or_dead"])
	assert.EqualValues(t, 1, rej["host_disabled"])
	assert.EqualValues(t, 2, rej["constraint"])
	assert.EqualValues(t, 0, rej["cpu_memory"])
	assert.EqualValues(t, 1, rej["device"])
	assert.EqualValues(t, 1, rej["active_drain"])
	assert.EqualValues(t, 4, rej["tainted"])
}

func uiAssertHealthyWorker(t *testing.T, worker map[string]any) {
	t.Helper()
	require.NotNil(t, worker, "worker-one missing")
	assert.Equal(t, "sofa-worker", uiStringField(t, worker, "app_id"))
	assert.Equal(t, "HEALTHY", uiStringField(t, worker, "status"))
	assert.Equal(t, false, uiBoolField(t, worker, "allow_host_sandbox"))
	assert.Equal(t, []any{"docker", "nerdctl"}, uiSliceField(t, worker, "supported_runtimes"))
	assert.Equal(t, true, uiBoolField(t, worker, "nested_virt"))
	assert.Equal(t, []any{"gpu:a100"}, uiSliceField(t, worker, "taints"))
	assert.Equal(t, map[string]any{"runtime": "docker,nerdctl", "cpu.nested_virt": "true"},
		uiMapField(t, worker, "attributes"))

	res := uiMapField(t, worker, "resources")
	assert.EqualValues(t, 16000, res["total_milli_cpu"])
	assert.EqualValues(t, 16000, res["allocatable_milli_cpu"])
	assert.EqualValues(t, 500, res["used_milli_cpu"])
	assert.EqualValues(t, 16<<30, res["total_memory_bytes"])
	assert.EqualValues(t, 16<<30, res["allocatable_memory_bytes"])
	assert.EqualValues(t, 3<<30, res["used_memory_bytes"])
	assert.EqualValues(t, 2, res["active_slots"])
	assert.EqualValues(t, 8, res["max_concurrency"])

	uiAssertHealthyWorkerLeases(t, uiSliceField(t, worker, "active_leases"))
	uiAssertHealthyWorkerDevices(t, uiSliceField(t, worker, "devices"))
	reserved := uiMapField(t, worker, "reserved_for_drain")
	assert.Equal(t, "drain-1", uiStringField(t, reserved, "lease_key"))
	assert.Equal(t, "run-drain", uiStringField(t, reserved, "run_id"))
	assert.Equal(t, "worker.drain", uiStringField(t, reserved, "node_addr"))
	assert.EqualValues(t, 1000, reserved["milli_cpu"])
	assert.EqualValues(t, 2<<30, reserved["memory_bytes"])
	assert.EqualValues(t, 1, reserved["requested_gpu_count"])
}

func uiAssertHealthyWorkerLeases(t *testing.T, leases []any) {
	t.Helper()
	require.Len(t, leases, 2)
	early := uiSliceMap(t, leases, 0)
	assert.Equal(t, "lease-early", uiStringField(t, early, "lease_key"))
	assert.Equal(t, "run-1", uiStringField(t, early, "run_id"))
	assert.Equal(t, "worker.a", uiStringField(t, early, "node_addr"))
	assert.EqualValues(t, 200, early["milli_cpu"])
	assert.EqualValues(t, 1<<30, early["memory_bytes"])
	assert.Equal(t, []any{"GPU-aaaa"}, uiSliceField(t, early, "device_ids"))

	late := uiSliceMap(t, leases, 1)
	assert.Equal(t, "lease-late", uiStringField(t, late, "lease_key"))
	assert.Equal(t, "run-2", uiStringField(t, late, "run_id"))
	assert.Equal(t, "worker.two", uiStringField(t, late, "node_addr"))
	assert.EqualValues(t, 300, late["milli_cpu"])
	assert.EqualValues(t, 2<<30, late["memory_bytes"])
	_, hasDevices := late["device_ids"]
	assert.False(t, hasDevices, "lease without device ids must omit device_ids: %#v", late)
}

func uiAssertHealthyWorkerDevices(t *testing.T, devices []any) {
	t.Helper()
	require.Len(t, devices, 2)
	healthy := uiSliceMap(t, devices, 0)
	assert.Equal(t, "nvidia", uiStringField(t, healthy, "vendor"))
	assert.Equal(t, "gpu", uiStringField(t, healthy, "type"))
	assert.Equal(t, "A100", uiStringField(t, healthy, "model"))
	assert.Equal(t, "GPU-aaaa", uiStringField(t, healthy, "id"))
	assert.EqualValues(t, 42949672960, healthy["memory_bytes"])
	assert.Equal(t, true, uiBoolField(t, healthy, "is_mig"))
	assert.Equal(t, true, uiBoolField(t, healthy, "healthy"))
	assert.Equal(t, "lease-early", uiStringField(t, healthy, "leased_by_key"))
	assert.Equal(t, "run-1", uiStringField(t, healthy, "run_id"))
	assert.Equal(t, "worker.a", uiStringField(t, healthy, "node_addr"))
	_, hasDesc := healthy["health_desc"]
	assert.False(t, hasDesc, "healthy device must omit health_desc: %#v", healthy)

	unhealthy := uiSliceMap(t, devices, 1)
	assert.Equal(t, "GPU-bbbb", uiStringField(t, unhealthy, "id"))
	assert.EqualValues(t, 42949672960, unhealthy["memory_bytes"])
	assert.Equal(t, true, uiBoolField(t, unhealthy, "is_mig"))
	assert.Equal(t, false, uiBoolField(t, unhealthy, "healthy"))
	assert.Equal(t, "Xid 79 fallen off the bus", uiStringField(t, unhealthy, "health_desc"))
	_, hasLease := unhealthy["leased_by_key"]
	assert.False(t, hasLease, "unleased device must omit leased_by_key: %#v", unhealthy)
}

func uiAssertSuspectWorker(t *testing.T, worker map[string]any) {
	t.Helper()
	require.NotNil(t, worker, "worker-suspect missing")
	assert.Equal(t, "sofa-worker-suspect", uiStringField(t, worker, "app_id"))
	assert.Equal(t, "SUSPECT", uiStringField(t, worker, "status"))
	assert.Equal(t, []any{"docker"}, uiSliceField(t, worker, "supported_runtimes"))
	assert.Equal(t, false, uiBoolField(t, worker, "nested_virt"))
	assert.Empty(t, uiSliceField(t, worker, "taints"))
	assert.Empty(t, uiSliceField(t, worker, "active_leases"))
	assert.Empty(t, uiSliceField(t, worker, "devices"))
	_, hasReserved := worker["reserved_for_drain"]
	assert.False(t, hasReserved, "non-target worker must omit reserved_for_drain: %#v", worker)
}

func uiAssertDeadWorker(t *testing.T, worker map[string]any) {
	t.Helper()
	require.NotNil(t, worker, "included dead worker missing")
	assert.Equal(t, "sofa-worker-dead", uiStringField(t, worker, "app_id"))
	assert.Equal(t, "DEAD", uiStringField(t, worker, "status"))
	assert.Equal(t, []any{"docker"}, uiSliceField(t, worker, "supported_runtimes"))
	assert.Empty(t, uiSliceField(t, worker, "taints"))
	assert.Empty(t, uiSliceField(t, worker, "active_leases"))
	assert.Empty(t, uiSliceField(t, worker, "devices"))
	res := uiMapField(t, worker, "resources")
	assert.EqualValues(t, 4, res["max_concurrency"])
	assert.EqualValues(t, 4000, res["total_milli_cpu"])
	assert.EqualValues(t, 4<<30, res["total_memory_bytes"])
}

func uiAssertEmptyFleetShapes(t *testing.T, h *uiContractHarness) {
	t.Helper()
	h.registry.setSnapshot(&registry.ListProcessesResp{})
	resp := uiGetWorkers(t, h, "")
	assert.Empty(t, uiSliceField(t, resp, "workers"))
	assert.Empty(t, uiSliceField(t, resp, "pending_claims"))
	assert.EqualValues(t, 0, resp["pending_queue_depth"])
	_, hasDrain := resp["active_drain"]
	assert.False(t, hasDrain, "empty fleet must omit active_drain: %#v", resp)
}
