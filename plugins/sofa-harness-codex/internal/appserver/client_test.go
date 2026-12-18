package appserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// The test binary doubles as a fake codex app server so the client is exercised
// against a real subprocess over real pipes rather than an in-memory stub.
const (
	fakeServerEnv = "SOFA_APPSERVER_FAKE"
	fakeUserAgent = "SOFA_APPSERVER_FAKE_UA"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeServerEnv) == "1" {
		runFakeServer()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runFakeServer() {
	reader := bufio.NewReader(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	reply := ""
	sessionRequestSent := false

	write := func(v any) {
		payload, _ := json.Marshal(v)
		_, _ = out.Write(append(payload, '\n'))
		_ = out.Flush()
	}
	respond := func(id json.RawMessage, result any) {
		write(map[string]any{"id": id, "result": result})
	}
	respondErr := func(id json.RawMessage, code int, message string) {
		write(map[string]any{"id": id, "error": map[string]any{"code": code, "message": message}})
	}

	for {
		line, err := reader.ReadBytes('\n')
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			var frame struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			_ = json.Unmarshal([]byte(trimmed), &frame)
			if frame.Method == "" {
				// Reply to a server-initiated request.
				reply = trimmed
			} else {
				switch frame.Method {
				case "initialize":
					ua := os.Getenv(fakeUserAgent)
					respond(frame.ID, map[string]any{
						"userAgent":      ua,
						"platformFamily": "unix",
						"platformOs":     "linux",
					})
					if !sessionRequestSent {
						sessionRequestSent = true
						write(map[string]any{
							"id":     900,
							"method": "item/tool/call",
							"params": map[string]any{"tool": "sofa_complete_work"},
						})
					}
				case "thread/start", "thread/resume":
					respond(frame.ID, map[string]any{
						"thread":        map[string]any{"id": "th-fake"},
						"model":         "gpt-fake",
						"modelProvider": "openai",
						"cwd":           "/workspace",
					})
				case "turn/start":
					respond(frame.ID, map[string]any{"turn": map[string]any{"id": "turn-1", "status": "inProgress"}})
					write(map[string]any{
						"method": "item/agentMessage/delta",
						"params": map[string]any{"threadId": "th-fake", "turnId": "turn-1", "itemId": "item-1", "delta": "hello"},
					})
					write(map[string]any{
						"method": "turn/completed",
						"params": map[string]any{"threadId": "th-fake", "turn": map[string]any{"id": "turn-1", "status": "completed"}},
					})
				case "test/echo":
					// Block until the client's reply to the server request lands.
					for reply == "" {
						next, readErr := reader.ReadBytes('\n')
						if readErr != nil {
							return
						}
						reply = strings.TrimSpace(string(next))
					}
					respond(frame.ID, map[string]any{"reply": json.RawMessage(reply)})
				case "test/stderr":
					fmt.Fprintln(os.Stderr, "warning: fake stderr")
					respond(frame.ID, map[string]any{"ok": true})
				case "test/crash":
					fmt.Fprintln(os.Stderr, "fatal: missing bubblewrap")
					return
				case "test/bigstderr":
					// Close stdout first so the parent observes EOF while the
					// stderr stream has not been produced yet; it must still
					// wait for the drain before composing the exit error.
					_ = out.Flush()
					_ = os.Stdout.Close()
					for i := 0; i < 512; i++ {
						fmt.Fprintln(os.Stderr, "warning: noisy app server log line")
					}
					fmt.Fprintln(os.Stderr, "fatal: missing bubblewrap")
					return
				case "test/malformed":
					_, _ = out.WriteString("not json\n")
					_ = out.Flush()
				default:
					respondErr(frame.ID, -32601, "method not found: "+frame.Method)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

type startedClient struct {
	client  *Client
	notes   chan Notification
	mu      sync.Mutex
	handled []string
}

func startFakeClient(t *testing.T) *startedClient {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("executable: %v", err)
	}
	sc := &startedClient{notes: make(chan Notification, 16)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client, err := Start(ctx, Options{
		Command: executable,
		Args:    []string{"-test.run=TestMain"},
		Env:     append(os.Environ(), fakeServerEnv+"=1", fakeUserAgent+"="+"fake/1.0"),
		OnNotification: func(method string, params json.RawMessage) {
			select {
			case sc.notes <- Notification{Method: method, Params: params}:
			default:
			}
		},
		OnRequest: func(method string, _ json.RawMessage) (any, *RPCError) {
			sc.mu.Lock()
			sc.handled = append(sc.handled, method)
			sc.mu.Unlock()
			return map[string]any{"handled": method}, nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	sc.client = client
	t.Cleanup(func() { _ = client.Close() })
	return sc
}

func TestStartRequiresACommand(t *testing.T) {
	t.Parallel()
	if _, err := Start(context.Background(), Options{}); err == nil {
		t.Fatal("expected an error for an empty command")
	}
}

func TestCallRoundTripsAndPassesTheEnvironment(t *testing.T) {
	t.Parallel()
	sc := startFakeClient(t)
	var init struct {
		UserAgent      string `json:"userAgent"`
		PlatformFamily string `json:"platformFamily"`
	}
	if err := sc.client.Call(context.Background(), "initialize", map[string]any{"clientInfo": map[string]any{"name": "t"}}, &init); err != nil {
		t.Fatalf("Call(initialize): %v", err)
	}
	if init.UserAgent != "fake/1.0" {
		t.Fatalf("userAgent = %q, want the injected fake/1.0", init.UserAgent)
	}
	if init.PlatformFamily != "unix" {
		t.Fatalf("platformFamily = %q", init.PlatformFamily)
	}
}

func TestCallSurfacesRPCErrors(t *testing.T) {
	t.Parallel()
	sc := startFakeClient(t)
	err := sc.client.Call(context.Background(), "thread/nope", map[string]any{}, nil)
	if err == nil {
		t.Fatal("expected an RPC error")
	}
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		t.Fatalf("err = %T %v, want *RPCError", err, err)
	}
	if rpcErr.Code != -32601 {
		t.Fatalf("code = %d, want -32601", rpcErr.Code)
	}
}

func TestNotificationsAreDeliveredInOrder(t *testing.T) {
	t.Parallel()
	sc := startFakeClient(t)
	if err := sc.client.Call(context.Background(), "thread/start", map[string]any{}, nil); err != nil {
		t.Fatalf("Call(thread/start): %v", err)
	}
	if err := sc.client.Call(context.Background(), "turn/start", map[string]any{}, nil); err != nil {
		t.Fatalf("Call(turn/start): %v", err)
	}
	first := nextNotification(t, sc.notes)
	if first.Method != "item/agentMessage/delta" {
		t.Fatalf("first method = %q", first.Method)
	}
	if !strings.Contains(string(first.Params), `"hello"`) {
		t.Fatalf("first params = %s", first.Params)
	}
	second := nextNotification(t, sc.notes)
	if second.Method != "turn/completed" {
		t.Fatalf("second method = %q", second.Method)
	}
}

func TestServerRequestsAreAnsweredByTheHandler(t *testing.T) {
	t.Parallel()
	sc := startFakeClient(t)
	if err := sc.client.Call(context.Background(), "initialize", map[string]any{}, nil); err != nil {
		t.Fatalf("Call(initialize): %v", err)
	}
	var echoed struct {
		Reply struct {
			ID     int64 `json:"id"`
			Result struct {
				Handled string `json:"handled"`
			} `json:"result"`
		} `json:"reply"`
	}
	if err := sc.client.Call(context.Background(), "test/echo", map[string]any{}, &echoed); err != nil {
		t.Fatalf("Call(test/echo): %v", err)
	}
	if echoed.Reply.ID != 900 {
		t.Fatalf("reply id = %d, want 900", echoed.Reply.ID)
	}
	if echoed.Reply.Result.Handled != "item/tool/call" {
		t.Fatalf("handled = %q", echoed.Reply.Result.Handled)
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if len(sc.handled) != 1 || sc.handled[0] != "item/tool/call" {
		t.Fatalf("handled requests = %+v", sc.handled)
	}
}

func TestStderrIsCapturedForDiagnostics(t *testing.T) {
	t.Parallel()
	sc := startFakeClient(t)
	if err := sc.client.Call(context.Background(), "test/stderr", map[string]any{}, nil); err != nil {
		t.Fatalf("Call(test/stderr): %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(sc.client.Stderr(), "warning: fake stderr") {
		if time.Now().After(deadline) {
			t.Fatalf("stderr = %q", sc.client.Stderr())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMalformedOutputClosesTheClient(t *testing.T) {
	t.Parallel()
	sc := startFakeClient(t)
	if err := sc.client.Call(context.Background(), "test/malformed", map[string]any{}, nil); err == nil {
		t.Fatal("expected non-JSON output to fail the in-flight call")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := sc.client.Call(context.Background(), "initialize", map[string]any{}, nil)
		if err != nil {
			if !strings.Contains(err.Error(), "protocol violation") {
				t.Fatalf("err = %v, want the recorded protocol violation", err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("client accepted traffic after malformed output")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCallAfterCloseReturnsErrClosed(t *testing.T) {
	t.Parallel()
	sc := startFakeClient(t)
	if err := sc.client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := sc.client.Call(context.Background(), "initialize", map[string]any{}, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("err = %v, want ErrClosed", err)
	}
	if err := sc.client.Notify("initialized", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Notify err = %v, want ErrClosed", err)
	}
	if err := sc.client.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestCallRespectsContextCancellation(t *testing.T) {
	t.Parallel()
	sc := startFakeClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	// "test/echo" never answers until a server request reply arrives, and the
	// reply only comes after initialize, so this call must time out.
	if err := sc.client.Call(ctx, "test/echo", map[string]any{}, nil); err == nil {
		t.Fatal("expected the cancelled call to fail")
	}
}

// TestCallDrainsStderrTailBeforeReportingChildExit pins the ordering that makes
// crash reports diagnosable. A child with a long stderr stream exits while its
// output is still being copied, so the exit error must wait for the drain
// instead of reporting an empty tail.
func TestCallDrainsStderrTailBeforeReportingChildExit(t *testing.T) {
	t.Parallel()
	client := startFakeClient(t).client

	_ = client.Call(context.Background(), "test/bigstderr", nil, nil)
	deadline := time.Now().Add(10 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		lastErr = client.Call(context.Background(), "thread/start", map[string]any{}, nil)
		if lastErr != nil && strings.Contains(lastErr.Error(), "missing bubblewrap") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("exit error never carried the drained stderr tail, last error = %v", lastErr)
}

func nextNotification(t *testing.T, ch <-chan Notification) Notification {
	t.Helper()
	select {
	case note := <-ch:
		return note
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a notification")
		return Notification{}
	}
}

// TestCallSurfacesChildStderrWhenTheServerDies keeps app-server failures
// diagnosable: a child that exits without a reply must report its stderr tail
// instead of a bare "connection closed".
func TestCallSurfacesChildStderrWhenTheServerDies(t *testing.T) {
	t.Parallel()
	client := startFakeClient(t).client

	if err := client.Call(context.Background(), "test/crash", nil, nil); err == nil {
		// The child may exit before the reply; either way it must not hang.
		t.Log("crash call returned no error")
	}
	deadline := time.Now().Add(5 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		lastErr = client.Call(context.Background(), "thread/start", map[string]any{}, nil)
		if lastErr != nil && strings.Contains(lastErr.Error(), "missing bubblewrap") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("error never carried the child stderr tail, last error = %v", lastErr)
}

func TestCallLockedAdmissionRunsUnderWriterLock(t *testing.T) {
	t.Parallel()
	sc := startFakeClient(t)
	sc.client.write.Lock()

	var fence sync.Mutex
	gateCalled := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- sc.client.CallLocked(context.Background(), "thread/start", map[string]any{}, nil, &fence, func() bool {
			gateCalled <- struct{}{}
			return false
		})
	}()

	ranEarly := false
	select {
	case <-gateCalled:
		ranEarly = true
	case <-time.After(150 * time.Millisecond):
	}
	sc.client.write.Unlock()
	if ranEarly {
		t.Fatal("CallLocked admission gate ran before the writer lock was available")
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrCallSuppressed) {
			t.Fatalf("CallLocked err = %v, want ErrCallSuppressed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CallLocked did not return after writer lock release")
	}
}

func TestCallLockedWritesWhenAllowed(t *testing.T) {
	t.Parallel()
	sc := startFakeClient(t)
	var fence sync.Mutex
	err := sc.client.CallLocked(context.Background(), "thread/start", map[string]any{}, nil, &fence, func() bool {
		return true
	})
	if err != nil {
		t.Fatalf("CallLocked(thread/start): %v", err)
	}
}

func TestTailBufferSkipsPartialLeadingRuneAfterWrap(t *testing.T) {
	t.Parallel()
	const limit = maxStderrBytes
	payload := strings.Repeat("a", 10) + "😀" + strings.Repeat("b", limit-3)
	buf := &tailBuffer{limit: limit}
	if n, err := buf.Write([]byte(payload)); err != nil || n != len(payload) {
		t.Fatalf("Write() = (%d, %v), want (%d, nil)", n, err, len(payload))
	}
	got := buf.String()
	if !utf8.ValidString(got) {
		t.Fatalf("tailBuffer.String() produced invalid UTF-8: %q", got)
	}
	if strings.ContainsRune(got, utf8.RuneError) {
		t.Fatalf("tailBuffer.String() replaced a partial leading rune: %q", got[:16])
	}
	want := strings.Repeat("b", limit-3)
	if got != want {
		t.Fatalf("tailBuffer.String() length = %d, want %d trailing bytes", len(got), len(want))
	}
}

func TestTailBufferPreservesRuneSplitAcrossWrites(t *testing.T) {
	t.Parallel()
	buf := &tailBuffer{limit: 64}
	if _, err := buf.Write([]byte("\xe2\x82")); err != nil {
		t.Fatalf("first Write(): %v", err)
	}
	if _, err := buf.Write([]byte("\xac tail")); err != nil {
		t.Fatalf("second Write(): %v", err)
	}
	got := buf.String()
	if got != "€ tail" {
		t.Fatalf("tailBuffer.String() = %q, want %q", got, "€ tail")
	}
	if !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
		t.Fatalf("tailBuffer corrupted rune split across writes: %q", got)
	}
}

func TestTailBufferSanitizesInvalidUTF8WithoutWrap(t *testing.T) {
	t.Parallel()
	buf := &tailBuffer{limit: 64}
	if _, err := buf.Write([]byte("\x80bad\xff")); err != nil {
		t.Fatalf("Write(): %v", err)
	}
	got := buf.String()
	if !utf8.ValidString(got) {
		t.Fatalf("tailBuffer.String() produced invalid UTF-8: %q", got)
	}
	if got != "\uFFFDbad\uFFFD" {
		t.Fatalf("tailBuffer.String() = %q, want %q", got, "\uFFFDbad\uFFFD")
	}
}
