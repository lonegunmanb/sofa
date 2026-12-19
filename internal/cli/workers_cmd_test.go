package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const workersCLIFixture = `{
  "workers": [
    {
      "process_id": "cpu-1",
      "app_id": "sofa-worker",
      "status": "HEALTHY",
      "allow_host_sandbox": true,
      "attributes": {
        "os": "linux",
        "arch": "amd64",
        "hostname": "cpu-1-host",
        "ip": "10.0.0.11",
        "runtime": "docker,podman",
        "meta.pool": "cpu-ci"
      },
      "resources": {
        "total_milli_cpu": 16000,
        "allocatable_milli_cpu": 16000,
        "used_milli_cpu": 3500,
        "total_memory_bytes": 17179869184,
        "allocatable_memory_bytes": 17179869184,
        "used_memory_bytes": 3221225472,
        "active_slots": 2,
        "max_concurrency": 8
      },
      "active_leases": [
        {"lease_key": "merge-run-1", "run_id": "run-1", "node_addr": "worker.merge", "milli_cpu": 2000, "memory_bytes": 2147483648},
        {"lease_key": "node-run-1", "run_id": "run-1", "node_addr": "worker.build", "milli_cpu": 1500, "memory_bytes": 1073741824}
      ],
      "devices": [],
      "taints": ["upgrading", "canary"],
      "reserved_for_drain": {
        "lease_key": "drain-run-2",
        "run_id": "run-2",
        "node_addr": "worker.seed",
        "milli_cpu": 4000,
        "memory_bytes": 2147483648,
        "requested_gpu_count": 2
      }
    },
    {
      "process_id": "gpu-1",
      "app_id": "sofa-worker",
      "status": "SUSPECT",
      "allow_host_sandbox": false,
      "attributes": {
        "os": "linux",
        "arch": "amd64",
        "hostname": "gpu-1-host",
        "runtime": "docker"
      },
      "resources": {
        "total_milli_cpu": 8000,
        "allocatable_milli_cpu": 8000,
        "used_milli_cpu": 500,
        "total_memory_bytes": 34359738368,
        "allocatable_memory_bytes": 34359738368,
        "used_memory_bytes": 8589934592,
        "active_slots": 1,
        "max_concurrency": 2
      },
      "active_leases": [
        {"lease_key": "node-run-9", "run_id": "run-9", "node_addr": "worker.train", "milli_cpu": 500, "memory_bytes": 8589934592, "device_ids": ["GPU-aaaa"]}
      ],
      "devices": [
        {"vendor": "nvidia", "type": "gpu", "model": "A100", "id": "GPU-aaaa", "memory_bytes": 42949672960, "is_mig": false, "healthy": true, "leased_by_key": "node-run-9", "run_id": "run-9", "node_addr": "worker.train"},
        {"vendor": "nvidia", "type": "gpu", "model": "A100", "id": "GPU-bbbb", "memory_bytes": 42949672960, "is_mig": false, "healthy": false, "health_desc": "ecc error"}
      ],
      "taints": []
    }
  ],
  "pending_queue_depth": 1,
  "pending_claims": [
    {
      "lease_key": "claim-run-3",
      "run_id": "run-3",
      "node_addr": "worker.train",
      "milli_cpu": 8000,
      "memory_bytes": 4294967296,
      "requested_gpu_count": 2,
      "required_arch": "amd64",
      "require_host_sandbox": true,
      "requested_at": "2026-01-01T00:00:00Z",
      "attempts": 3,
      "last_rejections": {
        "unhealthy_or_dead": 0,
        "host_disabled": 0,
        "tainted": 2,
        "constraint": 2,
        "cpu_memory": 0,
        "device": 1,
        "active_drain": 1
      }
    }
  ],
  "active_drain": {
    "lease_key": "drain-run-2",
    "run_id": "run-2",
    "node_addr": "worker.seed",
    "target_process_id": "cpu-1",
    "milli_cpu": 4000,
    "memory_bytes": 2147483648,
    "requested_gpu_count": 2,
    "reserved_at": "2026-01-01T00:00:00Z"
  }
}`

func newWorkersCLIServer(t *testing.T, statusCode int, response string) (*httptest.Server, *[]string) {
	t.Helper()
	var uris []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uris = append(uris, r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		_, _ = w.Write([]byte(response))
	}))
	t.Cleanup(ts.Close)
	return ts, &uris
}

func runWorkersCLI(t *testing.T, serverURL string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	full := append([]string{"workers", "list"}, args...)
	full = append(full, "--server", serverURL)
	code := cli.Run(context.Background(), full, nil, &stdout, &stderr, cli.Options{})
	return code, stdout.String(), stderr.String()
}

func compactFields(line string) string {
	return strings.Join(strings.Fields(line), " ")
}

