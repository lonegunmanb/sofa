package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type pauseCLICapture struct {
	mu          sync.Mutex
	pauseBodies []map[string]any
	pauseQuery  []url.Values
	resumeCalls int
}

func newPauseCLIServer(t *testing.T, resumeQueued bool) (*httptest.Server, *pauseCLICapture) {
	t.Helper()
	capture := &pauseCLICapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pause"):
			body := map[string]any{}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			capture.mu.Lock()
			capture.pauseBodies = append(capture.pauseBodies, body)
			capture.pauseQuery = append(capture.pauseQuery, r.URL.Query())
			capture.mu.Unlock()
			_ = json.NewEncoder(w).Encode(run.PauseRunResp{Paused: true, RunID: "run-1", Status: run.RunStatusPausing})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resume"):
			capture.mu.Lock()
			capture.resumeCalls++
			capture.mu.Unlock()
			_ = json.NewEncoder(w).Encode(run.ResumeRunResp{Resumed: true, RunID: "run-1", Status: run.RunStatusRunning, Queued: resumeQueued})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, capture
}

func runPauseCLI(t *testing.T, srv *httptest.Server, args ...string) (int, string, string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	fullArgs := append([]string{}, args...)
	fullArgs = append(fullArgs, "--server", srv.URL)
	code := cli.Run(t.Context(), fullArgs, strings.NewReader(""), &outBuf, &errBuf, cli.Options{WorkingDir: t.TempDir()})
	return code, outBuf.String(), errBuf.String()
}

func singlePauseCapture(t *testing.T, capture *pauseCLICapture) (map[string]any, url.Values) {
	t.Helper()
	capture.mu.Lock()
	defer capture.mu.Unlock()
	require.Len(t, capture.pauseBodies, 1)
	return capture.pauseBodies[0], capture.pauseQuery[0]
}

func TestPauseCommand_NoGraceSendsEmptyBody(t *testing.T) {
	srv, capture := newPauseCLIServer(t, false)
	code, out, stderr := runPauseCLI(t, srv, "pause", "run-1")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	body, query := singlePauseCapture(t, capture)
	assert.Empty(t, body)
	assert.Empty(t, query.Get("mode"))
	assert.Contains(t, out, "Run run-1 status=PAUSING (paused=true)")
}

func TestPauseCommand_GraceFlagConvertedToSeconds(t *testing.T) {
	for _, tc := range []struct {
		duration string
		want     float64
	}{
		{duration: "90s", want: 90},
		{duration: "1500ms", want: 1},
	} {
		t.Run(tc.duration, func(t *testing.T) {
			srv, capture := newPauseCLIServer(t, false)
			code, _, stderr := runPauseCLI(t, srv, "pause", "run-1", "--grace", tc.duration)
			require.Equal(t, cli.ExitSuccess, code, stderr)
			body, query := singlePauseCapture(t, capture)
			assert.Equal(t, tc.want, body["grace_seconds"])
			assert.Empty(t, query.Get("mode"))
		})
	}
}

func TestPauseCommand_NonPositiveGraceIsUsageError(t *testing.T) {
	for _, duration := range []string{"-5s", "0s", "500ms"} {
		t.Run(duration, func(t *testing.T) {
			srv, capture := newPauseCLIServer(t, false)
			code, _, stderr := runPauseCLI(t, srv, "pause", "run-1", "--grace", duration)
			assert.Equal(t, cli.ExitUsage, code)
			assert.Contains(t, stderr, "invalid --grace")
			capture.mu.Lock()
			assert.Empty(t, capture.pauseBodies)
			capture.mu.Unlock()
		})
	}
}

func TestPauseCommand_ImmediateFlagSendsImmediate(t *testing.T) {
	srv, capture := newPauseCLIServer(t, false)
	code, _, stderr := runPauseCLI(t, srv, "pause", "run-1", "--immediate")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	body, _ := singlePauseCapture(t, capture)
	assert.Equal(t, map[string]any{"immediate": true}, body)
}

func TestPauseCommand_ImmediateAndGraceMutuallyExclusive(t *testing.T) {
	srv, capture := newPauseCLIServer(t, false)
	code, _, stderr := runPauseCLI(t, srv, "pause", "run-1", "--immediate", "--grace", "10s")
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, stderr, "--immediate and --grace are mutually exclusive")
	capture.mu.Lock()
	assert.Empty(t, capture.pauseBodies)
	capture.mu.Unlock()
}

func TestPauseCommand_ModeFlagRemoved(t *testing.T) {
	srv, capture := newPauseCLIServer(t, false)
	code, _, stderr := runPauseCLI(t, srv, "pause", "run-1", "--mode", "planned")
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, stderr, "unknown flag: --mode")
	capture.mu.Lock()
	assert.Empty(t, capture.pauseBodies)
	capture.mu.Unlock()
}

func TestResumeCommand_PrintsQueuedNotice(t *testing.T) {
	srv, capture := newPauseCLIServer(t, true)
	code, out, stderr := runPauseCLI(t, srv, "resume", "run-1")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	assert.Contains(t, out, "Resume queued: run run-1 is still pausing and will resume automatically once paused")
	capture.mu.Lock()
	assert.Equal(t, 1, capture.resumeCalls)
	capture.mu.Unlock()
}
