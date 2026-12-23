package cli_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type estopCLICapture struct {
	mu     sync.Mutex
	bodies []map[string]any
}

func newEstopCLIServer(t *testing.T, resp run.SystemPauseResp) (*httptest.Server, *estopCLICapture) {
	t.Helper()
	capture := &estopCLICapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/api/v1/system/emergency-stop") {
			http.NotFound(w, r)
			return
		}
		body := map[string]any{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		capture.mu.Lock()
		capture.bodies = append(capture.bodies, body)
		capture.mu.Unlock()
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, capture
}

func TestEstopCommand_PostsReasonAndPrintsConfirmedZeroSlots(t *testing.T) {
	srv, capture := newEstopCLIServer(t, run.SystemPauseResp{
		Paused:            true,
		EStop:             true,
		PauseSource:       run.PauseSourceEstop,
		Reason:            "runaway tokens",
		KilledLeases:      3,
		AffectedRunIDs:    []string{"run-1"},
		WorkerAcks:        []run.WorkerEstopAck{{WorkerAppID: "worker-a", KilledLeases: 2}},
		WorkerEstopStatus: run.WorkerEstopStatusConfirmed,
	})

	code, out, errOut := runPauseCLI(t, srv, "estop", "--reason", "runaway tokens")
	require.Equal(t, 0, code, errOut)
	assert.Contains(t, out, "System E-Stop estop=true paused=true killed_leases=3")
	assert.Contains(t, out, "Reason: runaway tokens")
	assert.Contains(t, out, "Affected runs: run-1")
	assert.Contains(t, out, "worker-a: killed_leases=2")
	assert.Contains(t, out, "All worker slots confirmed zero")

	capture.mu.Lock()
	defer capture.mu.Unlock()
	require.Len(t, capture.bodies, 1)
	assert.Equal(t, "runaway tokens", capture.bodies[0]["reason"])
}

func TestEstopCommand_ReportsUnreachableWorkersWithoutConfirmingZero(t *testing.T) {
	srv, _ := newEstopCLIServer(t, run.SystemPauseResp{
		Paused:             true,
		EStop:              true,
		PauseSource:        run.PauseSourceEstop,
		KilledLeases:       1,
		UnreachableWorkers: []string{"worker-b"},
		WorkerEstopStatus:  run.WorkerEstopStatusUnreachable,
	})

	code, out, errOut := runPauseCLI(t, srv, "estop")
	require.Equal(t, 0, code, errOut)
	assert.Contains(t, out, "Unreachable workers (1): worker-b")
	assert.NotContains(t, out, "All worker slots confirmed zero")
}

func TestEstopCommand_ReportsDiscoveryFailureWithoutConfirmingZero(t *testing.T) {
	srv, _ := newEstopCLIServer(t, run.SystemPauseResp{
		Paused:               true,
		EStop:                true,
		PauseSource:          run.PauseSourceEstop,
		WorkerEstopStatus:    run.WorkerEstopStatusDiscoveryFailed,
		WorkerDiscoveryError: "registry unavailable",
	})

	code, out, errOut := runPauseCLI(t, srv, "estop")
	require.Equal(t, 0, code, errOut)
	assert.Contains(t, out, "Worker slots UNCONFIRMED (discovery failed): registry unavailable")
	assert.NotContains(t, out, "All worker slots confirmed zero")
}

func TestEstopCommand_ReportsPendingWorkerStatusAndRegistryLatchError(t *testing.T) {
	srv, _ := newEstopCLIServer(t, run.SystemPauseResp{
		Paused:             true,
		EStop:              true,
		PauseSource:        run.PauseSourceEstop,
		WorkerEstopStatus:  run.WorkerEstopStatusPending,
		RegistryLatchError: "registry actor unavailable",
	})

	code, out, errOut := runPauseCLI(t, srv, "estop")
	require.Equal(t, 0, code, errOut)
	assert.Contains(t, out, "Worker slot state unconfirmed (worker outcomes pending)")
	assert.Contains(t, out, "Registry reconnect latch pending: registry actor unavailable")
	assert.NotContains(t, out, "All worker slots confirmed zero")
}
