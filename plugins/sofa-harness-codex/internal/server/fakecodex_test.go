package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/metadata"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

// fakeExecEnv marks the re-executed test binary as the fake codex app server.
const fakeExecEnv = "SOFA_FAKE_APPSERVER"

// fakeTurnEnv selects the scripted turn behaviour.
const fakeTurnEnv = "SOFA_FAKE_TURN"

// fakeIssue82Env selects an opt-in Issue #82 scripted session mode:
//   - "recover-once": the initial session interrupts an in-flight turn, fails its
//     next turn with the Responses API orphaned-tool-call error, and a fresh
//     session succeeds.
//   - "persistent-orphan": the initial session interrupts an in-flight turn and
//     every subsequent fresh session also fails with the orphaned-tool-call error.
const fakeIssue82Env = "SOFA_FAKE_ISSUE82"

// fakeIssue82StateEnv points the fake app server at a file used to distinguish
// the initial session process from fresh recovery session processes.
const fakeIssue82StateEnv = "SOFA_FAKE_ISSUE82_STATE"

// fakeEventLogEnv, when set, appends ordered lifecycle markers so tests can pin
// interrupted-turn settlement ordering across separate app-server processes.
const fakeEventLogEnv = "SOFA_FAKE_EVENT_LOG"

// fakeArgvEnv, when set, dumps the child argv to that path so tests can pin the
// -c override payload a session hands to codex.
const fakeArgvEnv = "SOFA_FAKE_ARGV"

// fakeTurnInputEnv, when set, append-dumps every turn/start payload so tests can
// pin the input items a session sends, including injected system instructions.
const fakeTurnInputEnv = "SOFA_FAKE_TURN_INPUT"

// fakeThreadParamsEnv, when set, append-dumps thread/start, thread/resume, and
// thread/fork payloads so tests can pin codex's hook trust configuration.
const fakeThreadParamsEnv = "SOFA_FAKE_THREAD_PARAMS"

// fakeInitParamsEnv, when set, dumps the initialize request payload so tests
// can assert client capabilities such as optOutNotificationMethods.
const fakeInitParamsEnv = "SOFA_FAKE_INIT_PARAMS"

// fakeCompactionGateEnv, when set, blocks the scripted contextCompaction turn
// after item/started until the gate file exists so tests can inspect the
// in-flight compaction fence deterministically.
const fakeCompactionGateEnv = "SOFA_FAKE_COMPACTION_GATE"

// fakeEnvDumpEnv, when set, dumps the child process environment to that path so
// tests can pin the variables a session forwards to codex.
const fakeEnvDumpEnv = "SOFA_FAKE_ENV_DUMP"

// fakeForkEnv, when set, makes thread/fork fail with the given message so the
// harness SESSION_NOT_FOUND mapping can be exercised.
const fakeForkEnv = "SOFA_FAKE_FORK_ERROR"

// fakeTerminalStatusEnv selects a terminal commandExecution status.
const fakeTerminalStatusEnv = "SOFA_FAKE_TERMINAL_STATUS"

// fakeStartHoldPromptEnv makes turn/start accept but withhold the reply for any
// prompt containing this substring, mirroring an ambiguous pre-ack cancel.
const fakeStartHoldPromptEnv = "SOFA_FAKE_START_HOLD_PROMPT"

// fakeHoldInitFileEnv, when the named file exists, makes initialize withhold
// its reply so tests can race CloseSession against a replacement startup.
const fakeHoldInitFileEnv = "SOFA_FAKE_HOLD_INIT_FILE"

// fakeReleaseInitFileEnv optionally gates the withheld initialize reply.
const fakeReleaseInitFileEnv = "SOFA_FAKE_RELEASE_INIT_FILE"

// fakeStrictInterruptEnv makes turn/interrupt enforce Codex's required turnId.
const fakeStrictInterruptEnv = "SOFA_FAKE_STRICT_INTERRUPT"

// fakeFirstTurnIDEnv pins the first turn's returned Codex turn id.
const fakeFirstTurnIDEnv = "SOFA_FAKE_FIRST_TURN_ID"

// fakeBarrierGateEnv gates the second turn of the barrier-race script.
const fakeBarrierGateEnv = "SOFA_FAKE_BARRIER_GATE"

// fakeLateInterruptNotesEnv enables stale post-completion notifications from
// an interrupted turn so tests can prove successor turns filter them.
const fakeLateInterruptNotesEnv = "SOFA_FAKE_LATE_INTERRUPT_NOTES"

