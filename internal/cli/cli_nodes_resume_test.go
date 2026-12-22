package cli_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type nodesResumeCLIStub struct {
	mu       sync.Mutex
	calls    int
	method   string
	path     string
	token    string
	body     map[string]any
	failCode int
	failBody string
}

func (s *nodesResumeCLIStub) handler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		s.mu.Lock()
		s.calls++
		s.method = r.Method
		s.path = r.URL.Path
		s.token = r.Header.Get("Authorization")
		s.body = body
		failCode, failBody := s.failCode, s.failBody
		s.mu.Unlock()
		if failCode != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(failCode)
			_, _ = w.Write([]byte(failBody))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resumed":         true,
			"run_id":          "run-157",
			"node_addr":       "worker.w1",
			"status":          "QUEUED_SLOT",
			"generation":      2,
			"qc_round_budget": 6,
			"checkpoint_ref":  "runs/run-157/checkpoints/worker.w1/seq-000006.json",
		})
	})
}

func newNodesResumeCLIOpts(url string) cli.Options {
	return cli.Options{
		LookupEnv: mapLookupEnv(map[string]string{
			"SOFA_SERVER_ADDR": url,
			"SOFA_API_TOKEN":   "cli-token",
		}),
	}
}

func TestCLINodesResume_FromCheckpointWithGuidance(t *testing.T) {
	stub := &nodesResumeCLIStub{}
	ts := httptest.NewServer(stub.handler(t))
	defer ts.Close()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{
		"nodes", "resume", "run-157", "worker.w1",
		"--extra-qc-rounds", "2",
		"--message", "keep going from checkpoint",
	}, strings.NewReader(""), &outBuf, &errBuf, newNodesResumeCLIOpts(ts.URL))
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())
	assert.Empty(t, strings.TrimSpace(errBuf.String()))

	output := outBuf.String()
	assert.Contains(t, output, "Resume accepted for worker.w1")
	assert.Contains(t, output, "status=QUEUED_SLOT")
	assert.Contains(t, output, "generation=2")
	assert.Contains(t, output, "qc_round_budget=6")
	assert.Contains(t, output, "checkpoint=runs/run-157/checkpoints/worker.w1/seq-000006.json")

	stub.mu.Lock()
	defer stub.mu.Unlock()
	assert.Equal(t, 1, stub.calls)
	assert.Equal(t, http.MethodPost, stub.method)
	assert.Equal(t, "/api/v1/runs/run-157/nodes/worker.w1/resume", stub.path)
	assert.Contains(t, stub.token, "cli-token")
	assert.Equal(t, true, stub.body["reset_qc_rounds"])
	assert.EqualValues(t, 2, stub.body["extra_qc_rounds"])
	assert.Equal(t, "keep going from checkpoint", stub.body["message"])
}

func TestCLINodesResume_NoResetAndDefaults(t *testing.T) {
	stub := &nodesResumeCLIStub{}
	ts := httptest.NewServer(stub.handler(t))
	defer ts.Close()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{
		"nodes", "resume", "run-157", "worker.w1", "--no-reset-qc-rounds",
	}, strings.NewReader(""), &outBuf, &errBuf, newNodesResumeCLIOpts(ts.URL))
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())

	stub.mu.Lock()
	defer stub.mu.Unlock()
	assert.Equal(t, http.MethodPost, stub.method)
	assert.Equal(t, "/api/v1/runs/run-157/nodes/worker.w1/resume", stub.path)
	assert.Equal(t, false, stub.body["reset_qc_rounds"])
	_, hasExtra := stub.body["extra_qc_rounds"]
	_, hasMessage := stub.body["message"]
	assert.False(t, hasExtra, "zero extra rounds must be omitted from the request")
	assert.False(t, hasMessage, "empty guidance must be omitted from the request")
}

func TestCLINodesResume_UsageErrors(t *testing.T) {
	stub := &nodesResumeCLIStub{}
	ts := httptest.NewServer(stub.handler(t))
	defer ts.Close()
	opts := newNodesResumeCLIOpts(ts.URL)

	tests := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "negative extra rounds",
			args: []string{"nodes", "resume", "run-157", "worker.w1", "--extra-qc-rounds", "-1"},
			want: "extra-qc-rounds",
		},
		{
			name: "missing node argument",
			args: []string{"nodes", "resume", "run-157"},
			want: "accepts 2 arg",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var outBuf, errBuf bytes.Buffer
			code := cli.Run(t.Context(), tc.args, strings.NewReader(""), &outBuf, &errBuf, opts)
			assert.Equal(t, cli.ExitUsage, code)
			assert.Contains(t, strings.ToLower(errBuf.String()), strings.ToLower(tc.want))
		})
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	assert.Zero(t, stub.calls, "usage errors must never reach the server")
}

func TestCLINodesResume_NoCheckpointFailure(t *testing.T) {
	stub := &nodesResumeCLIStub{
		failCode: http.StatusConflict,
		failBody: `{"error":"node worker.w1 has no valid persisted checkpoint; use full rerun instead","error_code":"NO_CHECKPOINT","code":"NO_CHECKPOINT"}`,
	}
	ts := httptest.NewServer(stub.handler(t))
	defer ts.Close()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{
		"nodes", "resume", "run-157", "worker.w1",
	}, strings.NewReader(""), &outBuf, &errBuf, newNodesResumeCLIOpts(ts.URL))
	assert.Equal(t, cli.ExitFailure, code)
	assert.Contains(t, errBuf.String(), "NO_CHECKPOINT")
	assert.Contains(t, errBuf.String(), "rerun")
}
