package session

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/require"
)

const (
	DefaultHandoffGraceToolCalls = nibsession.DefaultHandoffGraceToolCalls
	DefaultMaxQCHandoffRotations = nibsession.DefaultMaxQCHandoffRotations
	defaultContinuationPrompt    = "Continue from your previous state."
)

var CanonicalQCPath = nibsession.CanonicalQCPath

type CheckpointResult = nibsession.CheckpointResult

func withV2TestCapabilities(caps runtime.Capabilities) runtime.Capabilities {
	if caps.ProtocolVersion == 0 {
		caps.ProtocolVersion = 2
	}
	if len(caps.BuiltinTools) == 0 {
		caps.BuiltinTools = []runtime.BuiltinToolSpec{
			{Name: "read_file", Category: runtime.ToolCategoryRead},
			{Name: "edit_file", Category: runtime.ToolCategoryWrite},
			{Name: "shell", Category: runtime.ToolCategoryExec},
		}
	}
	return caps
}

func newTestGateController(cfg GateControllerConfig) *GateController {
	if cfg.ProtocolVersion == 0 {
		cfg.ProtocolVersion = 2
	}
	if len(cfg.BuiltinTools) == 0 {
		cfg.BuiltinTools = withV2TestCapabilities(runtime.Capabilities{}).BuiltinTools
	}
	if cfg.FlushHook == nil {
		cfg.FlushHook = func(context.Context) error { return nil }
	}
	return NewGateController(cfg)
}

type closeTestSession struct {
	id      string
	cfg     runtime.SessionConfig
	turnFn  func(context.Context, runtime.SessionConfig) (runtime.TurnSummary, error)
	closeFn func(context.Context) error
}

func newCloseTestSession(id string) *closeTestSession {
	return &closeTestSession{id: id}
}

func (s *closeTestSession) ID() string { return s.id }

func (s *closeTestSession) RunTurn(ctx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
	if s.turnFn != nil {
		return s.turnFn(ctx, s.cfg)
	}
	return runtime.TurnSummary{TurnID: s.id + "-turn", FinalContent: "done"}, nil
}

func (s *closeTestSession) Abort(context.Context) error  { return nil }
func (s *closeTestSession) Resume(context.Context) error { return nil }
func (s *closeTestSession) Flush(context.Context) error  { return nil }
func (s *closeTestSession) Close(ctx context.Context) error {
	if s.closeFn != nil {
		return s.closeFn(ctx)
	}
	return nil
}
func (s *closeTestSession) ReadMCPResource(context.Context, string, string) ([]runtime.MCPResourceContent, error) {
	return nil, nil
}

type closeTestOpener struct {
	sess *closeTestSession
	caps runtime.Capabilities
}

func (o *closeTestOpener) Capabilities(context.Context) (runtime.Capabilities, error) {
	return withV2TestCapabilities(o.caps), nil
}

func (o *closeTestOpener) Open(_ context.Context, cfg runtime.SessionConfig) (runtime.Session, error) {
	o.sess.cfg = cfg
	return o.sess, nil
}