// fakeReleaseStartFileEnv, when set, releases a withheld turn/start reply once
// the named file exists, letting tests deterministically drive pre-ack turns.
const fakeReleaseStartFileEnv = "SOFA_FAKE_RELEASE_START_FILE"

// fakeRound2ControlDirEnv is a directory whose marker files gate the Round-2
// adversarial scripts (hold-completion, late-abort-error, stale notifications).
const fakeRound2ControlDirEnv = "SOFA_FAKE_ROUND2_CONTROL_DIR"

// fakeHangInterruptEnv makes turn/interrupt withhold its JSON-RPC reply to
// simulate a wedged codex app-server subprocess.
const fakeHangInterruptEnv = "SOFA_FAKE_HANG_INTERRUPT"

// fakeHangResumeEnv makes thread/resume withhold its JSON-RPC reply to
// simulate a wedged codex app-server subprocess during ResumeSession.
const fakeHangResumeEnv = "SOFA_FAKE_HANG_RESUME"

// fakeRetryWarningGateEnv, when set, gates the scripted error-notification
// turned turn after the error notification until the named file exists so
// tests can observe the warning before turn/completed is delivered.
const fakeRetryWarningGateEnv = "SOFA_FAKE_RETRY_WARNING_GATE"

// fakeRetryErrorMessageEnv overrides the scripted error notification message.
const fakeRetryErrorMessageEnv = "SOFA_FAKE_RETRY_ERROR_MESSAGE"

// fakeBoundaryToolSecretEnv supplies the opaque credential embedded at the
// truncation boundaries of the scripted mcpToolCall turn.
const fakeBoundaryToolSecretEnv = "SOFA_FAKE_BOUNDARY_TOOL_SECRET"

