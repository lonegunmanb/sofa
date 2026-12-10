package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sidecarTopicForTest = "sofa.node.sidecar"

// runRunsAskCLI executes `sofa runs ask ...` against an httptest server.
func runRunsAskCLI(t *testing.T, serverURL string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	full := append([]string{"runs", "ask"}, args...)
	full = append(full, "--server", serverURL)
	code := cli.Run(context.Background(), full, nil, &stdout, &stderr, cli.Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		WorkingDir: t.TempDir(),
	})
	return code, stdout.String(), stderr.String()
}

func writeSidecarFrame(t *testing.T, conn *websocket.Conn, payload map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Errorf("marshal sidecar payload: %v", err)
		return
	}
	kind, _ := payload["kind"].(string)
	envelope, err := json.Marshal(server.WSEvent{
		Topic:   sidecarTopicForTest,
		Type:    kind,
		Payload: raw,
	})
	if err != nil {
		t.Errorf("marshal ws envelope: %v", err)
		return
	}
	if err := conn.Write(context.Background(), websocket.MessageText, envelope); err != nil {
		t.Errorf("write sidecar frame: %v", err)
	}
}

func sidecarEventPayload(turnID, kind, text string) map[string]any {
	return map[string]any{
		"run_id":             "run-1",
		"node_addr":          "worker.build",
		"epoch":              1,
		"turn_id":            turnID,
		"sidecar_session_id": "ss-1",
		"source_role":        "work",
		"source_session_id":  "src-1",
		"kind":               kind,
		"text":               text,
	}
}

func writeSidecarAccepted(w http.ResponseWriter, turnID string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"turn_id":            turnID,
		"sidecar_session_id": "ss-1",
		"source_role":        "work",
		"source_session_id":  "src-1",
	})
}

// TestRunsAskSubscribeBeforeSendLosesNoFirstPacket pins the exact WebSocket route and proves the
// first `sidecar.delta` is buffered before the POST is sent, even when the server emits it before
// returning 202.
func TestRunsAskSubscribeBeforeSendLosesNoFirstPacket(t *testing.T) {
	t.Parallel()

	var gotQuery atomic.Value
	deltaSent := make(chan struct{})
	postDone := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/ws":
			gotQuery.Store(r.URL.RawQuery)
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			writeSidecarFrame(t, conn, sidecarEventPayload("sturn-other", "sidecar.delta", "FOREIGN"))
			writeSidecarFrame(t, conn, sidecarEventPayload("sturn-1", "sidecar.delta", "hel"))
			close(deltaSent)
			<-postDone
			writeSidecarFrame(t, conn, sidecarEventPayload("sturn-1", "sidecar.delta", "lo"))
			writeSidecarFrame(t, conn, sidecarEventPayload("sturn-1", "sidecar.turn_completed", "hello world"))
			<-r.Context().Done()
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs/run-1/nodes/worker.build/sidecar-ask":
			<-deltaSent
			writeSidecarAccepted(w, "sturn-1")
			close(postDone)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	code, stdout, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "why is the build red?")
	require.Equal(t, 0, code, stderr)
	assert.Equal(t, "hello world", stdout, "turn_completed must backfill the dropped suffix")
	assert.Equal(t, "run_id=run-1&topics="+sidecarTopicForTest, gotQuery.Load())
	assert.NotContains(t, stdout, "FOREIGN", "events from another turn_id must be ignored")
}

// TestRunsAskReasoningIsSilentByDefault covers the --reasoning switch.
func TestRunsAskReasoningIsSilentByDefault(t *testing.T) {
	t.Parallel()

	newServer := func(t *testing.T) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/ws":
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = conn.CloseNow() }()
				writeSidecarFrame(t, conn, sidecarEventPayload("sturn-1", "sidecar.reasoning_delta", "secret-thought"))
				writeSidecarFrame(t, conn, sidecarEventPayload("sturn-1", "sidecar.delta", "answer"))
				writeSidecarFrame(t, conn, sidecarEventPayload("sturn-1", "sidecar.turn_completed", "answer"))
				<-r.Context().Done()
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs/run-1/nodes/worker.build/sidecar-ask":
				writeSidecarAccepted(w, "sturn-1")
			default:
				http.NotFound(w, r)
			}
		}))
	}

	t.Run("default is silent", func(t *testing.T) {
		t.Parallel()
		srv := newServer(t)
		defer srv.Close()
		code, stdout, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "why?")
		require.Equal(t, 0, code, stderr)
		assert.Equal(t, "answer", stdout)
		assert.NotContains(t, stderr, "secret-thought")
	})

	t.Run("--reasoning mirrors reasoning to stderr", func(t *testing.T) {
		t.Parallel()
		srv := newServer(t)
		defer srv.Close()
		code, stdout, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "why?", "--reasoning")
		require.Equal(t, 0, code, stderr)
		assert.Equal(t, "answer", stdout)
		assert.Contains(t, stderr, "secret-thought")
	})
}