func TestWorkersListTable(t *testing.T) {
	ts, uris := newWorkersCLIServer(t, http.StatusOK, workersCLIFixture)

	code, stdout, stderr := runWorkersCLI(t, ts.URL)
	require.Equal(t, cli.ExitSuccess, code, stderr)
	require.Equal(t, []string{"/api/v1/workers"}, *uris)

	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 3)
	assert.Equal(t, "PROCESS_ID HOST/OS IP STATUS RUNTIMES NESTED_VIRT TAINTS CPU (USED/ALLOC) MEMORY (USED/ALLOC) GPUS (USED/HEALTHY/TOTAL) NOTES", compactFields(lines[0]))

	cpuRow := compactFields(lines[1])
	assert.Contains(t, cpuRow, "cpu-1")
	assert.Contains(t, cpuRow, "cpu-1-host/linux")
	assert.Contains(t, cpuRow, "10.0.0.11")
	assert.Contains(t, cpuRow, "HEALTHY")
	// Taints render as an ascending comma-joined list between NESTED_VIRT and CPU.
	assert.Contains(t, cpuRow, "canary,upgrading 3.5 / 16.0")
	assert.Contains(t, cpuRow, "3.5 / 16.0")
	assert.Contains(t, cpuRow, "3.0 / 16.0")
	assert.Contains(t, cpuRow, "0/0/0")
	assert.Contains(t, cpuRow, "reserved-queue-#1,host-enabled")

	gpuRow := compactFields(lines[2])
	assert.Contains(t, gpuRow, "gpu-1")
	assert.Contains(t, gpuRow, "gpu-1-host/linux")
	// gpu-1 advertises no IP, so the column renders a dash between HOST/OS and STATUS.
	assert.Contains(t, gpuRow, "gpu-1-host/linux - SUSPECT")
	assert.Contains(t, gpuRow, "SUSPECT")
	assert.Contains(t, gpuRow, "0.5 / 8.0")
	assert.Contains(t, gpuRow, "8.0 / 32.0")
	assert.Contains(t, gpuRow, "1/1/2")
	assert.True(t, strings.HasSuffix(gpuRow, " -"), gpuRow)

	// Never any bare "Draining" label.
	assert.NotContains(t, stdout, "Draining")
}

func TestWorkersListPendingQueueFunnel(t *testing.T) {
	ts, _ := newWorkersCLIServer(t, http.StatusOK, workersCLIFixture)

	code, stdout, stderr := runWorkersCLI(t, ts.URL)
	require.Equal(t, cli.ExitSuccess, code, stderr)
	require.Contains(t, stdout, "Pending Queue")

	_, queue, found := strings.Cut(stdout, "Pending Queue")
	require.True(t, found, stdout)
	assert.Contains(t, queue, "claim-run-3")
	assert.Contains(t, queue, "run-3")
	assert.Contains(t, queue, "worker.train")
	assert.Contains(t, queue, "unhealthy_or_dead=0 host_disabled=0 tainted=2 constraint=2 cpu_memory=0 device=1 active_drain=1")
}

func TestWorkersListJSON(t *testing.T) {
	ts, _ := newWorkersCLIServer(t, http.StatusOK, workersCLIFixture)

	code, stdout, stderr := runWorkersCLI(t, ts.URL, "--json")
	require.Equal(t, cli.ExitSuccess, code, stderr)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &decoded))
	workers, ok := decoded["workers"].([]any)
	require.True(t, ok)
	require.Len(t, workers, 2)
	require.EqualValues(t, 1, decoded["pending_queue_depth"])
}

func TestWorkersListAll(t *testing.T) {
	ts, uris := newWorkersCLIServer(t, http.StatusOK, workersCLIFixture)

	code, _, stderr := runWorkersCLI(t, ts.URL, "--all")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	require.Len(t, *uris, 1)
	assert.Equal(t, "/api/v1/workers?include_dead=true", (*uris)[0])
}

func TestWorkersListUnauthorized(t *testing.T) {
	ts, _ := newWorkersCLIServer(t, http.StatusUnauthorized, `{"error":"unauthorized"}`)

	code, stdout, stderr := runWorkersCLI(t, ts.URL, "--token", "wrong-token")
	require.NotEqual(t, cli.ExitSuccess, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "401")
	assert.Contains(t, stderr, "unauthorized")
}

func TestWorkersListIPColumnMissingShowsDash(t *testing.T) {
	ts, _ := newWorkersCLIServer(t, http.StatusOK, workersCLIFixture)

	code, stdout, stderr := runWorkersCLI(t, ts.URL)
	require.Equal(t, cli.ExitSuccess, code, stderr)

	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 3)

	gpuFields := strings.Fields(compactFields(lines[2]))
	require.GreaterOrEqual(t, len(gpuFields), 3)
	assert.Equal(t, "gpu-1-host/linux", gpuFields[1])
	assert.Equal(t, "-", gpuFields[2], "a worker without an ip attribute renders a dash")

	cpuFields := strings.Fields(compactFields(lines[1]))
	require.GreaterOrEqual(t, len(cpuFields), 3)
	assert.Equal(t, "10.0.0.11", cpuFields[2])
}