// issue82OrphanMessage is the exact provider error payload from GitHub Issue #82.
const issue82OrphanMessage = `{"error":{"message":"No tool output found for tool call call_00_sMYpX45p2RgeiLpuxv4t1049.","type":"invalid_request_error","code":"invalid_request_error"}}`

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
	state := newFakeAppState()
	defer state.close()
	var writeMu sync.Mutex
	writeFrame := func(v any) {
		payload, err := json.Marshal(v)
		if err != nil {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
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
					if path := os.Getenv(fakeInitParamsEnv); path != "" {
						_ = os.WriteFile(path, frame.Params, 0o600)
					}
					id := append(json.RawMessage(nil), frame.ID...)
					result := map[string]any{"id": id, "result": map[string]any{"userAgent": "fake-codex/0"}}
					holdPath := strings.TrimSpace(os.Getenv(fakeHoldInitFileEnv))
					if holdPath != "" {
						if _, statErr := os.Stat(holdPath); statErr == nil {
							state.logEvent("initialize-held")
							releasePath := strings.TrimSpace(os.Getenv(fakeReleaseInitFileEnv))
							go func() {
								if releasePath != "" {
									waitForFakeGate(releasePath)
								} else {
									//nolint:tmgocheck // fake codex subprocess intentionally holds initialize when no release gate is configured
									time.Sleep(10 * time.Second)
								}
								state.logEvent("initialize-released")
								writeFrame(result)
							}()
							continue
						}
					}
					writeFrame(result)
				case "thread/start":
					recordThreadParams(frame.Method, frame.Params)
					threadID := state.allocateThreadID()
					writeFrame(map[string]any{"id": frame.ID, "result": map[string]any{
						"thread":         map[string]any{"id": threadID},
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
					if strings.TrimSpace(os.Getenv(fakeHangResumeEnv)) == "1" {
						state.logEvent("thread/resume-hung:" + params.ThreadID)
						continue
					}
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
					var params struct {
						ThreadID string `json:"threadId"`
						Input    []struct {
							Text string `json:"text"`
						} `json:"input"`
					}
					_ = json.Unmarshal(frame.Params, &params)
					prompt := ""
					for _, item := range params.Input {
						prompt += item.Text
					}
					holdPrompt := strings.TrimSpace(os.Getenv(fakeStartHoldPromptEnv))
					if holdPrompt != "" {
						if activeID := state.activeTurnID(params.ThreadID); activeID != "" {
							state.logEvent("turn/start-rejected:" + params.ThreadID + ":" + activeID)
							writeFrame(map[string]any{"id": frame.ID, "error": map[string]any{
								"code": -32602, "message": "previous turn is still running"}})
							continue
						}
						if strings.Contains(prompt, holdPrompt) {
							turn := state.beginTurn(params.ThreadID)
							turn.prompt = prompt
							state.logEvent("turn/start-held:" + turn.threadID + ":" + turn.turnID)
							if releasePath := strings.TrimSpace(os.Getenv(fakeReleaseStartFileEnv)); releasePath != "" {
								ack := map[string]any{
									"id": append(json.RawMessage(nil), frame.ID...),
									"result": map[string]any{
										"turn": map[string]any{"id": turn.turnID, "status": "inProgress"},
									},
								}
								go func() {
									waitForFakeGate(releasePath)
									writeFrame(ack)
									state.logEvent("turn/start:" + turn.threadID + ":" + turn.turnID)
									go scriptTurn(notify, state, turn)
								}()
							}
							continue
						}
					}
					turn := state.beginTurn(params.ThreadID)
					turn.prompt = prompt
					turn.wedged = state.turnMode == "interrupt-wedge" && strings.Contains(prompt, "wedge")
					writeFrame(map[string]any{"id": frame.ID, "result": map[string]any{
						"turn": map[string]any{"id": turn.turnID, "status": "inProgress"},
					}})
					state.logEvent("turn/start:" + turn.threadID + ":" + turn.turnID)
					go scriptTurn(notify, state, turn)
				case "turn/interrupt":
					var params struct {
						ThreadID string `json:"threadId"`
						TurnID   string `json:"turnId"`
					}
					_ = json.Unmarshal(frame.Params, &params)
					if strings.TrimSpace(os.Getenv(fakeHangInterruptEnv)) == "1" {
						state.logEvent("turn/interrupt-hung:" + params.ThreadID + ":" + strings.TrimSpace(params.TurnID))
						continue
					}
					strict := strings.TrimSpace(os.Getenv(fakeStrictInterruptEnv)) != ""
					turnID := strings.TrimSpace(params.TurnID)
					if strict {
						activeID := state.activeTurnID(params.ThreadID)
						if turnID == "" || activeID == "" || activeID != turnID {
							state.logEvent("turn/interrupt-invalid:" + params.ThreadID + ":" + turnID)
							writeFrame(map[string]any{"id": frame.ID, "error": map[string]any{
								"code": -32602, "message": "invalid turnId"}})
							continue
						}
					}
					if state.turnMode == "late-abort-error" && turnID != "" && turnID == state.firstTurnID {
						state.logEvent("turn/interrupt-observed:" + params.ThreadID + ":" + turnID)
						ctrl := strings.TrimSpace(os.Getenv(fakeRound2ControlDirEnv))
						id := append(json.RawMessage(nil), frame.ID...)
						go func() {
							waitForFakeGate(filepath.Join(ctrl, "release-interrupt"))
							writeFrame(map[string]any{"id": id, "error": map[string]any{
								"code": -32603, "message": "turn already finished"}})
							state.logEvent("turn/interrupt-error:" + params.ThreadID + ":" + turnID)
						}()
						continue
					}
					if state.interruptThread(params.ThreadID) {
						state.logEvent("turn/interrupt-failed:" + params.ThreadID)
						writeFrame(map[string]any{"id": frame.ID, "error": map[string]any{
							"code": -32603, "message": "turn interrupt failed"}})
						continue
					}
					if strict {
						state.logEvent("turn/interrupt:" + params.ThreadID + ":" + turnID)
					} else {
						state.logEvent("turn/interrupt:" + params.ThreadID)
					}
					writeFrame(map[string]any{"id": frame.ID, "result": map[string]any{}})
				case "turn/steer":
					var params struct {
						ThreadID string `json:"threadId"`
					}
					_ = json.Unmarshal(frame.Params, &params)
					state.logEvent("turn/steer:" + params.ThreadID)
					writeFrame(map[string]any{"id": frame.ID, "result": map[string]any{}})
				case "thread/loaded/list":
					writeFrame(map[string]any{"id": frame.ID, "result": map[string]any{"data": []any{}}})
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

// fakeAppState is shared by the fake app server request loop and its scripted
// turn goroutines.
type fakeAppState struct {
	issue82Mode string
	turnMode    string
	uniqueIDs   bool
	isInitial   bool
	firstTurnID string

	mu            sync.Mutex
	nextThread    int
	nextTurn      int
	turnsByThread map[string]int
	active        map[string]*fakeTurn

	logMu   sync.Mutex
	logFile *os.File
}

// fakeTurn identifies one scripted turn and carries its interrupt signal.
type fakeTurn struct {
	threadID  string
	turnID    string
	number    int
	prompt    string
	wedged    bool
	interrupt chan struct{}
	once      sync.Once
}

func (t *fakeTurn) signalInterrupt() {
	t.once.Do(func() { close(t.interrupt) })
}

func newFakeAppState() *fakeAppState {
	issue82 := strings.TrimSpace(os.Getenv(fakeIssue82Env))
	turnMode := strings.TrimSpace(os.Getenv(fakeTurnEnv))
	state := &fakeAppState{
		issue82Mode:   issue82,
		turnMode:      turnMode,
		uniqueIDs:     usesUniqueTurnIDs(issue82, turnMode),
		firstTurnID:   strings.TrimSpace(os.Getenv(fakeFirstTurnIDEnv)),
		turnsByThread: map[string]int{},
		active:        map[string]*fakeTurn{},
	}
	if statePath := strings.TrimSpace(os.Getenv(fakeIssue82StateEnv)); statePath != "" && issue82 != "" {
		file, err := os.OpenFile(statePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			state.isInitial = true
			_, _ = fmt.Fprintf(file, "%d\n", os.Getpid())
			_ = file.Close()
		}
	}
	if logPath := strings.TrimSpace(os.Getenv(fakeEventLogEnv)); logPath != "" {
		if file, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			state.logFile = file
		}
	}
	return state
}

func (s *fakeAppState) allocateThreadID() string {
	if !s.uniqueIDs {
		return "thread-fake"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextThread++
	return fmt.Sprintf("thread-issue82-%d-%d", os.Getpid(), s.nextThread)
}

func (s *fakeAppState) beginTurn(threadID string) *fakeTurn {
	if strings.TrimSpace(threadID) == "" {
		threadID = "thread-fake"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextTurn++
	s.turnsByThread[threadID]++
	turnID := "turn-fake"
	if s.uniqueIDs {
		turnID = fmt.Sprintf("turn-issue82-%d-%d", os.Getpid(), s.nextTurn)
	}
	if s.nextTurn == 1 && s.firstTurnID != "" {
		turnID = s.firstTurnID
	}
	turn := &fakeTurn{
		threadID:  threadID,
		turnID:    turnID,
		number:    s.turnsByThread[threadID],
		interrupt: make(chan struct{}),
	}
	s.active[threadID] = turn
	return turn
}

func usesUniqueTurnIDs(issue82, turnMode string) bool {
	if issue82 != "" {
		return true
	}
	switch turnMode {
	case "interrupted-tool", "interrupted-second", "stale-completion", "interrupt-wedge",
		"barrier-race", "hold-completion", "preack-abort", "late-abort-error", "round2-stale":
		return true
	default:
		return false
	}
}

func (s *fakeAppState) finishTurn(turn *fakeTurn) {
	s.mu.Lock()
	if s.active[turn.threadID] == turn {
		delete(s.active, turn.threadID)
	}
	s.mu.Unlock()
	s.logEvent("turn/finished:" + turn.turnID)
}

func (s *fakeAppState) activeTurnID(threadID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if turn := s.active[threadID]; turn != nil {
		return turn.turnID
	}
	return ""
}

// interruptThread signals the active turn and reports whether it is wedged and
// therefore refuses to cancel.
func (s *fakeAppState) interruptThread(threadID string) bool {
	s.mu.Lock()
	turn := s.active[threadID]
	if turn == nil {
		for _, candidate := range s.active {
			turn = candidate
			break
		}
	}
	wedged := turn != nil && turn.wedged
	s.mu.Unlock()
	if turn != nil && !wedged {
		turn.signalInterrupt()
	}
	return wedged
}

func (s *fakeAppState) logEvent(event string) {
	if s.logFile == nil {
		return
	}
	s.logMu.Lock()
	defer s.logMu.Unlock()
	_, _ = s.logFile.WriteString(event + "\n")
	_ = s.logFile.Sync()
}

func (s *fakeAppState) close() {
	if s.logFile != nil {
		_ = s.logFile.Close()
	}
}

// scriptTurn emits the notifications selected by SOFA_FAKE_TURN or SOFA_FAKE_ISSUE82.
func scriptTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	defer state.finishTurn(turn)
	if state.issue82Mode != "" {
		scriptIssue82Turn(notify, state, turn)
		return
	}
	switch state.turnMode {
	case "interrupt-wedge":
		if turn.wedged {
			scriptWedgedTurn(notify, state, turn)
			return
		}
		scriptNormalTurn(notify, state, turn)
		return
	case "interrupted-tool":
		if turn.number == 1 {
			scriptInterruptedToolTurn(notify, state, turn)
			return
		}
		scriptNormalTurn(notify, state, turn)
		return
	case "interrupted-second":
		if turn.number == 2 {
			scriptInterruptedToolTurn(notify, state, turn)
			return
		}
		scriptNormalTurn(notify, state, turn)
		return
	case "barrier-race":
		if turn.number == 1 {
			scriptInterruptedToolTurn(notify, state, turn)
			return
		}
		scriptBarrierTurn(notify, state, turn)
		return
	case "stale-completion":
		scriptStaleCompletionTurn(notify, state, turn)
		return
	case "max-output-tokens-once":
		if turn.number == 1 {
			scriptMaxOutputTokensTurn(notify, state, turn)
			return
		}
		scriptNormalTurn(notify, state, turn)
		return
	case "hold-completion":
		scriptHoldCompletionTurn(notify, state, turn)
		return
	case "preack-abort":
		if turn.number == 1 {
			scriptNormalTurn(notify, state, turn)
			return
		}
		scriptInterruptedToolTurn(notify, state, turn)
		return
	case "late-abort-error":
		scriptLateAbortTurn(notify, state, turn)
		return
	case "round2-stale":
		scriptRound2StaleTurn(notify, state, turn)
		return
	case "retry-warning":
		scriptRetryWarningTurn(notify, state, turn, false, true, false)
		return
	case "retry-warning-stale":
		scriptRetryWarningTurn(notify, state, turn, true, true, false)
		return
	case "retry-warning-nil-error":
		scriptRetryWarningTurn(notify, state, turn, false, true, true)
		return
	case "error-notice":
		scriptRetryWarningTurn(notify, state, turn, false, false, false)
		return
	default:
		scriptClassicTurn(notify, state, turn)
	}
}

func scriptRetryWarningTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn, staleTurn, willRetry, nilError bool) {
	message := strings.TrimSpace(os.Getenv(fakeRetryErrorMessageEnv))
	if message == "" {
		message = "Connection failed: error sending request"
	}
	turnID := turn.turnID
	if staleTurn {
		turnID = "stale-turn-id"
	}
	params := map[string]any{
		"threadId":  turn.threadID,
		"turnId":    turnID,
		"willRetry": willRetry,
	}
	if !nilError {
		params["error"] = map[string]any{"message": message}
	}
	notify("error", params)
	waitForFakeGate(os.Getenv(fakeRetryWarningGateEnv))
	scriptNormalTurn(notify, state, turn)
}

func scriptHoldCompletionTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	notify("item/agentMessage/delta", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID, "itemId": "msg-1", "delta": "ready-delta",
	})
	state.logEvent("turn/ready:" + turn.turnID)
	<-turn.interrupt
}

func scriptLateAbortTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	switch turn.number {
	case 1:
		scriptLateAbortOld(notify, state, turn)
	case 2:
		scriptLateAbortSecond(notify, state, turn)
	default:
		scriptNormalTurn(notify, state, turn)
	}
}

func scriptLateAbortOld(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	notify("item/agentMessage/delta", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID, "itemId": "msg-1", "delta": "old-ready",
	})
	state.logEvent("turn/ready:" + turn.turnID)
	ctrl := strings.TrimSpace(os.Getenv(fakeRound2ControlDirEnv))
	waitForFakeGate(filepath.Join(ctrl, "complete-old"))
	notify("item/agentMessage/delta", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID, "itemId": "msg-1", "delta": "old-text",
	})
	notify("item/completed", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"item": map[string]any{"id": "msg-1", "type": "agentMessage", "text": "old-text"},
	})
	notify("turn/completed", map[string]any{
		"threadId": turn.threadID,
		"turn":     map[string]any{"id": turn.turnID, "status": "completed"},
	})
}

