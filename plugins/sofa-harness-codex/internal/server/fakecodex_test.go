package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/metadata"

	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

// fakeExecEnv marks the re-executed test binary as the fake codex app server.
const fakeExecEnv = "SOFA_FAKE_APPSERVER"

// fakeTurnEnv selects the scripted turn behaviour.
const fakeTurnEnv = "SOFA_FAKE_TURN"

// fakeArgvEnv, when set, dumps the child argv to that path so tests can pin the
// -c override payload a session hands to codex.
const fakeArgvEnv = "SOFA_FAKE_ARGV"

// fakeTurnInputEnv, when set, append-dumps every turn/start payload so tests can
// pin the input items a session sends, including injected system instructions.
const fakeTurnInputEnv = "SOFA_FAKE_TURN_INPUT"

// fakeThreadParamsEnv, when set, append-dumps thread/start, thread/resume, and
// thread/fork payloads so tests can pin codex's hook trust configuration.
const fakeThreadParamsEnv = "SOFA_FAKE_THREAD_PARAMS"

// fakeEnvDumpEnv, when set, dumps the child process environment to that path so
// tests can pin the variables a session forwards to codex.
const fakeEnvDumpEnv = "SOFA_FAKE_ENV_DUMP"

// fakeForkEnv, when set, makes thread/fork fail with the given message so the
// harness SESSION_NOT_FOUND mapping can be exercised.
const fakeForkEnv = "SOFA_FAKE_FORK_ERROR"

// fakeTerminalStatusEnv selects a terminal commandExecution status.
const fakeTerminalStatusEnv = "SOFA_FAKE_TERMINAL_STATUS"

// TestMain lets the test binary double as a stand-in codex app server so the
// harness can be exercised end to end without the real codex binary.
func TestMain(m *testing.M) {
	if os.Getenv(fakeExecEnv) == "1" {
		runFakeAppServer()
		return
	}
	os.Exit(m.Run())
}