const workersRuntimeCLIFixture = `{
  "workers": [
    {
      "process_id": "iso-1",
      "app_id": "sofa-worker",
      "status": "HEALTHY",
      "allow_host_sandbox": false,
      "supported_runtimes": ["docker", "katacontainer", "nerdctl"],
      "nested_virt": true,
      "attributes": {
        "os": "linux",
        "arch": "amd64",
        "hostname": "iso-1-host",
        "ip": "10.0.0.31",
        "runtime": "docker,katacontainer,nerdctl",
        "cpu.nested_virt": "true"
      },
      "resources": {
        "total_milli_cpu": 16000,
        "allocatable_milli_cpu": 16000,
        "used_milli_cpu": 0,
        "total_memory_bytes": 34359738368,
        "allocatable_memory_bytes": 34359738368,
        "used_memory_bytes": 0,
        "active_slots": 0,
        "max_concurrency": 4
      },
      "active_leases": [],
      "devices": []
    },
    {
      "process_id": "cpu-2",
      "app_id": "sofa-worker",
      "status": "HEALTHY",
      "allow_host_sandbox": false,
      "supported_runtimes": ["docker"],
      "nested_virt": false,
      "attributes": {
        "os": "linux",
        "arch": "amd64",
        "hostname": "cpu-2-host",
        "ip": "10.0.0.32",
        "runtime": "docker",
        "cpu.nested_virt": "false"
      },
      "resources": {
        "total_milli_cpu": 8000,
        "allocatable_milli_cpu": 8000,
        "used_milli_cpu": 0,
        "total_memory_bytes": 17179869184,
        "allocatable_memory_bytes": 17179869184,
        "used_memory_bytes": 0,
        "active_slots": 0,
        "max_concurrency": 2
      },
      "active_leases": [],
      "devices": []
    }
  ],
  "pending_queue_depth": 0,
  "pending_claims": []
}`

func TestWorkersListRuntimesAndNestedVirt(t *testing.T) {
	ts, _ := newWorkersCLIServer(t, http.StatusOK, workersRuntimeCLIFixture)

	code, stdout, stderr := runWorkersCLI(t, ts.URL)
	require.Equal(t, cli.ExitSuccess, code, stderr)

	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 3)

	isoFields := strings.Fields(compactFields(lines[1]))
	require.GreaterOrEqual(t, len(isoFields), 6)
	assert.Equal(t, "iso-1", isoFields[0])
	assert.Equal(t, "docker,katacontainer,nerdctl", isoFields[4])
	assert.Equal(t, "yes", isoFields[5])

	cpuFields := strings.Fields(compactFields(lines[2]))
	require.GreaterOrEqual(t, len(cpuFields), 6)
	assert.Equal(t, "cpu-2", cpuFields[0])
	assert.Equal(t, "docker", cpuFields[4])
	assert.Equal(t, "no", cpuFields[5])
}

func TestWorkersListRuntimesFallbackToLegacyAttributes(t *testing.T) {
	// A pre-141 control plane omits both typed fields; the columns must still render.
	ts, _ := newWorkersCLIServer(t, http.StatusOK, workersCLIFixture)

	code, stdout, stderr := runWorkersCLI(t, ts.URL)
	require.Equal(t, cli.ExitSuccess, code, stderr)

	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 3)

	cpuFields := strings.Fields(compactFields(lines[1]))
	require.GreaterOrEqual(t, len(cpuFields), 6)
	assert.Equal(t, "docker,podman,host", cpuFields[4])
	assert.Equal(t, "no", cpuFields[5], "a worker without cpu.nested_virt renders no")

	gpuFields := strings.Fields(compactFields(lines[2]))
	require.GreaterOrEqual(t, len(gpuFields), 6)
	assert.Equal(t, "docker", gpuFields[4])
}

func TestWorkersListJSONPassesThroughRuntimeFields(t *testing.T) {
	ts, _ := newWorkersCLIServer(t, http.StatusOK, workersRuntimeCLIFixture)

	code, stdout, stderr := runWorkersCLI(t, ts.URL, "--json")
	require.Equal(t, cli.ExitSuccess, code, stderr)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &decoded))
	workers, ok := decoded["workers"].([]any)
	require.True(t, ok)
	require.Len(t, workers, 2)

	first, ok := workers[0].(map[string]any)
	require.True(t, ok)
	runtimes, ok := first["supported_runtimes"].([]any)
	require.True(t, ok, "supported_runtimes must be a JSON array")
	assert.Equal(t, []any{"docker", "katacontainer", "nerdctl"}, runtimes)
	assert.Equal(t, true, first["nested_virt"])

	second, ok := workers[1].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, false, second["nested_virt"])
}