func scriptLateAbortSecond(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	notify("item/agentMessage/delta", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID, "itemId": "msg-1", "delta": "b-ready",
	})
	state.logEvent("turn/ready:" + turn.turnID)
	select {
	case <-turn.interrupt:
	case <-time.After(10 * time.Second):
	}
	notify("turn/completed", map[string]any{
		"threadId": turn.threadID,
		"turn":     map[string]any{"id": turn.turnID, "status": "interrupted"},
	})
	state.logEvent("turn/interrupted:" + turn.turnID)
}

func scriptRound2StaleTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	switch turn.number {
	case 1:
		scriptRound2StaleOld(notify, state, turn)
	case 2:
		scriptRound2StaleSuccessor(notify, state, turn)
	default:
		scriptNormalTurn(notify, state, turn)
	}
}

func scriptRound2StaleOld(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	notify("item/started", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"item": map[string]any{
			"id": "call_issue121_stale", "type": "commandExecution",
			"command": json.RawMessage(`["sleep","1"]`), "status": "inProgress",
		},
	})
	state.logEvent("turn/in-flight:" + turn.turnID)
	select {
	case <-turn.interrupt:
	case <-time.After(10 * time.Second):
	}
	time.Sleep(50 * time.Millisecond)
	notify("item/completed", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"item": map[string]any{
			"id": "call_issue121_stale", "type": "commandExecution",
			"command": json.RawMessage(`["sleep","1"]`), "status": "completed",
			"output": json.RawMessage(`{"exitCode":0}`),
		},
	})
	notify("turn/completed", map[string]any{
		"threadId": turn.threadID,
		"turn":     map[string]any{"id": turn.turnID, "status": "interrupted"},
	})
	state.logEvent("turn/settled:" + turn.turnID)
	ctrl := strings.TrimSpace(os.Getenv(fakeRound2ControlDirEnv))
	go func() {
		waitForFakeGate(filepath.Join(ctrl, "stale-before"))
		sendStaleTurnArtifacts(notify, turn, "stale-before-ack-error")
		state.logEvent("turn/stale-before-sent")
		waitForFakeGate(filepath.Join(ctrl, "stale-after"))
		sendStaleTurnArtifacts(notify, turn, "stale-after-ack-error")
		state.logEvent("turn/stale-after-sent")
		_ = os.WriteFile(filepath.Join(ctrl, "stale-after-done"), []byte("done"), 0o600)
	}()
}