func invokeHostTool(t *testing.T, cfg runtime.SessionConfig, name string, args any) runtime.ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	handler, ok := cfg.ToolHandlers[name]
	require.True(t, ok, "host tool %q is not mounted", name)
	out, err := handler(context.Background(), runtime.ToolInvocation{
		ToolCallID:    "call-" + name,
		ToolName:      name,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	return out
}

type handoffTestTurn func(
	ctx context.Context,
	s *handoffTestSession,
	cfg runtime.SessionConfig,
	prompt string,
	onEvent func(runtime.Event),
) (runtime.TurnSummary, error)

type handoffTestSession struct {
	id   string
	turn handoffTestTurn

	mu         sync.Mutex
	cfg        runtime.SessionConfig
	prompts    []string
	turnCount  int
	abortCount int
	closeCount int
	flushCount int
	abortCh    chan struct{}
	abortOnce  sync.Once
}

func newHandoffTestSession(id string, turn handoffTestTurn) *handoffTestSession {
	return &handoffTestSession{id: id, turn: turn, abortCh: make(chan struct{})}
}

func (s *handoffTestSession) ID() string { return s.id }

func (s *handoffTestSession) RunTurn(ctx context.Context, prompt string, onEvent func(runtime.Event)) (runtime.TurnSummary, error) {
	s.mu.Lock()
	s.prompts = append(s.prompts, prompt)
	s.turnCount++
	cfg := s.cfg
	turn := s.turn
	s.mu.Unlock()
	if turn == nil {
		return runtime.TurnSummary{TurnID: s.id + "-turn", FinalContent: "done"}, nil
	}
	return turn(ctx, s, cfg, prompt, onEvent)
}

func (s *handoffTestSession) Abort(context.Context) error {
	s.mu.Lock()
	s.abortCount++
	s.mu.Unlock()
	s.abortOnce.Do(func() { close(s.abortCh) })
	return nil
}

func (s *handoffTestSession) Resume(context.Context) error { return nil }
func (s *handoffTestSession) ReadMCPResource(context.Context, string, string) ([]runtime.MCPResourceContent, error) {
	return nil, nil
}
func (s *handoffTestSession) Close(context.Context) error {
	s.mu.Lock()
	s.closeCount++
	s.mu.Unlock()
	return nil
}
func (s *handoffTestSession) Flush(context.Context) error {
	s.mu.Lock()
	s.flushCount++
	s.mu.Unlock()
	return nil
}

func (s *handoffTestSession) waitAborted(ctx context.Context) (runtime.TurnSummary, error) {
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-s.abortCh:
		return runtime.TurnSummary{TurnID: s.id + "-aborted"}, &runtime.HarnessError{
			Category:       runtime.ErrorCategoryTransient,
			HTTPStatusCode: 499,
			Message:        "turn cancelled by controlled preemption",
		}
	case <-ctx.Done():
		return runtime.TurnSummary{}, ctx.Err()
	case <-timer.C:
		return runtime.TurnSummary{}, handoffTestFailure("timed out waiting for controlled preemption abort")
	}
}

func (s *handoffTestSession) promptAt(index int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index < 0 || index >= len(s.prompts) {
		return ""
	}
	return s.prompts[index]
}

func (s *handoffTestSession) turns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnCount
}

func (s *handoffTestSession) closes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeCount
}

func (s *handoffTestSession) aborts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.abortCount
}

type handoffTestOpener struct {
	mu       sync.Mutex
	caps     runtime.Capabilities
	sessions []*handoffTestSession
	opened   []runtime.SessionConfig
	next     int
}

func (o *handoffTestOpener) Capabilities(context.Context) (runtime.Capabilities, error) {
	return o.caps, nil
}

func (o *handoffTestOpener) Open(_ context.Context, cfg runtime.SessionConfig) (runtime.Session, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.opened = append(o.opened, cfg)
	if o.next >= len(o.sessions) {
		return nil, fmt.Errorf("unexpected Open attempt %d", o.next+1)
	}
	sess := o.sessions[o.next]
	o.next++
	sess.mu.Lock()
	sess.cfg = cfg
	sess.mu.Unlock()
	return sess, nil
}

func (o *handoffTestOpener) openCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.opened)
}

func (o *handoffTestOpener) openConfigs() []runtime.SessionConfig {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]runtime.SessionConfig(nil), o.opened...)
}

func handoffTestFailure(format string, args ...any) error {
	return &runtime.HarnessError{
		Category: runtime.ErrorCategoryUnsupportedCapability,
		Message:  fmt.Sprintf(format, args...),
	}
}

