package cli_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type issue167CLIRequest struct {
	method, target, authorization string
	body                          map[string]json.RawMessage
	decodeErr                     error
}

func issue167CLIEndpoint(t *testing.T, status int, response any) (cli.Options, func() []issue167CLIRequest) {
	t.Helper()
	var mu sync.Mutex
	var calls []issue167CLIRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := issue167CLIRequest{method: r.Method, target: r.URL.EscapedPath(), authorization: r.Header.Get("Authorization")}
		if r.Method == http.MethodPost {
			call.decodeErr = json.NewDecoder(r.Body).Decode(&call.body)
		}
		mu.Lock()
		calls = append(calls, call)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(response)
	}))
	t.Cleanup(srv.Close)
	return cli.Options{LookupEnv: mapLookupEnv(map[string]string{
		"SOFA_SERVER_ADDR": srv.URL, "SOFA_API_TOKEN": "issue-167-cli-token",
	})}, func() []issue167CLIRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]issue167CLIRequest(nil), calls...)
	}
}

func issue167CLIRun(t *testing.T, args []string, opts cli.Options) (int, string, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	code := cli.Run(t.Context(), args, strings.NewReader(""), &out, &stderr, opts)
	return code, out.String(), stderr.String()
}

func issue167CLIAssertRequest(t *testing.T, calls []issue167CLIRequest, target string) map[string]json.RawMessage {
	t.Helper()
	require.Len(t, calls, 1)
	require.NoError(t, calls[0].decodeErr)
	assert.Equal(t, http.MethodPost, calls[0].method)
	assert.Equal(t, target, calls[0].target)
	assert.Equal(t, "Bearer issue-167-cli-token", calls[0].authorization)
	return calls[0].body
}

func TestIssue167CLIDecision_RepeatableGrantAndLegacyAnswer(t *testing.T) {
	t.Parallel()
	const card = "card/編集?#%"
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "without grants"},
		{
			name: "repeatable literal globs",
			args: []string{"--grant-writable-path", "docs/{en,ja}/**", "--grant-writable-path=文書/guide.md"},
			want: `["docs/{en,ja}/**","文書/guide.md"]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.want != "" {
				t.Skip("pending implementation in next worker")
			}
			opts, calls := issue167CLIEndpoint(t, http.StatusOK, map[string]any{"accepted": true, "status": "WAITING_HUMAN"})
			args := append([]string{"decisions", "respond", card, "--run", "run-167", "--node", "worker.docs",
				"--choice", "accept", "--comment", "Please edit the guide."}, tc.args...)
			code, out, stderr := issue167CLIRun(t, args, opts)
			require.Equal(t, cli.ExitSuccess, code, stderr)
			assert.Contains(t, out, card)
			body := issue167CLIAssertRequest(t, calls(), "/api/v1/decisions/"+url.PathEscape(card)+"/respond")
			assert.JSONEq(t, `"run-167"`, string(body["run_id"]))
			assert.JSONEq(t, `"worker.docs"`, string(body["node_addr"]))
			assert.JSONEq(t, `"accept"`, string(body["selected_option"]))
			assert.JSONEq(t, `"Please edit the guide."`, string(body["answer_text"]))
			if tc.want == "" {
				assert.NotContains(t, body, "grant_writable_paths")
			} else {
				assert.JSONEq(t, tc.want, string(body["grant_writable_paths"]))
			}
		})
	}
}

func TestIssue167CLINodeGrant_RepeatablePathsAndOptionalReason(t *testing.T) {
	t.Parallel()
	const node = `dynamic_worker.docs["文書/#%"]`
	for _, reason := range []string{"", "Update the Japanese guide."} {
		t.Run("reason="+reason, func(t *testing.T) {
			t.Skip("pending implementation in next worker")
			opts, calls := issue167CLIEndpoint(t, http.StatusOK, map[string]any{
				"initial_writable_paths": []string{"src/"}, "granted_writable_paths": []string{"docs/日本語/**", "guide/{a,b}.md"},
				"effective_writable_paths": []string{"src/", "docs/日本語/**", "guide/{a,b}.md"},
			})
			args := []string{"runs", "nodes", "grant-writable-paths", "run-167", node, "--path", "docs/日本語/**", "--path=guide/{a,b}.md"}
			if reason != "" {
				args = append(args, "--reason", reason)
			}
			code, _, stderr := issue167CLIRun(t, args, opts)
			require.Equal(t, cli.ExitSuccess, code, stderr)
			assert.Empty(t, stderr)
			body := issue167CLIAssertRequest(t, calls(), "/api/v1/runs/run-167/nodes/"+url.PathEscape(node)+"/writable-paths")
			assert.JSONEq(t, `["docs/日本語/**","guide/{a,b}.md"]`, string(body["paths"]))
			var actualReason string
			if raw, ok := body["reason"]; ok {
				require.NoError(t, json.Unmarshal(raw, &actualReason))
			}
			assert.Equal(t, reason, actualReason)
		})
	}
}

func TestIssue167CLINodeGrant_UsageDoesNotSendRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"missing node", []string{"run-167", "--path", "docs/**"}, "arg"},
		{"missing path", []string{"run-167", "worker.docs"}, "path"},
		{"missing flag value", []string{"run-167", "worker.docs", "--path"}, "path"},
		{"blank path", []string{"run-167", "worker.docs", "--path", " "}, "path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Skip("pending implementation in next worker")
			opts, calls := issue167CLIEndpoint(t, http.StatusOK, map[string]bool{"accepted": true})
			args := append([]string{"runs", "nodes", "grant-writable-paths"}, tc.args...)
			code, _, stderr := issue167CLIRun(t, args, opts)
			assert.Equal(t, cli.ExitUsage, code)
			assert.Contains(t, strings.ToLower(stderr), tc.want)
			assert.Empty(t, calls())
		})
	}
}

func TestIssue167CLIWritablePaths_ServerRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		args   []string
		status int
	}{
		{"terminal node", []string{"runs", "nodes", "grant-writable-paths", "run-167", "worker.docs", "--path", "docs/**"}, http.StatusConflict},
		{"invalid decision grant", []string{"decisions", "respond", "card-167", "--run", "run-167", "--node", "worker.docs", "--comment", "continue", "--grant-writable-path", "docs/**"}, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Skip("pending implementation in next worker")
			message := strings.Repeat("grant scope rejected; ", 27) + "no changes applied"
			require.Greater(t, len(message), 512)
			opts, calls := issue167CLIEndpoint(t, tc.status, map[string]string{"error": message})
			code, out, stderr := issue167CLIRun(t, tc.args, opts)
			assert.Equal(t, cli.ExitFailure, code)
			assert.Contains(t, stderr, message)
			assert.NotContains(t, out, "accepted")
			require.Len(t, calls(), 1)
		})
	}
}