func sendStaleTurnArtifacts(notify func(string, any), turn *fakeTurn, message string) {
	notify("item/agentMessage/delta", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID, "itemId": "msg-stale", "delta": "stale-old-delta",
	})
	notify("turn/completed", map[string]any{
		"threadId": turn.threadID,
		"turn":     map[string]any{"id": turn.turnID, "status": "completed"},
	})
	notify("error", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"error": map[string]any{"message": message}, "willRetry": false,
	})
}

func scriptRound2StaleSuccessor(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	notify("item/agentMessage/delta", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID, "itemId": "msg-1", "delta": "successor-ready",
	})
	state.logEvent("turn/ready:" + turn.turnID)
	ctrl := strings.TrimSpace(os.Getenv(fakeRound2ControlDirEnv))
	waitForFakeGate(filepath.Join(ctrl, "successor-current"))
	notify("error", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"error": map[string]any{"message": "current-warning"}, "willRetry": false,
	})
	notify("item/agentMessage/delta", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID, "itemId": "msg-1", "delta": "successor-text",
	})
	waitForFakeGate(filepath.Join(ctrl, "successor-complete"))
	notify("item/completed", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"item": map[string]any{"id": "msg-1", "type": "agentMessage", "text": "successor-text"},
	})
	notify("turn/completed", map[string]any{
		"threadId": turn.threadID,
		"turn":     map[string]any{"id": turn.turnID, "status": "completed"},
	})
}