func handoffPressureEvent(tokens, limit int64, fill float64) runtime.Event {
	return runtime.Event{
		Kind: runtime.EventContextPressure,
		ContextPressure: &runtime.ContextPressure{
			Known:                     true,
			CurrentContextTokens:      tokens,
			EffectiveAutoCompactLimit: limit,
			FillRatio:                 fill,
		},
	}
}

func handoffInvokePreTool(
	ctx context.Context,
	cfg runtime.SessionConfig,
	callID, toolName string,
	category runtime.ToolCategory,
	preview string,
) (runtime.PreToolUseOutput, error) {
	if cfg.PreToolUseHook == nil {
		return runtime.PreToolUseOutput{}, handoffTestFailure("PreToolUseHook is not wired")
	}
	return cfg.PreToolUseHook(ctx, runtime.PreToolUseInput{
		HookCallID:     "hook-pre-" + callID,
		ToolCallID:     callID,
		ToolName:       toolName,
		ArgumentsJSON:  []byte(`{}`),
		Category:       category,
		CommandPreview: preview,
	})
}

func handoffInvokePostTool(
	ctx context.Context,
	cfg runtime.SessionConfig,
	callID, toolName string,
	succeeded bool,
	preview string,
) (runtime.PostToolUseOutput, error) {
	if cfg.PostToolUseContextHook == nil {
		return runtime.PostToolUseOutput{}, handoffTestFailure("PostToolUseContextHook is not wired")
	}
	return cfg.PostToolUseContextHook(ctx, runtime.PostToolUseInput{
		HookCallID:     "hook-post-" + callID,
		ToolCallID:     callID,
		ToolName:       toolName,
		Succeeded:      succeeded,
		CommandPreview: preview,
	})
}

func handoffInvokeHost(
	ctx context.Context,
	cfg runtime.SessionConfig,
	callID, toolName string,
	args any,
) (runtime.ToolOutput, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return runtime.ToolOutput{}, err
	}
	handler, ok := cfg.ToolHandlers[toolName]
	if !ok {
		return runtime.ToolOutput{}, handoffTestFailure("host tool %q is not mounted", toolName)
	}
	return handler(ctx, runtime.ToolInvocation{
		ToolCallID:    callID,
		ToolName:      toolName,
		ArgumentsJSON: raw,
	})
}

type watchdogResultHooks struct {
	nibsession.NoopControlHooks
	results []nibsession.CheckpointResult
	idx     int
}

func (h *watchdogResultHooks) OnCheckpointRequestedWithResult(_ context.Context, _ DiaryInput) (nibsession.CheckpointResult, error) {
	if len(h.results) == 0 {
		return nibsession.CheckpointResult{}, nil
	}
	res := h.results[min(h.idx, len(h.results)-1)]
	h.idx++
	return res, nil
}

func newWatchdogCheckpointHandler(t *testing.T, gateCfg GateControllerConfig, opts WorkProtocolOptions) runtime.ToolHandler {
	t.Helper()
	gates := newTestGateController(gateCfg)
	_, handlers := WorkProtocolTools(gates, opts)
	handler := handlers[ToolSofaCheckpoint]
	require.NotNil(t, handler)
	return handler
}

func invokeWatchdogCheckpoint(t *testing.T, handler runtime.ToolHandler, label string) map[string]any {
	t.Helper()
	out, err := handler(context.Background(), runtime.ToolInvocation{
		ToolCallID:    "ckpt-" + label,
		ToolName:      ToolSofaCheckpoint,
		ArgumentsJSON: []byte(`{"completed":["reviewed files"],"next_steps":["continue"]}`),
	})
	require.NoError(t, err)
	require.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(out.TextResultForLLM), &payload))
	require.Equal(t, true, payload["accepted"], out.TextResultForLLM)
	return payload
}

func watchdogGuidance(payload map[string]any) (string, string) {
	warning, _ := payload["warning"].(string)
	guidance, _ := payload["guidance"].(string)
	return warning, guidance
}
