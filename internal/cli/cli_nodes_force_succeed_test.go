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

type nodesForceSucceedCLIStub struct {
	mu       sync.Mutex
	calls    int
	method   string
	path     string
	token    string
	body     map[string]any
	failCode int
	failBody string
}

func (s *nodesForceSucceedCLIStub) handler(t *testing.T) http.Handler {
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
			"succeeded":           true,
			"force_accepted":      true,
			"run_id":              "run-158",
			"node_addr":           "worker.w1",
			"status":              "SUCCEEDED",
			"work_branch":         "sofa/work/run-158/worker.w1",
			"commit_sha":          "abc123",
			"awakened_downstream": []string{"worker.w2", "preserve.out"},
			"run_status":          "RUNNING",
			"checkpoint_seq":      2,
			"checkpoint_sha":      "abc123",
			"gatekeeper_verified": true,
		})
	})
}

func TestCLINodesForceSucceed_Success(t *testing.T) {
	stub := &nodesForceSucceedCLIStub{}
	ts := httptest.NewServer(stub.handler(t))
	defer ts.Close()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{
		"nodes", "force-succeed", "run-158", "worker.w1",
		"--reason", "hand off validated checkpoint",
		"--allow-unverified-gatekeeper",
	}, strings.NewReader(""), &outBuf, &errBuf, newNodesResumeCLIOpts(ts.URL))
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())
	assert.Empty(t, strings.TrimSpace(errBuf.String()))

	output := outBuf.String()
	assert.Contains(t, output, "Force-succeed accepted for worker.w1")
	assert.Contains(t, output, "status=SUCCEEDED")
	assert.Contains(t, output, "run_status=RUNNING")
	assert.Contains(t, output, "work_branch=sofa/work/run-158/worker.w1")
	assert.Contains(t, output, "commit_sha=abc123")
	assert.Contains(t, output, "gatekeeper_verified=true")
	assert.Contains(t, output, "awakened_downstream=worker.w2,preserve.out")

	stub.mu.Lock()
	defer stub.mu.Unlock()
	assert.Equal(t, 1, stub.calls)
	assert.Equal(t, http.MethodPost, stub.method)
	assert.Equal(t, "/api/v1/runs/run-158/nodes/worker.w1/force-succeed", stub.path)
	assert.Contains(t, stub.token, "cli-token")
	assert.Equal(t, "hand off validated checkpoint", stub.body["reason"])
	assert.Equal(t, true, stub.body["allow_unverified_gatekeeper"])
}

func TestCLINodesForceSucceed_DefaultsAllowUnverifiedFalse(t *testing.T) {
	stub := &nodesForceSucceedCLIStub{}
	ts := httptest.NewServer(stub.handler(t))
	defer ts.Close()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{
		"nodes", "force-succeed", "run-158", "worker.w1", "--reason", "override",
	}, strings.NewReader(""), &outBuf, &errBuf, newNodesResumeCLIOpts(ts.URL))
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())

	stub.mu.Lock()
	defer stub.mu.Unlock()
	assert.Equal(t, false, stub.body["allow_unverified_gatekeeper"])
}

func TestCLINodesForceSucceed_UsageErrors(t *testing.T) {
	stub := &nodesForceSucceedCLIStub{}
	ts := httptest.NewServer(stub.handler(t))
	defer ts.Close()
	opts := newNodesResumeCLIOpts(ts.URL)

	tests := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "missing reason",
			args: []string{"nodes", "force-succeed", "run-158", "worker.w1"},
			want: "reason",
		},
		{
			name: "whitespace reason",
			args: []string{"nodes", "force-succeed", "run-158", "worker.w1", "--reason", "   "},
			want: "reason",
		},
		{
			name: "missing node argument",
			args: []string{"nodes", "force-succeed", "run-158", "--reason", "x"},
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

func TestCLINodesForceSucceed_GuardRefusal(t *testing.T) {
	stub := &nodesForceSucceedCLIStub{
		failCode: http.StatusConflict,
		failBody: `{"error":"gatekeeper verification is required; set allow_unverified_gatekeeper=true","error_code":"GATEKEEPER_UNVERIFIED","code":"GATEKEEPER_UNVERIFIED"}`,
	}
	ts := httptest.NewServer(stub.handler(t))
	defer ts.Close()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{
		"nodes", "force-succeed", "run-158", "worker.w1", "--reason", "override",
	}, strings.NewReader(""), &outBuf, &errBuf, newNodesResumeCLIOpts(ts.URL))
	assert.Equal(t, cli.ExitFailure, code)
	assert.Contains(t, errBuf.String(), "GATEKEEPER_UNVERIFIED")
	assert.Contains(t, errBuf.String(), "allow_unverified_gatekeeper")
}