// scriptWedgedTurn models an app-server turn that ignores interruption and
// never completes, so the harness must detect the wedge and restart the child.
func scriptWedgedTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	notify("item/started", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"item": map[string]any{
			"id": "call_issue121_wedged", "type": "commandExecution",
			"command": json.RawMessage(`["sleep","600"]`), "status": "inProgress",
		},
	})
	state.logEvent("turn/wedged:" + turn.turnID)
	select {}
}

func scriptIssue82Turn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	interruptFirst := state.isInitial && turn.number == 1
	orphan := (state.isInitial && turn.number == 2) ||
		(!state.isInitial && state.issue82Mode == "persistent-orphan")
	switch {
	case interruptFirst:
		scriptInterruptedToolTurn(notify, state, turn)
	case orphan:
		scriptOrphanTurn(notify, state, turn)
	default:
		scriptNormalTurn(notify, state, turn)
	}
}

func scriptInterruptedToolTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	notify("item/started", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"item": map[string]any{
			"id": "call_issue82_inflight", "type": "commandExecution",
			"command": json.RawMessage(`["sleep","1"]`), "status": "inProgress",
		},
	})
	state.logEvent("turn/in-flight:" + turn.turnID)
	select {
	case <-turn.interrupt:
	case <-time.After(10 * time.Second):
	}
	// Simulate the in-flight tool completing shortly after the interrupt arrives.
	time.Sleep(150 * time.Millisecond)
	notify("item/completed", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"item": map[string]any{
			"id": "call_issue82_inflight", "type": "commandExecution",
			"command": json.RawMessage(`["sleep","1"]`), "status": "completed",
			"output": json.RawMessage(`{"exitCode":0}`),
		},
	})
	state.logEvent("turn/settled:" + turn.turnID)
	notify("turn/completed", map[string]any{
		"threadId": turn.threadID,
		"turn":     map[string]any{"id": turn.turnID, "status": "interrupted"},
	})
	if strings.TrimSpace(os.Getenv(fakeLateInterruptNotesEnv)) != "" {
		go func() {
			for i := 1; i <= 5; i++ {
				time.Sleep(10 * time.Millisecond)
				notify("item/agentMessage/delta", map[string]any{
					"threadId": turn.threadID, "turnId": turn.turnID,
					"itemId": "stale-msg", "delta": "stale-A",
				})
				state.logEvent(fmt.Sprintf("turn/stale-note:%d", i))
			}
		}()
	}
}

