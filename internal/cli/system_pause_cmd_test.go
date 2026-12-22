package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type systemPauseCLICapture struct {
	mu           sync.Mutex
	pauseBodies  []map[string]any
	pauseCalls   int
	resumeCalls  int
	statusCalls  int
	statusPaused bool
	lastAffected []string
	lastResumed  []string
	statusResp   *run.SystemPauseResp
	resumeResp   *run.SystemPauseResp
}

func newSystemPauseCLIServer(t *testing.T) (*httptest.Server, *systemPauseCLICapture) {
	t.Helper()
	capture := &systemPauseCLICapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/system/pause":
			capture.mu.Lock()
			capture.statusCalls++
			paused := capture.statusPaused
			affected := capture.lastAffected
			statusResp := capture.statusResp
			capture.mu.Unlock()
			if statusResp != nil {
				_ = json.NewEncoder(w).Encode(statusResp)
				return
			}
			_ = json.NewEncoder(w).Encode(run.SystemPauseResp{
				Paused:            paused,
				GlobalPausedCount: 1,
				ManualPausedCount: 2,
				AffectedRunIDs:    affected,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/system/pause":
			body := map[string]any{}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			capture.mu.Lock()
			capture.pauseBodies = append(capture.pauseBodies, body)
			capture.pauseCalls++
			capture.statusPaused = true
			capture.lastAffected = []string{"run-b", "run-d"}
			capture.mu.Unlock()
			reason, _ := body["reason"].(string)
			_ = json.NewEncoder(w).Encode(run.SystemPauseResp{
				Paused:            true,
				Reason:            reason,
				GlobalPausedCount: 2,
				ManualPausedCount: 2,
				AffectedRunIDs:    []string{"run-b", "run-d"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/system/resume":
			capture.mu.Lock()
			capture.resumeCalls++
			capture.statusPaused = false
			capture.lastAffected = nil
			capture.lastResumed = []string{"run-b", "run-d"}
			resumed := capture.lastResumed
			resumeResp := capture.resumeResp
			capture.mu.Unlock()
			if resumeResp != nil {
				_ = json.NewEncoder(w).Encode(resumeResp)
				return
			}
			_ = json.NewEncoder(w).Encode(run.SystemPauseResp{
				Paused:            false,
				ManualPausedCount: 2,
				ResumedRunIDs:     resumed,
				AffectedRunIDs:    resumed,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, capture
}

func TestSystemPauseCommand_AllGraceAndStatus(t *testing.T) {
	srv, capture := newSystemPauseCLIServer(t)

	code, out, stderr := runPauseCLI(t, srv, "pause", "--status")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	assert.Contains(t, out, "System paused=false global_paused_count=1 manual_paused_count=2")

	code, out, stderr = runPauseCLI(t, srv, "pause", "--all", "--grace", "30s", "--reason", "maintenance")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	assert.Contains(t, out, "System paused=true global_paused_count=2 manual_paused_count=2")
	assert.Contains(t, out, "Reason: maintenance")
	assert.Contains(t, out, "Affected runs: run-b, run-d")
	capture.mu.Lock()
	require.Len(t, capture.pauseBodies, 1)
	body := capture.pauseBodies[0]
	capture.mu.Unlock()
	assert.EqualValues(t, 30, body["grace_seconds"])
	assert.Equal(t, "maintenance", body["reason"])
	assert.NotContains(t, body, "mode")

	code, _, stderr = runPauseCLI(t, srv, "pause", "--all", "--immediate")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	capture.mu.Lock()
	require.Len(t, capture.pauseBodies, 2)
	body = capture.pauseBodies[1]
	capture.mu.Unlock()
	assert.Equal(t, map[string]any{"immediate": true}, body)

	code, out, stderr = runPauseCLI(t, srv, "resume", "--all")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	assert.Contains(t, out, "System paused=false")
	assert.Contains(t, out, "Resumed runs: run-b, run-d")
	capture.mu.Lock()
	assert.Equal(t, 2, capture.pauseCalls)
	assert.Equal(t, 1, capture.resumeCalls)
	assert.Equal(t, 1, capture.statusCalls)
	capture.mu.Unlock()
}

func TestSystemPauseCommand_ResumeReportsPendingQueuedResumedAndFailedDistinctly(t *testing.T) {
	srv, capture := newSystemPauseCLIServer(t)
	capture.mu.Lock()
	capture.resumeResp = &run.SystemPauseResp{
		Paused:            false,
		ManualPausedCount: 1,
		PendingRunIDs:     []string{"run-confirm", "run-queued", "run-failed"},
		PendingCount:      3,
		AppliedRunIDs:     []string{"run-confirm", "run-queued"},
		QueuedRunIDs:      []string{"run-queued"},
		QueuedCount:       1,
		ResumedRunIDs:     []string{"run-confirm"},
		FailedRuns:        map[string]string{"run-failed": "temporary worker outage"},
	}
	capture.statusResp = &run.SystemPauseResp{
		Paused:            false,
		ManualPausedCount: 1,
		AppliedRunIDs:     []string{"run-confirm", "run-queued"},
		QueuedRunIDs:      []string{"run-queued"},
		QueuedCount:       1,
		ResumedRunIDs:     []string{"run-confirm"},
		FailedRuns:        map[string]string{"run-failed": "temporary worker outage"},
	}
	capture.mu.Unlock()

	code, out, stderr := runPauseCLI(t, srv, "resume", "--all")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	assert.Contains(t, out, "Pending runs (3): run-confirm, run-queued, run-failed")
	assert.Contains(t, out, "Queued runs: run-queued")
	assert.Contains(t, out, "Resumed runs: run-confirm")
	assert.Contains(t, out, "Failed run run-failed: temporary worker outage")
	assert.NotContains(t, out, "Resumed runs: run-confirm, run-failed",
		"pending or failed targets must never be printed as confirmed resumed runs")

	code, out, stderr = runPauseCLI(t, srv, "pause", "--status")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	assert.Contains(t, out, "Resumed runs: run-confirm")
	assert.Contains(t, out, "Queued runs: run-queued")
	assert.Contains(t, out, "Failed run run-failed: temporary worker outage")
}

func TestSystemPauseCommand_UsageErrors(t *testing.T) {
	srv, capture := newSystemPauseCLIServer(t)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "pause all with run id", args: []string{"pause", "--all", "run-1"}, want: "does not accept a run id"},
		{name: "pause status with all", args: []string{"pause", "--status", "--all"}, want: "--status cannot be combined"},
		{name: "pause immediate and grace", args: []string{"pause", "--all", "--grace", "10s", "--immediate"}, want: "mutually exclusive"},
		{name: "resume all with run id", args: []string{"resume", "--all", "run-1"}, want: "does not accept a run id"},
		{name: "resume without arg or all", args: []string{"resume"}, want: "requires exactly 1 arg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var outBuf, errBuf bytes.Buffer
			fullArgs := append(append([]string{}, tc.args...), "--server", srv.URL)
			code := cli.Run(t.Context(), fullArgs, strings.NewReader(""), &outBuf, &errBuf, cli.Options{WorkingDir: t.TempDir()})
			assert.Equal(t, cli.ExitUsage, code, errBuf.String())
			assert.Contains(t, errBuf.String(), tc.want)
		})
	}
	capture.mu.Lock()
	assert.Empty(t, capture.pauseBodies)
	assert.Zero(t, capture.resumeCalls)
	capture.mu.Unlock()
}