// runFakeAppServer implements the subset of the app-server protocol used by
// the harness.
func runFakeAppServer() {
	if path := os.Getenv(fakeArgvEnv); path != "" {
		_ = os.WriteFile(path, []byte(strings.Join(os.Args, "\n")), 0o600)
	}
	if path := os.Getenv(fakeEnvDumpEnv); path != "" {
		_ = os.WriteFile(path, []byte(strings.Join(os.Environ(), "\n")), 0o600)
	}
	in := bufio.NewReader(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	defer func() { _ = out.Flush() }()
	writeFrame := func(v any) {
		payload, err := json.Marshal(v)
		if err != nil {
			return
		}
		_, _ = out.Write(append(payload, '\n'))
		_ = out.Flush()
	}
	notify := func(method string, params any) {
		writeFrame(map[string]any{"method": method, "params": params})
	}
	recordThreadParams := func(method string, params json.RawMessage) {
		path := os.Getenv(fakeThreadParamsEnv)
		if path == "" {
			return
		}
		fh, openErr := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if openErr != nil {
			return
		}
		_ = json.NewEncoder(fh).Encode(map[string]any{
			"method": method,
			"params": json.RawMessage(params),
		})
		_ = fh.Close()
	}
	for {
		line, err := in.ReadBytes('\n')
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			var frame struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal([]byte(trimmed), &frame) == nil {
				switch frame.Method {
				case "initialize":
					writeFrame(map[string]any{"id": frame.ID, "result": map[string]any{"userAgent": "fake-codex/0"}})
				case "thread/start":
					recordThreadParams(frame.Method, frame.Params)
					writeFrame(map[string]any{"id": frame.ID, "result": map[string]any{
						"thread":         map[string]any{"id": "thread-fake"},
						"model":          "fake-model",
						"modelProvider":  "sofa",
						"cwd":            "/tmp",
						"approvalPolicy": "never",
					}})
				case "thread/resume":
					recordThreadParams(frame.Method, frame.Params)
					var params struct {
						ThreadID string `json:"threadId"`
					}
					_ = json.Unmarshal(frame.Params, &params)
					if params.ThreadID == "thread-gone" {
						writeFrame(map[string]any{"id": frame.ID, "error": map[string]any{
							"code": -32600, "message": "thread not found: " + params.ThreadID}})
						continue
					}
					writeFrame(map[string]any{"id": frame.ID, "result": map[string]any{
						"thread": map[string]any{"id": params.ThreadID},
					}})
				case "thread/fork":
					recordThreadParams(frame.Method, frame.Params)
					var params struct {
						ThreadID string `json:"threadId"`
					}
					_ = json.Unmarshal(frame.Params, &params)
					if failure := os.Getenv(fakeForkEnv); failure != "" {
						writeFrame(map[string]any{"id": frame.ID, "error": map[string]any{
							"code": -32600, "message": failure}})
						continue
					}
					writeFrame(map[string]any{"id": frame.ID, "result": map[string]any{
						"thread":        map[string]any{"id": "thread-fork-" + params.ThreadID},
						"model":         "fake-model",
						"modelProvider": "sofa",
						"cwd":           "/tmp",
					}})
				case "turn/start":
					if path := os.Getenv(fakeTurnInputEnv); path != "" {
						fh, openErr := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
						if openErr == nil {
							_, _ = fh.Write(append(frame.Params, '\n'))
							_ = fh.Close()
						}
					}
					writeFrame(map[string]any{"id": frame.ID, "result": map[string]any{
						"turn": map[string]any{"id": "turn-fake", "status": "inProgress"},
					}})
					go scriptTurn(notify)
				case "turn/interrupt":
					writeFrame(map[string]any{"id": frame.ID, "result": map[string]any{}})
				default:
					writeFrame(map[string]any{"id": frame.ID, "error": map[string]any{
						"code": -32601, "message": "unsupported: " + frame.Method}})
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// scriptTurn emits the notifications selected by SOFA_FAKE_TURN.
func scriptTurn(notify func(string, any)) {
	mode := os.Getenv(fakeTurnEnv)
	switch mode {
	case "error":
		notify("turn/completed", map[string]any{
			"threadId": "thread-fake",
			"turn": map[string]any{
				"id": "turn-fake", "status": "failed",
				"error": map[string]any{"message": "401 Unauthorized: invalid api key"},
			},
		})
		return
	case "slow":
		time.Sleep(1500 * time.Millisecond)
		notify("turn/completed", map[string]any{
			"threadId": "thread-fake",
			"turn":     map[string]any{"id": "turn-fake", "status": "completed"},
		})
		return
	case "failed-shell":
		status := strings.TrimSpace(os.Getenv(fakeTerminalStatusEnv))
		if status == "" {
			status = "failed"
		}
		notify("item/started", map[string]any{
			"threadId": "thread-fake", "turnId": "turn-fake",
			"item": map[string]any{"id": "item-failed", "type": "commandExecution",
				"command": json.RawMessage(`["false"]`), "status": "inProgress"},
		})
		notify("item/completed", map[string]any{
			"threadId": "thread-fake", "turnId": "turn-fake",
			"item": map[string]any{"id": "item-failed", "type": "commandExecution",
				"command": json.RawMessage(`["false"]`), "status": status,
				"output": json.RawMessage(`{"exitCode":1}`)},
		})
		notify("turn/completed", map[string]any{
			"threadId": "thread-fake",
			"turn":     map[string]any{"id": "turn-fake", "status": "completed"},
		})
		return
	}
	notify("item/started", map[string]any{
		"threadId": "thread-fake", "turnId": "turn-fake",
		"item": map[string]any{"id": "item-1", "type": "commandExecution",
			"command": json.RawMessage(`["ls","-la"]`), "status": "inProgress"},
	})
	notify("item/agentMessage/delta", map[string]any{
		"threadId": "thread-fake", "turnId": "turn-fake", "itemId": "msg-1", "delta": "Hello",
	})
	notify("item/agentMessage/delta", map[string]any{
		"threadId": "thread-fake", "turnId": "turn-fake", "itemId": "msg-1", "delta": " world",
	})
	notify("thread/tokenUsage/updated", map[string]any{
		"threadId": "thread-fake", "turnId": "turn-fake",
		"tokenUsage": map[string]any{"last_token_usage": map[string]any{
			"inputTokens": 11, "outputTokens": 2, "totalTokens": 13}},
	})
	notify("item/completed", map[string]any{
		"threadId": "thread-fake", "turnId": "turn-fake",
		"item": map[string]any{"id": "msg-1", "type": "agentMessage", "text": "Hello world"},
	})
	notify("item/completed", map[string]any{
		"threadId": "thread-fake", "turnId": "turn-fake",
		"item": map[string]any{"id": "item-1", "type": "commandExecution",
			"command": json.RawMessage(`["ls","-la"]`), "status": "completed",
			"output": json.RawMessage(`{"exitCode":0}`)},
	})
	notify("turn/completed", map[string]any{
		"threadId": "thread-fake",
		"turn":     map[string]any{"id": "turn-fake", "status": "completed"},
	})
}

// fakeStream implements the bidirectional RunTurn stream for tests.
type fakeStream struct {
	ctx context.Context

	in   chan *harnessv1.HostTurnFrame
	sent chan *harnessv1.PluginTurnFrame
}

func newFakeStream(ctx context.Context) *fakeStream {
	return &fakeStream{
		ctx:  ctx,
		in:   make(chan *harnessv1.HostTurnFrame, 16),
		sent: make(chan *harnessv1.PluginTurnFrame, 256),
	}
}

func (f *fakeStream) Send(frame *harnessv1.PluginTurnFrame) error {
	f.sent <- frame
	return nil
}

func (f *fakeStream) Recv() (*harnessv1.HostTurnFrame, error) {
	frame, ok := <-f.in
	if !ok {
		return nil, io.EOF
	}
	return frame, nil
}

func (f *fakeStream) SetHeader(metadata.MD) error  { return nil }
func (f *fakeStream) SendHeader(metadata.MD) error { return nil }
func (f *fakeStream) SetTrailer(metadata.MD)       {}
func (f *fakeStream) Context() context.Context     { return f.ctx }
func (f *fakeStream) SendMsg(any) error            { return nil }
func (f *fakeStream) RecvMsg(any) error            { return nil }

// collect reads plugin frames until the turn result arrives.
func (f *fakeStream) collect(t *testing.T) ([]*harnessv1.PluginTurnFrame, *harnessv1.TurnResult) {
	t.Helper()
	var frames []*harnessv1.PluginTurnFrame
	deadline := time.After(30 * time.Second)
	for {
		select {
		case frame := <-f.sent:
			if result := frame.GetTurnResult(); result != nil {
				return frames, result
			}
			frames = append(frames, frame)
		case <-deadline:
			t.Fatalf("timed out waiting for TurnResult; frames so far: %d", len(frames))
		}
	}
}

// waitFrame reads plugin frames until match reports true.
func (f *fakeStream) waitFrame(t *testing.T, match func(*harnessv1.PluginTurnFrame) bool) *harnessv1.PluginTurnFrame {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		select {
		case frame := <-f.sent:
			if match(frame) {
				return frame
			}
		case <-deadline:
			t.Fatal("timed out waiting for a matching plugin frame")
		}
	}
}