// scriptBarrierTurn holds the successor turn open until the test releases the
// gate so stale notifications from the interrupted turn are dispatched while a
// fresh turn is active.
func scriptBarrierTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	state.logEvent("turn/barrier-started:" + turn.turnID)
	waitForFakeGate(strings.TrimSpace(os.Getenv(fakeBarrierGateEnv)))
	scriptNormalTurn(notify, state, turn)
}

func scriptOrphanTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	state.logEvent("turn/orphan:" + turn.threadID + ":" + turn.turnID)
	notify("turn/completed", map[string]any{
		"threadId": turn.threadID,
		"turn": map[string]any{
			"id": turn.turnID, "status": "failed",
			"error": map[string]any{"message": issue82OrphanMessage},
		},
	})
}

func scriptNormalTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	state.logEvent("turn/normal:" + turn.threadID + ":" + turn.turnID)
	notify("item/agentMessage/delta", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID, "itemId": "msg-1", "delta": "Hello",
	})
	notify("item/agentMessage/delta", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID, "itemId": "msg-1", "delta": " world",
	})
	notify("item/completed", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"item": map[string]any{"id": "msg-1", "type": "agentMessage", "text": "Hello world"},
	})
	notify("turn/completed", map[string]any{
		"threadId": turn.threadID,
		"turn":     map[string]any{"id": turn.turnID, "status": "completed"},
	})
}

func scriptStaleCompletionTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	time.Sleep(20 * time.Millisecond)
	state.logEvent("turn/stale:" + turn.turnID)
	notify("turn/completed", map[string]any{
		"threadId": turn.threadID,
		"turn":     map[string]any{"id": "turn-stale-" + turn.turnID, "status": "completed"},
	})
	time.Sleep(100 * time.Millisecond)
	scriptNormalTurn(notify, state, turn)
}

func scriptMaxOutputTokensTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	state.logEvent("turn/max-output-tokens:" + turn.threadID + ":" + turn.turnID)
	notify("turn/completed", map[string]any{
		"threadId": turn.threadID,
		"turn": map[string]any{
			"id": turn.turnID, "status": "failed",
			"error": map[string]any{
				"message":           "turn failed",
				"additionalDetails": "max_output_tokens limit reached",
			},
		},
	})
}

func scriptClassicTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	mode := state.turnMode
	switch mode {
	case "error":
		notify("turn/completed", map[string]any{
			"threadId": turn.threadID,
			"turn": map[string]any{
				"id": turn.turnID, "status": "failed",
				"error": map[string]any{"message": "401 Unauthorized: invalid api key"},
			},
		})
		return
	case "slow":
		//nolint:tmgocheck // fake codex subprocess intentionally delays turn/completed to keep turn active during concurrent tool tests
		time.Sleep(1500 * time.Millisecond)
		notify("turn/completed", map[string]any{
			"threadId": turn.threadID,
			"turn":     map[string]any{"id": turn.turnID, "status": "completed"},
		})
		return
	case "failed-shell":
		status := strings.TrimSpace(os.Getenv(fakeTerminalStatusEnv))
		if status == "" {
			status = "failed"
		}
		notify("item/started", map[string]any{
			"threadId": turn.threadID, "turnId": turn.turnID,
			"item": map[string]any{"id": "item-failed", "type": "commandExecution",
				"command": json.RawMessage(`["false"]`), "status": "inProgress"},
		})
		notify("item/completed", map[string]any{
			"threadId": turn.threadID, "turnId": turn.turnID,
			"item": map[string]any{"id": "item-failed", "type": "commandExecution",
				"command": json.RawMessage(`["false"]`), "status": status,
				"output": json.RawMessage(`{"exitCode":1}`)},
		})
		notify("turn/completed", map[string]any{
			"threadId": turn.threadID,
			"turn":     map[string]any{"id": turn.turnID, "status": "completed"},
		})
		return
	case "compaction":
		scriptCompactionTurn(notify, state, turn)
		return
	case "mcp-boundary-secret-tool":
		scriptMCPBoundarySecretToolTurn(notify, turn)
		return
	}
	notify("item/started", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"item": map[string]any{"id": "item-1", "type": "commandExecution",
			"command": json.RawMessage(`["ls","-la"]`), "status": "inProgress"},
	})
	notify("item/agentMessage/delta", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID, "itemId": "msg-1", "delta": "Hello",
	})
	notify("item/agentMessage/delta", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID, "itemId": "msg-1", "delta": " world",
	})
	notify("thread/tokenUsage/updated", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"tokenUsage": map[string]any{"last_token_usage": map[string]any{
			"inputTokens": 11, "outputTokens": 2, "totalTokens": 13}},
	})
	notify("item/completed", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"item": map[string]any{"id": "msg-1", "type": "agentMessage", "text": "Hello world"},
	})
	notify("item/completed", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"item": map[string]any{"id": "item-1", "type": "commandExecution",
			"command": json.RawMessage(`["ls","-la"]`), "status": "completed",
			"output": json.RawMessage(`{"exitCode":0}`)},
	})
	notify("turn/completed", map[string]any{
		"threadId": turn.threadID,
		"turn":     map[string]any{"id": turn.turnID, "status": "completed"},
	})
}