// TestRunsAskJSONEmitsMatchingEventsAsNDJSON covers --json.
func TestRunsAskJSONEmitsMatchingEventsAsNDJSON(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/ws":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			for _, kind := range []string{
				"sidecar.turn_started",
				"sidecar.reasoning_delta",
				"sidecar.delta",
				"sidecar.tool_start",
				"sidecar.tool_complete",
				"sidecar.turn_completed",
			} {
				writeSidecarFrame(t, conn, sidecarEventPayload("sturn-1", kind, "chunk"))
			}
			writeSidecarFrame(t, conn, sidecarEventPayload("sturn-other", "sidecar.delta", "FOREIGN"))
			<-r.Context().Done()
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs/run-1/nodes/worker.build/sidecar-ask":
			writeSidecarAccepted(w, "sturn-1")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	code, stdout, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "why?", "--json")
	require.Equal(t, 0, code, stderr)

	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	require.Len(t, lines, 6, "stdout: %q", stdout)
	var kinds []string
	for _, line := range lines {
		var ev map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &ev), "line %q must be JSON", line)
		assert.Equal(t, "sturn-1", ev["turn_id"])
		kind, _ := ev["kind"].(string)
		kinds = append(kinds, kind)
	}
	assert.Equal(t, []string{
		"sidecar.turn_started",
		"sidecar.reasoning_delta",
		"sidecar.delta",
		"sidecar.tool_start",
		"sidecar.tool_complete",
		"sidecar.turn_completed",
	}, kinds)
	assert.NotContains(t, stdout, "FOREIGN")
}

// TestRunsAskStatusFetchesCapabilityAndHistory covers --status in both renderings.
func TestRunsAskStatusFetchesCapabilityAndHistory(t *testing.T) {
	t.Parallel()

	statusDoc := `{"running":true,"supported":true,"roles":[{"role":"work","supports_session_fork":true}],"active":{"sidecar_session_id":"ss-1","source_role":"work","source_session_id":"src-1"},"turns":[{"turn_id":"sturn-1","status":"completed","question":"q","answer":"a"}]}`

	var gotPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/runs/run-1/nodes/worker.build/sidecar-ask" {
			http.NotFound(w, r)
			return
		}
		gotPath.Store(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(statusDoc))
	}))
	defer srv.Close()

	t.Run("human output", func(t *testing.T) {
		code, stdout, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "--status")
		require.Equal(t, 0, code, stderr)
		assert.Contains(t, stdout, "running=true")
		assert.Contains(t, stdout, "supported=true")
		assert.Contains(t, stdout, "role work supports_session_fork=true")
		assert.Contains(t, stdout, "turn sturn-1 status=completed")
		assert.Equal(t, "/api/v1/runs/run-1/nodes/worker.build/sidecar-ask", gotPath.Load())
	})

	t.Run("json output", func(t *testing.T) {
		code, stdout, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "--status", "--json")
		require.Equal(t, 0, code, stderr)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal([]byte(stdout), &decoded), "stdout: %q", stdout)
		assert.Equal(t, true, decoded["running"])
		assert.Equal(t, true, decoded["supported"])
	})
}

// TestRunsAskCloseDeletesSidecarSession covers --close.
func TestRunsAskCloseDeletesSidecarSession(t *testing.T) {
	t.Parallel()

	var gotMethod, gotPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/runs/run-1/nodes/worker.build/sidecar-ask" {
			http.NotFound(w, r)
			return
		}
		gotMethod.Store(r.Method)
		gotPath.Store(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"closed":true}`))
	}))
	defer srv.Close()

	t.Run("human output", func(t *testing.T) {
		code, stdout, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "--close")
		require.Equal(t, 0, code, stderr)
		assert.Contains(t, stdout, "closed=true")
		assert.Equal(t, http.MethodDelete, gotMethod.Load())
		assert.Equal(t, "/api/v1/runs/run-1/nodes/worker.build/sidecar-ask", gotPath.Load())
	})

	t.Run("json output", func(t *testing.T) {
		code, stdout, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "--close", "--json")
		require.Equal(t, 0, code, stderr)
		assert.Contains(t, stdout, `"closed":true`)
	})
}

// TestRunsAskFlagConflictsAreUsageErrors covers strict mutual exclusion, and proves no request is
// issued before the conflict is rejected.
func TestRunsAskFlagConflictsAreUsageErrors(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cases := map[string][]string{
		"no question":            {"run-1", "worker.build"},
		"missing positional":     {"run-1"},
		"question with status":   {"run-1", "worker.build", "why?", "--status"},
		"question with close":    {"run-1", "worker.build", "why?", "--close"},
		"status with close":      {"run-1", "worker.build", "--status", "--close"},
		"status with reset":      {"run-1", "worker.build", "--status", "--reset"},
		"close with role":        {"run-1", "worker.build", "--close", "--role", "work"},
		"invalid role":           {"run-1", "worker.build", "why?", "--role", "bogus"},
		"blank question":         {"run-1", "worker.build", "   "},
		"too many positional":    {"run-1", "worker.build", "why?", "extra"},
		"status with reset flag": {"run-1", "worker.build", "--status", "--reset=true"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			code, _, stderr := runRunsAskCLI(t, srv.URL, args...)
			assert.Equal(t, cli.ExitUsage, code, "stderr: %s", stderr)
			assert.Contains(t, stderr, "error:")
		})
	}
	assert.Zero(t, requests.Load(), "flag validation must run before any HTTP request")
}

// TestRunsAskCodedErrorsMapToUsageOrFailure covers the frozen exit-code contract for REST errors.
func TestRunsAskCodedErrorsMapToUsageOrFailure(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		statusCode int
		code       string
		wantExit   int
	}{
		{"invalid argument", http.StatusBadRequest, "INVALID_ARGUMENT", cli.ExitUsage},
		{"node not found", http.StatusNotFound, "NODE_NOT_FOUND", cli.ExitUsage},
		{"sidecar busy", http.StatusConflict, "SIDECAR_BUSY", cli.ExitUsage},
		{"unsupported capability", http.StatusUnprocessableEntity, "UNSUPPORTED_CAPABILITY", cli.ExitUsage},
		{"worker unavailable", http.StatusServiceUnavailable, "WORKER_UNAVAILABLE", cli.ExitFailure},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						return
					}
					defer func() { _ = conn.CloseNow() }()
					<-r.Context().Done()
				case http.MethodPost:
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.statusCode)
					_ = json.NewEncoder(w).Encode(map[string]any{"code": tc.code, "error": "rejected"})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			code, _, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "why?")
			assert.Equal(t, tc.wantExit, code, "stderr: %s", stderr)
			assert.Contains(t, stderr, tc.code)
		})
	}
}

// TestRunsAskStatusMapsNotFoundToUsage exercises APIError.Code through the status path.
func TestRunsAskStatusMapsNotFoundToUsage(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"RUN_NOT_FOUND","error":"run run-1 not found"}`))
	}))
	defer srv.Close()

	code, _, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "--status")
	assert.Equal(t, cli.ExitUsage, code)
	assert.Contains(t, stderr, "RUN_NOT_FOUND")
}

// TestRunsAskTurnFailuresExitFailure covers terminal stream failures.
func TestRunsAskTurnFailuresExitFailure(t *testing.T) {
	t.Parallel()

	cases := map[string]map[string]any{
		"turn failed":    sidecarEventPayload("sturn-1", "sidecar.turn_failed", "model exploded"),
		"session closed": sidecarEventPayload("sturn-1", "sidecar.session_closed", ""),
	}
	for name, failure := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					conn, err := websocket.Accept(w, r, nil)
					if err != nil {
						return
					}
					defer func() { _ = conn.CloseNow() }()
					writeSidecarFrame(t, conn, failure)
					<-r.Context().Done()
				case http.MethodPost:
					writeSidecarAccepted(w, "sturn-1")
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			code, _, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "why?")
			assert.Equal(t, cli.ExitFailure, code, "stderr: %s", stderr)
		})
	}
}

// TestRunsAskTimeoutExits124 covers --timeout.
func TestRunsAskTimeoutExits124(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			<-r.Context().Done()
		case http.MethodPost:
			writeSidecarAccepted(w, "sturn-1")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	code, _, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "why?", "--timeout", "50ms")
	assert.Equal(t, cli.ExitTimeout, code, "stderr: %s", stderr)
	assert.Contains(t, stderr, "timed out")
}

// TestRunsAskWebSocketCloseReconcilesWithGet covers the single GET fallback when the stream dies.
func TestRunsAskWebSocketCloseReconcilesWithGet(t *testing.T) {
	t.Parallel()

	var getCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/ws":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			_ = conn.Close(websocket.StatusNormalClosure, "")
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runs/run-1/nodes/worker.build/sidecar-ask":
			getCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"running":true,"supported":true,"turns":[{"turn_id":"sturn-1","status":"completed","question":"why?","answer":"recovered answer"}]}`))
		case r.Method == http.MethodPost:
			writeSidecarAccepted(w, "sturn-1")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	code, stdout, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "why?")
	require.Equal(t, 0, code, stderr)
	assert.Equal(t, "recovered answer", stdout)
	assert.Equal(t, int32(1), getCalls.Load(), "the close fallback must issue exactly one reconciliation GET")
}

// TestRunsAskAcceptsCaseInsensitiveRole covers --role normalization.
func TestRunsAskAcceptsCaseInsensitiveRole(t *testing.T) {
	t.Parallel()

	var body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			writeSidecarFrame(t, conn, sidecarEventPayload("sturn-1", "sidecar.turn_completed", "ok"))
			<-r.Context().Done()
		case http.MethodPost:
			var decoded map[string]any
			if r.Body != nil {
				_ = json.NewDecoder(r.Body).Decode(&decoded)
			}
			body.Store(decoded)
			writeSidecarAccepted(w, "sturn-1")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	code, stdout, stderr := runRunsAskCLI(t, srv.URL, "run-1", "worker.build", "why?", "--role", "QC", "--reset")
	require.Equal(t, 0, code, stderr)
	assert.Equal(t, "ok", stdout)
	decoded, _ := body.Load().(map[string]any)
	require.NotNil(t, decoded)
	assert.Equal(t, "qc", decoded["session_role"])
	assert.Equal(t, true, decoded["reset"])
	assert.Equal(t, "why?", decoded["question"])
}