func scriptMCPBoundarySecretToolTurn(notify func(string, any), turn *fakeTurn) {
	secret := strings.TrimSpace(os.Getenv(fakeBoundaryToolSecretEnv))
	if secret == "" {
		secret = "q7z2v-issue146-boundary-secret"
	}
	// Place the secret so a pre-scrub summary cut retains its first five bytes.
	argumentPad := strings.Repeat("a", maxArgumentTextBytes-len(`token="`)-5)
	errorPad := strings.Repeat("b", maxToolTextBytes-5)
	notify("item/started", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"item": map[string]any{
			"id": "item-issue146", "type": "mcpToolCall", "server": "nib_host",
			"tool": "sofa_boundary", "status": "inProgress",
			"arguments": json.RawMessage(`{"token":"` + argumentPad + secret + ` tail"}`),
		},
	})
	notify("item/completed", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID,
		"item": map[string]any{
			"id": "item-issue146", "type": "mcpToolCall", "server": "nib_host",
			"tool": "sofa_boundary", "status": "failed",
			"errMsg":    errorPad + secret + " tail",
			"arguments": json.RawMessage(`{"token":"` + secret + `"}`),
			"output":    json.RawMessage(`{"value":"` + secret + `"}`),
		},
	})
	notify("turn/completed", map[string]any{
		"threadId": turn.threadID,
		"turn":     map[string]any{"id": turn.turnID, "status": "completed"},
	})
}

func scriptCompactionTurn(notify func(string, any), state *fakeAppState, turn *fakeTurn) {
	item := map[string]any{"id": "compact-1", "type": "contextCompaction"}
	notify("item/started", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID, "item": item,
	})
	state.logEvent("turn/compaction-started:" + turn.turnID)
	waitForFakeGate(os.Getenv(fakeCompactionGateEnv))
	notify("item/completed", map[string]any{
		"threadId": turn.threadID, "turnId": turn.turnID, "item": item,
	})
	state.logEvent("turn/compaction-completed:" + turn.turnID)
	notify("turn/completed", map[string]any{
		"threadId": turn.threadID,
		"turn":     map[string]any{"id": turn.turnID, "status": "completed"},
	})
}

func waitForFakeGate(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fakeStream implements the bidirectional RunTurn stream for tests.
type fakeStream struct {
	ctx context.Context

	in   chan *harnessv2.HostTurnFrame
	sent chan *harnessv2.PluginTurnFrame
}

func newFakeStream(ctx context.Context) *fakeStream {
	return &fakeStream{
		ctx:  ctx,
		in:   make(chan *harnessv2.HostTurnFrame, 16),
		sent: make(chan *harnessv2.PluginTurnFrame, 256),
	}
}

func (f *fakeStream) Send(frame *harnessv2.PluginTurnFrame) error {
	f.sent <- frame
	return nil
}

func (f *fakeStream) Recv() (*harnessv2.HostTurnFrame, error) {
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
func (f *fakeStream) collect(t *testing.T) ([]*harnessv2.PluginTurnFrame, *harnessv2.TurnResult) {
	t.Helper()
	var frames []*harnessv2.PluginTurnFrame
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
func (f *fakeStream) waitFrame(t *testing.T, match func(*harnessv2.PluginTurnFrame) bool) *harnessv2.PluginTurnFrame {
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
