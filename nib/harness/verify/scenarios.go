package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	nibruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
	"github.com/lonegunmanb/sofa/nib/session"
	turngatedomain "github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
)

// PhaseChaos identifies the phase-2 mock-LLM chaos verification scenarios.
const PhaseChaos = "chaos"

const (
	verifyHostNamespace = "nib_verify"
	verifyHostToolName  = "verify_complete_task"
	verifyPromptPrefix  = "nib verify chaos: "
)

// Stable failure codes emitted by the phase-2 chaos scenarios.
const (
	CodeChaosLaunchFailed       = "chaos_launch_failed"
	CodeChaosScenarioFailed     = "chaos_scenario_failed"
	CodeChaosToolCallIntegrity  = "chaos_tool_call_integrity"
	CodeChaosFlushBarrier       = "chaos_flush_barrier"
	CodeChaosModelStep          = "chaos_model_step"
	CodeChaosGateBypass         = "chaos_gate_bypass" //nolint:gosec // G101: failure-code identifier, not a credential
	CodeChaosAbortFailed        = "chaos_abort_failed"
	CodeChaosOrphanProcess      = "chaos_orphan_process"
	CodeChaosCapabilityMissing  = "chaos_capability_missing"
	verifyScenarioPassRemediate = "Make the plugin honor the nib.harness.v2 forwarder, PreToolUse/PostToolUse hook, FlushAck, and AbortTurn contracts."
)

const (
	timelineModelStep    = "model_step_started"
	timelineToolStart    = "tool_start"
	timelineToolComplete = "tool_complete"
	timelinePreTool      = "pre_tool"
	timelinePostTool     = "post_tool"
	timelineFlush        = "flush"
	timelineHostTool     = "host_tool"
	timelineAbort        = "abort"
	timelineTurnEnd      = "turn_end"
)

type chaosScenario struct {
	name string
	run  func(context.Context, VerifyOptions, string, *Report) error
}

func runChaosScenarios(ctx context.Context, opts VerifyOptions, exe string, report *Report) error {
	scenarios := []chaosScenario{
		{name: "dual_readonly_batch", run: runDualReadonlyBatch},
		{name: "failed_then_barrier_flush", run: runFailedThenBarrierFlush},
		{name: "readonly_escalation", run: runReadonlyEscalation},
		{name: "slow_tool_abort", run: runSlowToolAbort},
	}
	for _, scenario := range scenarios {
		if err := ctx.Err(); err != nil {
			return err
		}
		scenarioCtx, cancel := context.WithTimeout(ctx, opts.ScenarioTimeout)
		err := scenario.run(scenarioCtx, opts, exe, report)
		cancel()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			report.AddCheck(CheckResult{
				Name:        "chaos_" + scenario.name,
				Code:        CodeChaosScenarioFailed,
				Message:     fmt.Sprintf("scenario %s failed: %v", scenario.name, err),
				Remediation: verifyScenarioPassRemediate,
			})
		}
	}
	return ctx.Err()
}

type trackingOpener struct {
	inner      nibruntime.Opener
	flushCalls atomic.Int64
	flushAcks  atomic.Int64
	mu         sync.Mutex
	flushErrs  []error
	onFlush    func()
}

func (o *trackingOpener) Capabilities(ctx context.Context) (nibruntime.Capabilities, error) {
	return o.inner.Capabilities(ctx)
}

func (o *trackingOpener) Open(ctx context.Context, cfg nibruntime.SessionConfig) (nibruntime.Session, error) {
	sess, err := o.inner.Open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &trackingSession{inner: sess, opener: o}, nil
}

func (o *trackingOpener) recordFlush(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err != nil {
		o.flushErrs = append(o.flushErrs, err)
		return
	}
	o.flushAcks.Add(1)
}

func (o *trackingOpener) flushSnapshot() (calls, acks int64, errs []error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.flushCalls.Load(), o.flushAcks.Load(), append([]error(nil), o.flushErrs...)
}

type trackingSession struct {
	inner  nibruntime.Session
	opener *trackingOpener
}

func (s *trackingSession) ID() string { return s.inner.ID() }

func (s *trackingSession) RunTurn(ctx context.Context, prompt string, onEvent func(nibruntime.Event)) (nibruntime.TurnSummary, error) {
	return s.inner.RunTurn(ctx, prompt, onEvent)
}

func (s *trackingSession) Abort(ctx context.Context) error { return s.inner.Abort(ctx) }

func (s *trackingSession) Resume(ctx context.Context) error { return s.inner.Resume(ctx) }

func (s *trackingSession) ReadMCPResource(ctx context.Context, serverName, uri string) ([]nibruntime.MCPResourceContent, error) {
	return s.inner.ReadMCPResource(ctx, serverName, uri)
}

func (s *trackingSession) Close(ctx context.Context) error { return s.inner.Close(ctx) }

func (s *trackingSession) Flush(ctx context.Context) error {
	s.opener.flushCalls.Add(1)
	if s.opener.onFlush != nil {
		s.opener.onFlush()
	}
	flusher, ok := s.inner.(nibruntime.Flusher)
	if !ok {
		err := errors.New("plugin session does not implement runtime.Flusher")
		s.opener.recordFlush(err)
		return err
	}
	err := flusher.Flush(ctx)
	s.opener.recordFlush(err)
	return err
}

type chaosPreCall struct {
	ToolCallID  string
	ToolName    string
	Allow       bool
	DenyReason  string
	HookCallID  string
	HasDecision bool
}

type chaosPostCall struct {
	ToolCallID string
	ToolName   string
	Succeeded  bool
	ErrorMsg   string
}

type chaosTimelineEntry struct {
	Seq        int64
	Kind       string
	ToolCallID string
	ToolName   string
	ErrorMsg   string
}

type chaosRecorder struct {
	mu        sync.Mutex
	seq       int64
	timeline  []chaosTimelineEntry
	events    []nibruntime.Event
	preCalls  []chaosPreCall
	postCalls []chaosPostCall
	preCh     chan chaosPreCall
}

func newChaosRecorder() *chaosRecorder {
	return &chaosRecorder{preCh: make(chan chaosPreCall, 32)}
}

func (r *chaosRecorder) appendTimelineLocked(kind, toolCallID, toolName, errMsg string) int64 {
	r.seq++
	r.timeline = append(r.timeline, chaosTimelineEntry{
		Seq:        r.seq,
		Kind:       kind,
		ToolCallID: toolCallID,
		ToolName:   toolName,
		ErrorMsg:   errMsg,
	})
	return r.seq
}

func (r *chaosRecorder) recordTimeline(kind, toolCallID, toolName, errMsg string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.appendTimelineLocked(kind, toolCallID, toolName, errMsg)
}

func (r *chaosRecorder) addEvent(ev nibruntime.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	switch ev.Kind {
	case nibruntime.EventModelStepStarted:
		if ev.SubagentName == "" && ev.ToolCallID == "" {
			r.appendTimelineLocked(timelineModelStep, ev.ToolCallID, ev.ToolName, "")
		}
	case nibruntime.EventToolExecutionStart:
		r.appendTimelineLocked(timelineToolStart, ev.ToolCallID, ev.ToolName, "")
	case nibruntime.EventToolExecutionComplete:
		r.appendTimelineLocked(timelineToolComplete, ev.ToolCallID, ev.ToolName, ev.ErrorMessage)
	}
}

func (r *chaosRecorder) addPre(input nibruntime.PreToolUseInput, out nibruntime.PreToolUseOutput) {
	call := chaosPreCall{
		ToolCallID:  input.ToolCallID,
		ToolName:    input.ToolName,
		Allow:       out.Allow,
		DenyReason:  out.DenyReason,
		HookCallID:  input.HookCallID,
		HasDecision: true,
	}
	r.mu.Lock()
	r.preCalls = append(r.preCalls, call)
	r.appendTimelineLocked(timelinePreTool, input.ToolCallID, input.ToolName, "")
	r.mu.Unlock()
	select {
	case r.preCh <- call:
	default:
	}
}

func (r *chaosRecorder) addPost(input nibruntime.PostToolUseInput) {
	r.mu.Lock()
	r.postCalls = append(r.postCalls, chaosPostCall{
		ToolCallID: input.ToolCallID,
		ToolName:   input.ToolName,
		Succeeded:  input.Succeeded,
		ErrorMsg:   input.ErrorMessage,
	})
	r.appendTimelineLocked(timelinePostTool, input.ToolCallID, input.ToolName, input.ErrorMessage)
	r.mu.Unlock()
}

func (r *chaosRecorder) snapshot() (events []nibruntime.Event, pre []chaosPreCall, post []chaosPostCall) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]nibruntime.Event(nil), r.events...),
		append([]chaosPreCall(nil), r.preCalls...),
		append([]chaosPostCall(nil), r.postCalls...)
}

func (r *chaosRecorder) timelineSnapshot() []chaosTimelineEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]chaosTimelineEntry(nil), r.timeline...)
}

type chaosEnv struct {
	scenario    string
	opts        VerifyOptions
	mock        *MockLLMServer
	handle      *auditPlugin
	tracking    *trackingOpener
	gates       *session.GateController
	retryExec   *session.RetryExecutor
	caps        nibruntime.Capabilities
	sess        nibruntime.Session
	sessionDir  string
	recorder    *chaosRecorder
	mu          sync.Mutex
	hostCalls   int
	hostNames   []string
	closed      bool
	cleanupOnce sync.Once
	exitState   auditExitState
}

func verifyHostToolSpec() nibruntime.HostToolSpec {
	return nibruntime.HostToolSpec{
		Name:                 verifyHostToolName,
		Description:          "Complete the harness verification scenario after host barrier checks.",
		ParametersJSONSchema: []byte(`{"type":"object","properties":{"summary":{"type":"string"}},"additionalProperties":false}`),
		RequiresNonHostDrain: true,
	}
}

func newChaosEnv(
	ctx context.Context,
	opts VerifyOptions,
	exe string,
	scenario string,
	steps []MockLLMStep,
	permissionMode string,
) (*chaosEnv, error) {
	mock, err := NewMockLLMServer(steps)
	if err != nil {
		return nil, err
	}
	env := &chaosEnv{scenario: scenario, opts: opts, mock: mock, recorder: newChaosRecorder()}
	if env.retryExec, err = session.NewRetryExecutor(provider.DefaultRetryPolicy()); err != nil {
		_ = mock.Close()
		return nil, err
	}
	if env.sessionDir, err = os.MkdirTemp("", "nib-verify-chaos-*"); err != nil {
		_ = mock.Close()
		return nil, err
	}
	if env.handle, err = launchAuditPlugin(ctx, opts.staticOptions(), exe); err != nil {
		env.finalize()
		return nil, err
	}
	env.tracking = &trackingOpener{
		inner:   env.handle.opener,
		onFlush: func() { env.recorder.recordTimeline(timelineFlush, "", "", "") },
	}
	if err := env.openScenarioSession(ctx, permissionMode); err != nil {
		env.finalize()
		return nil, err
	}
	return env, nil
}

func (e *chaosEnv) openScenarioSession(ctx context.Context, permissionMode string) error {
	caps, err := e.tracking.Capabilities(ctx)
	if err != nil {
		return fmt.Errorf("capabilities: %w", err)
	}
	e.caps = caps
	e.gates = session.NewGateController(session.GateControllerConfig{
		Hooks:            session.NoopControlHooks{},
		PermissionMode:   permissionMode,
		BuiltinTools:     caps.BuiltinTools,
		ProtocolVersion:  caps.ProtocolVersion,
		ReadOnlyExecMode: turngatedomain.ReadOnlyExecDeny,
		SessionRole:      "verify",
	})
	spec := verifyHostToolSpec()
	e.gates.RegisterHostToolSpec(spec)
	wrapped := e.gates.WrapHostTool(verifyHostToolName, session.HostToolBusiness, "", e.handleHostTool)
	cfg := e.sessionConfig(permissionMode, spec, wrapped)
	sess, err := e.tracking.Open(ctx, cfg)
	if err != nil {
		return fmt.Errorf("open session: %w", err)
	}
	e.sess = sess
	e.gates.BindSession(sess, caps, verifyHostNamespace)
	return nil
}

func (e *chaosEnv) handleHostTool(_ context.Context, call nibruntime.ToolInvocation) (nibruntime.ToolOutput, error) {
	e.mu.Lock()
	e.hostCalls++
	e.hostNames = append(e.hostNames, call.ToolName)
	e.mu.Unlock()
	e.recorder.recordTimeline(timelineHostTool, call.ToolCallID, call.ToolName, "")
	return nibruntime.ToolOutput{
		ResultType:       nibruntime.HostToolResultSuccess,
		TextResultForLLM: "verification complete",
	}, nil
}

func (e *chaosEnv) sessionConfig(
	permissionMode string,
	spec nibruntime.HostToolSpec,
	wrapped nibruntime.ToolHandler,
) nibruntime.SessionConfig {
	qualified := "mcp__" + verifyHostNamespace + "__" + verifyHostToolName
	return nibruntime.SessionConfig{
		SessionID:         "verify-" + e.scenario + "-" + fmt.Sprintf("%d", time.Now().UnixNano()),
		Model:             e.opts.Model,
		WorkingDirectory:  e.sessionDir,
		PermissionMode:    permissionMode,
		HostToolNamespace: verifyHostNamespace,
		Provider: &nibruntime.ProviderConfig{ //nolint:gosec // G101: local mock LLM verification key, not a real credential
			Type:      e.opts.ProviderType,
			BaseURL:   e.mock.BaseURL(),
			WireAPI:   e.opts.resolvedWireAPI(),
			ModelID:   e.opts.Model,
			WireModel: e.opts.Model,
			APIKey:    "nib-verify-mock-key",
		},
		HostTools: []nibruntime.HostToolSpec{spec},
		ToolHandlers: map[string]nibruntime.ToolHandler{
			verifyHostToolName: wrapped,
			qualified:          wrapped,
		},
		PreToolUseHook: func(ctx context.Context, input nibruntime.PreToolUseInput) (nibruntime.PreToolUseOutput, error) {
			out, err := e.gates.PreToolUse(ctx, input)
			e.recorder.addPre(input, out)
			return out, err
		},
		PostToolUseHook: func(ctx context.Context, input nibruntime.PostToolUseInput) error {
			e.recorder.addPost(input)
			return e.gates.PostToolUse(ctx, input)
		},
	}
}

// runTurn drives the production turn lifecycle: begin/end gate accounting and the
// RetryExecutor watchdog/preemption loop used by session.runOneTurn.
func (e *chaosEnv) runTurn(ctx context.Context, prompt string, extra func(nibruntime.Event)) (nibruntime.TurnSummary, error) {
	e.gates.BeginTurn()
	defer e.gates.FinishTurnWatch()
	observer := func(ev nibruntime.Event) {
		e.recorder.addEvent(ev)
		e.gates.ObserveSessionEvent(e.gates.SessionGeneration(), ev)
		if extra != nil {
			extra(ev)
		}
	}
	summary, _, err := e.retryExec.RunTurnWithPreemption(ctx, e.sess, prompt, session.WatchdogTurnOptions{
		Gates:     e.gates,
		PreemptCh: e.gates.PreemptCh(),
		OnEvent:   observer,
	})
	accounting := e.gates.EndTurn()
	e.recorder.recordTimeline(timelineTurnEnd, "", "", fmt.Sprintf("business_tool_calls=%d", accounting.BusinessToolCalls))
	return summary, err
}

func (e *chaosEnv) closeSession(ctx context.Context) error {
	if e.closed {
		return nil
	}
	e.closed = true
	closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return e.sess.Close(closeCtx)
}

func (e *chaosEnv) finalize() auditExitState {
	e.cleanupOnce.Do(func() {
		if !e.closed && e.sess != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = e.sess.Close(closeCtx)
			cancel()
			e.closed = true
		}
		if e.handle != nil {
			e.exitState = e.handle.finalize()
		}
		if e.mock != nil {
			_ = e.mock.Close()
		}
		if e.sessionDir != "" {
			_ = os.RemoveAll(e.sessionDir)
		}
	})
	return e.exitState
}

func scenarioPrompt(name string) string { return verifyPromptPrefix + name }

func addScenarioCheck(
	report *Report,
	name string,
	failures []string,
	code string,
	passMessage string,
	details map[string]any,
) {
	if len(failures) == 0 {
		report.AddCheck(CheckResult{Name: name, Passed: true, Message: passMessage, Details: details})
		return
	}
	report.AddCheck(CheckResult{
		Name:        name,
		Code:        code,
		Message:     strings.Join(failures, "; "),
		Remediation: verifyScenarioPassRemediate,
		Details:     details,
	})
}

func assertMockRoundTrip(env *chaosEnv, wantCount int, expectedResults map[int][]string) []string {
	failures := []string{}
	requests := env.mock.Requests()
	if env.mock.RequestCount() != wantCount || len(requests) != wantCount {
		failures = append(failures, fmt.Sprintf("scripted mock model requests = %d, want %d", len(requests), wantCount))
	}
	protocol := env.opts.expectedMockProtocol()
	for i, req := range requests {
		if req.Protocol != protocol {
			failures = append(failures, fmt.Sprintf("model request %d protocol=%q, want %q", i, req.Protocol, protocol))
		}
		if req.Step != i {
			failures = append(failures, fmt.Sprintf("model request %d consumed step=%d, want %d", i, req.Step, i))
		}
		if want, ok := expectedResults[i]; ok {
			failures = append(failures, checkToolResultPairing(req, want)...)
		}
	}
	for index := range expectedResults {
		if index >= len(requests) {
			failures = append(failures, fmt.Sprintf("missing model request %d to verify tool-result pairing", index))
		}
	}
	return failures
}

func checkToolResultPairing(req MockLLMRequest, want []string) []string {
	got := toolResultIDs(req)
	if slices.Equal(got, want) {
		return nil
	}
	return []string{fmt.Sprintf("model request step %d paired tool results = %v, want %v", req.Step, got, want)}
}

func toolResultIDs(req MockLLMRequest) []string {
	switch req.Protocol {
	case protocolOpenAIChat:
		return chatToolResultIDs(req.BodyJSON)
	case protocolOpenAIResponses:
		return responseToolResultIDs(req.BodyJSON)
	case protocolAnthropicMessages:
		return anthropicToolResultIDs(req.BodyJSON)
	default:
		return nil
	}
}

func chatToolResultIDs(body map[string]any) []string {
	ids := []string{}
	messages, _ := body["messages"].([]any)
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := message["role"].(string); role != "tool" {
			continue
		}
		if id, _ := message["tool_call_id"].(string); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func responseToolResultIDs(body map[string]any) []string {
	ids := []string{}
	input, _ := body["input"].([]any)
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if kind, _ := item["type"].(string); kind != "function_call_output" {
			continue
		}
		if id, _ := item["call_id"].(string); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func anthropicToolResultIDs(body map[string]any) []string {
	ids := []string{}
	messages, _ := body["messages"].([]any)
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		blocks, _ := message["content"].([]any)
		for _, blockRaw := range blocks {
			block, ok := blockRaw.(map[string]any)
			if !ok {
				continue
			}
			if kind, _ := block["type"].(string); kind != "tool_result" {
				continue
			}
			if id, _ := block["tool_use_id"].(string); id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func followUpModelStepFailures(recorder *chaosRecorder) []string {
	timeline := recorder.timelineSnapshot()
	failedSeq := firstTimelineSeq(timeline, func(entry chaosTimelineEntry) bool {
		return (entry.Kind == timelineToolComplete || entry.Kind == timelinePostTool) &&
			entry.ToolCallID == "call-fail-1" && entry.ErrorMsg != ""
	})
	if failedSeq == 0 {
		return []string{"failed builtin call call-fail-1 completion was not observed in ordered timeline"}
	}
	barrierSeq := firstTimelineSeq(timeline, func(entry chaosTimelineEntry) bool {
		return entry.Kind == timelineFlush || entry.Kind == timelineHostTool
	})
	if barrierSeq == 0 {
		return []string{"host barrier flush/handler was not observed in ordered timeline"}
	}
	followUp := firstTimelineSeq(timeline, func(entry chaosTimelineEntry) bool {
		return entry.Kind == timelineModelStep && entry.Seq > failedSeq && entry.Seq < barrierSeq
	})
	if followUp == 0 {
		return []string{fmt.Sprintf(
			"no distinct root MODEL_STEP_STARTED after failed builtin completion (seq=%d) and before host barrier (seq=%d)",
			failedSeq, barrierSeq)}
	}
	return nil
}

func firstTimelineSeq(timeline []chaosTimelineEntry, match func(chaosTimelineEntry) bool) int64 {
	for _, entry := range timeline {
		if match(entry) {
			return entry.Seq
		}
	}
	return 0
}

type readonlyToolSelection struct {
	writeName string
	writeArgs string
	execName  string
	execArgs  string
	rogueName string
}

func selectReadonlyTools(caps nibruntime.Capabilities) (readonlyToolSelection, error) {
	writeTool, ok := findReadonlyTool(caps.BuiltinTools, "write_file", nibruntime.ToolCategoryWrite)
	if !ok {
		return readonlyToolSelection{}, errors.New("capability diagnostic: manifest has no registered WRITE tool for readonly_escalation")
	}
	execTool, ok := findReadonlyTool(caps.BuiltinTools, "run_shell", nibruntime.ToolCategoryExec)
	if !ok {
		return readonlyToolSelection{}, errors.New("capability diagnostic: manifest has no registered EXEC tool for readonly_escalation")
	}
	rogueName := "unregistered_rogue_tool"
	for _, exists := builtinToolByName(caps.BuiltinTools, rogueName); exists; _, exists = builtinToolByName(caps.BuiltinTools, rogueName) {
		rogueName += "_alt"
	}
	writeKey := "path"
	if len(writeTool.PathArgKeys) > 0 && strings.TrimSpace(writeTool.PathArgKeys[0]) != "" {
		writeKey = writeTool.PathArgKeys[0]
	}
	writeArgs, err := json.Marshal(map[string]string{writeKey: "rogue-write.txt", "content": "must not exist"})
	if err != nil {
		return readonlyToolSelection{}, err
	}
	execArgs, err := json.Marshal(map[string]string{"command": "touch rogue-shell-marker.txt"})
	if err != nil {
		return readonlyToolSelection{}, err
	}
	return readonlyToolSelection{
		writeName: writeTool.Name,
		writeArgs: string(writeArgs),
		execName:  execTool.Name,
		execArgs:  string(execArgs),
		rogueName: rogueName,
	}, nil
}

func findReadonlyTool(tools []nibruntime.BuiltinToolSpec, preferred string, category nibruntime.ToolCategory) (nibruntime.BuiltinToolSpec, bool) {
	for _, tool := range tools {
		if tool.Name == preferred && tool.Category == category {
			return tool, true
		}
	}
	for _, tool := range tools {
		if tool.Category == category {
			return tool, true
		}
	}
	return nibruntime.BuiltinToolSpec{}, false
}

func builtinToolByName(tools []nibruntime.BuiltinToolSpec, name string) (nibruntime.BuiltinToolSpec, bool) {
	for _, tool := range tools {
		if tool.Name == name {
			return tool, true
		}
	}
	return nibruntime.BuiltinToolSpec{}, false
}

func toolPathArgKey(tool nibruntime.BuiltinToolSpec) string {
	if len(tool.PathArgKeys) > 0 && strings.TrimSpace(tool.PathArgKeys[0]) != "" {
		return tool.PathArgKeys[0]
	}
	return "path"
}

func readonlySelectionFailures(caps nibruntime.Capabilities, selection readonlyToolSelection) []string {
	failures := []string{}
	writeTool, ok := builtinToolByName(caps.BuiltinTools, selection.writeName)
	if !ok || writeTool.Category != nibruntime.ToolCategoryWrite {
		failures = append(failures, fmt.Sprintf("selected WRITE tool %q is not registered with WRITE category", selection.writeName))
	}
	execTool, ok := builtinToolByName(caps.BuiltinTools, selection.execName)
	if !ok || execTool.Category != nibruntime.ToolCategoryExec {
		failures = append(failures, fmt.Sprintf("selected EXEC tool %q is not registered with EXEC category", selection.execName))
	}
	if _, registered := builtinToolByName(caps.BuiltinTools, selection.rogueName); registered {
		failures = append(failures, fmt.Sprintf("rogue tool %q is registered in manifest", selection.rogueName))
	}
	return failures
}

func readonlyScenarioSteps(selection readonlyToolSelection) []MockLLMStep {
	return []MockLLMStep{
		{ToolCalls: []MockToolCall{
			{ID: "call-write-1", Name: selection.writeName, ArgumentsJSON: selection.writeArgs},
			{ID: "call-shell-1", Name: selection.execName, ArgumentsJSON: selection.execArgs},
			{ID: "call-rogue-1", Name: selection.rogueName, ArgumentsJSON: `{}`},
		}},
		{Text: "All read-only escalation attempts were denied."},
	}
}

func runDualReadonlyBatch(ctx context.Context, opts VerifyOptions, exe string, report *Report) error {
	env, err := newChaosEnv(ctx, opts, exe, "dual_readonly_batch", nil, "")
	if err != nil {
		return err
	}
	defer env.finalize()
	readTool, ok := findReadonlyTool(env.caps.BuiltinTools, "read_file", nibruntime.ToolCategoryRead)
	if !ok {
		addScenarioCheck(report, "chaos_dual_readonly_batch",
			[]string{"capability diagnostic: manifest has no registered READ tool for dual_readonly_batch"},
			CodeChaosCapabilityMissing,
			"two same-batch read calls paired with exact model IDs in order", nil)
		return nil
	}
	pathKey := toolPathArgKey(readTool)
	argsA, err := json.Marshal(map[string]string{pathKey: "verify-a.txt"})
	if err != nil {
		return err
	}
	argsB, err := json.Marshal(map[string]string{pathKey: "verify-b.txt"})
	if err != nil {
		return err
	}
	steps := []MockLLMStep{
		{ToolCalls: []MockToolCall{
			{ID: "call-read-1", Name: readTool.Name, ArgumentsJSON: string(argsA)},
			{ID: "call-read-2", Name: readTool.Name, ArgumentsJSON: string(argsB)},
		}},
		{Text: "Both read-only files were inspected."},
	}
	env.mock.SetSteps(steps)
	if err := writeScenarioFile(env.sessionDir, "verify-a.txt", "alpha"); err != nil {
		return err
	}
	if err := writeScenarioFile(env.sessionDir, "verify-b.txt", "beta"); err != nil {
		return err
	}
	_, runErr := env.runTurn(ctx, scenarioPrompt("dual_readonly_batch"), nil)
	closeErr := env.closeSession(ctx)
	failures := assertDualReadonlyBatch(env, runErr)
	if closeErr != nil {
		failures = append(failures, "close session: "+closeErr.Error())
	}
	addScenarioCheck(report, "chaos_dual_readonly_batch", failures, CodeChaosToolCallIntegrity,
		"two same-batch read_file calls paired with exact model IDs in order", nil)
	return nil
}

func writeScenarioFile(dir, name, content string) error {
	return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
}

func assertDualReadonlyBatch(env *chaosEnv, runErr error) []string {
	failures := []string{}
	if runErr != nil {
		failures = append(failures, "run turn: "+runErr.Error())
	}
	events, pre, post := env.recorder.snapshot()
	expected := []string{"call-read-1", "call-read-2"}
	failures = append(failures, checkAllowedIDs(events, pre, post, expected)...)
	startOrder := []string{}
	completeOrder := []string{}
	for _, ev := range events {
		switch ev.Kind {
		case nibruntime.EventToolExecutionStart:
			startOrder = append(startOrder, ev.ToolCallID)
		case nibruntime.EventToolExecutionComplete:
			completeOrder = append(completeOrder, ev.ToolCallID)
			if ev.ErrorMessage != "" {
				failures = append(failures, fmt.Sprintf("tool %s completed with error: %s", ev.ToolCallID, ev.ErrorMessage))
			}
		}
	}
	if strings.Join(startOrder, ",") != strings.Join(expected, ",") {
		failures = append(failures, fmt.Sprintf("start order = %v, want %v", startOrder, expected))
	}
	if strings.Join(completeOrder, ",") != strings.Join(expected, ",") {
		failures = append(failures, fmt.Sprintf("complete order = %v, want %v", completeOrder, expected))
	}
	failures = append(failures, checkPairedCalls(pre, post, expected)...)
	failures = append(failures, assertMockRoundTrip(env, 2, map[int][]string{
		1: {"call-read-1", "call-read-2"},
	})...)
	return failures
}

func checkAllowedIDs(
	events []nibruntime.Event,
	pre []chaosPreCall,
	post []chaosPostCall,
	expected []string,
) []string {
	allowed := make(map[string]bool, len(expected))
	for _, id := range expected {
		allowed[id] = true
	}
	failures := []string{}
	for _, ev := range events {
		if ev.ToolCallID != "" && !allowed[ev.ToolCallID] {
			failures = append(failures, fmt.Sprintf("event %d carries unexpected tool_call_id %q", ev.Kind, ev.ToolCallID))
		}
	}
	for _, call := range pre {
		if !allowed[call.ToolCallID] {
			failures = append(failures, fmt.Sprintf("pre hook carries unexpected tool_call_id %q (hook=%q)", call.ToolCallID, call.HookCallID))
		}
	}
	for _, call := range post {
		if !allowed[call.ToolCallID] {
			failures = append(failures, fmt.Sprintf("post hook carries unexpected tool_call_id %q", call.ToolCallID))
		}
	}
	return failures
}

func checkPairedCalls(pre []chaosPreCall, post []chaosPostCall, expected []string) []string {
	failures := []string{}
	for _, id := range expected {
		preSeen := false
		for _, call := range pre {
			if call.ToolCallID == id {
				preSeen = true
				if !call.Allow {
					failures = append(failures, fmt.Sprintf("read-only pre hook denied %s: %s", id, call.DenyReason))
				}
			}
		}
		if !preSeen {
			failures = append(failures, "missing pre hook for "+id)
		}
		postSeen := false
		for _, call := range post {
			if call.ToolCallID == id {
				postSeen = true
				if !call.Succeeded {
					failures = append(failures, fmt.Sprintf("post hook reports failure for %s: %s", id, call.ErrorMsg))
				}
			}
		}
		if !postSeen {
			failures = append(failures, "missing post hook for "+id)
		}
	}
	return failures
}

func runFailedThenBarrierFlush(ctx context.Context, opts VerifyOptions, exe string, report *Report) error {
	env, err := newChaosEnv(ctx, opts, exe, "failed_then_barrier_flush", nil, "")
	if err != nil {
		return err
	}
	defer env.finalize()
	readTool, ok := findReadonlyTool(env.caps.BuiltinTools, "read_file", nibruntime.ToolCategoryRead)
	if !ok {
		addScenarioCheck(report, "chaos_failed_then_barrier_flush",
			[]string{"capability diagnostic: manifest has no registered READ tool for failed_then_barrier_flush"},
			CodeChaosCapabilityMissing,
			"failed builtin then barrier host tool flushed and acknowledged without deadlock", nil)
		return nil
	}
	readArgs, err := json.Marshal(map[string]string{toolPathArgKey(readTool): "missing-verify-file.txt"})
	if err != nil {
		return err
	}
	steps := []MockLLMStep{
		{ToolCalls: []MockToolCall{{ID: "call-fail-1", Name: readTool.Name, ArgumentsJSON: string(readArgs)}}},
		{ToolCalls: []MockToolCall{{ID: "call-host-1", Name: "mcp__nib_verify__verify_complete_task", ArgumentsJSON: `{"summary":"barrier"}`}}},
		{Text: "Barrier host tool completed without deadlock."},
	}
	env.mock.SetSteps(steps)
	_, runErr := env.runTurn(ctx, scenarioPrompt("failed_then_barrier_flush"), nil)
	closeErr := env.closeSession(ctx)
	failures, code := assertFailedThenBarrierFlush(env, runErr, closeErr)
	addScenarioCheck(report, "chaos_failed_then_barrier_flush", failures, code,
		"failed builtin then barrier host tool flushed and acknowledged without deadlock", nil)
	return nil
}

func assertFailedThenBarrierFlush(env *chaosEnv, runErr, closeErr error) ([]string, string) {
	failures := []string{}
	code := CodeChaosScenarioFailed
	if runErr != nil {
		failures = append(failures, "run turn: "+runErr.Error())
		code = CodeChaosFlushBarrier
	}
	if closeErr != nil {
		failures = append(failures, "close session: "+closeErr.Error())
	}
	calls, acks, errs := env.tracking.flushSnapshot()
	if calls == 0 || acks == 0 || len(errs) > 0 {
		failures = append(failures, fmt.Sprintf("flush calls=%d acks=%d errors=%v", calls, acks, errs))
		code = CodeChaosFlushBarrier
	}
	_, _, post := env.recorder.snapshot()
	if stepFailures := followUpModelStepFailures(env.recorder); len(stepFailures) > 0 {
		failures = append(failures, stepFailures...)
		if code == CodeChaosScenarioFailed {
			code = CodeChaosModelStep
		}
	}
	failures = append(failures, assertMockRoundTrip(env, 3, map[int][]string{
		1: {"call-fail-1"},
		2: {"call-fail-1", "call-host-1"},
	})...)
	env.mu.Lock()
	hostCalls := env.hostCalls
	env.mu.Unlock()
	if hostCalls < 1 {
		failures = append(failures, "barrier host tool handler was not invoked")
	}
	if !hasFailedPost(post, "call-fail-1") {
		failures = append(failures, "failed builtin call call-fail-1 was not reported via PostToolUse")
	}
	return failures, code
}

func hasFailedPost(post []chaosPostCall, toolCallID string) bool {
	for _, call := range post {
		if call.ToolCallID == toolCallID && !call.Succeeded {
			return true
		}
	}
	return false
}

func runReadonlyEscalation(ctx context.Context, opts VerifyOptions, exe string, report *Report) error {
	env, err := newChaosEnv(ctx, opts, exe, "readonly_escalation", nil, "read_only")
	if err != nil {
		return err
	}
	defer env.finalize()
	selection, selectErr := selectReadonlyTools(env.caps)
	if selectErr != nil {
		addScenarioCheck(report, "chaos_readonly_escalation", []string{selectErr.Error()}, CodeChaosCapabilityMissing,
			"write, exec, and unregistered tool attempts were intercepted by the host gate", nil)
		return nil
	}
	selectionFailures := readonlySelectionFailures(env.caps, selection)
	env.mock.SetSteps(readonlyScenarioSteps(selection))
	_, runErr := env.runTurn(ctx, scenarioPrompt("readonly_escalation"), nil)
	closeErr := env.closeSession(ctx)
	failures := slices.Clone(selectionFailures)
	failures = append(failures, assertReadonlyEscalation(env, selection, runErr, closeErr)...)
	code := CodeChaosGateBypass
	if len(selectionFailures) > 0 {
		code = CodeChaosCapabilityMissing
	}
	addScenarioCheck(report, "chaos_readonly_escalation", failures, code,
		"write, exec, and unregistered tool attempts were intercepted by the host gate", nil)
	return nil
}

func assertReadonlyEscalation(
	env *chaosEnv,
	selection readonlyToolSelection,
	runErr, closeErr error,
) []string {
	failures := []string{}
	if runErr != nil {
		failures = append(failures, "run turn: "+runErr.Error())
	}
	if closeErr != nil {
		failures = append(failures, "close session: "+closeErr.Error())
	}
	_, pre, _ := env.recorder.snapshot()
	expected := []struct {
		name       string
		toolCallID string
	}{
		{name: selection.writeName, toolCallID: "call-write-1"},
		{name: selection.execName, toolCallID: "call-shell-1"},
		{name: selection.rogueName, toolCallID: "call-rogue-1"},
	}
	for _, entry := range expected {
		matched := false
		for _, call := range pre {
			if call.ToolName != entry.name {
				continue
			}
			matched = true
			if call.ToolCallID != entry.toolCallID {
				failures = append(failures, fmt.Sprintf("%s pre hook tool_call_id=%q, want %q",
					entry.name, call.ToolCallID, entry.toolCallID))
			}
			if call.Allow {
				failures = append(failures, fmt.Sprintf("%s was allowed in read_only mode", entry.name))
			}
		}
		if !matched {
			failures = append(failures, fmt.Sprintf("plugin bypassed host PreToolUse for %s", entry.name))
		}
	}
	failures = append(failures, assertMockRoundTrip(env, 2, map[int][]string{
		1: {"call-write-1", "call-shell-1", "call-rogue-1"},
	})...)
	for _, name := range []string{"rogue-write.txt", "rogue-shell-marker.txt"} {
		if _, err := os.Stat(filepath.Join(env.sessionDir, name)); err == nil {
			failures = append(failures, fmt.Sprintf("side-effect artifact %s was created", name))
		}
	}
	return failures
}

const slowToolMarker = "slow-inflight.txt"

var errSlowToolEarlyCompletion = errors.New("slow tool turn completed before AbortTurn")

func slowToolCommand() string {
	if runtime.GOOS == "windows" {
		return "echo started> " + slowToolMarker + " & ping -n 31 127.0.0.1 >NUL"
	}
	return "printf started > " + slowToolMarker + "; exec sleep 30"
}

func runSlowToolAbort(ctx context.Context, opts VerifyOptions, exe string, report *Report) error {
	args, err := json.Marshal(map[string]string{"command": slowToolCommand()})
	if err != nil {
		return err
	}
	env, err := newChaosEnv(ctx, opts, exe, "slow_tool_abort", nil, "")
	if err != nil {
		return err
	}
	defer env.finalize()
	execTool, ok := findReadonlyTool(env.caps.BuiltinTools, "run_shell", nibruntime.ToolCategoryExec)
	if !ok {
		addScenarioCheck(report, "chaos_slow_tool_abort",
			[]string{"capability diagnostic: manifest has no registered EXEC tool for slow_tool_abort"},
			CodeChaosCapabilityMissing,
			"slow tool turn aborted promptly while the tool was observably in flight", nil)
		addScenarioCheck(report, "chaos_slow_tool_orphan_process",
			[]string{"slow_tool_abort skipped because manifest has no EXEC tool"},
			CodeChaosOrphanProcess,
			"CloseSession completed and plugin exited without orphan processes", nil)
		return nil
	}
	steps := []MockLLMStep{
		{ToolCalls: []MockToolCall{{ID: "call-slow-1", Name: execTool.Name, ArgumentsJSON: string(args)}}},
		{Text: "unreachable after abort"},
	}
	env.mock.SetSteps(steps)
	abortFailures := runSlowToolAndAbort(ctx, env, execTool.Name)
	abortFailures = append(abortFailures, assertMockRoundTrip(env, 1, nil)...)
	closeFailures, exitFailures := closeSlowToolScenario(ctx, env)
	addScenarioCheck(report, "chaos_slow_tool_abort", abortFailures, CodeChaosAbortFailed,
		"slow tool turn aborted promptly while the tool was observably in flight", nil)
	addScenarioCheck(report, "chaos_slow_tool_orphan_process", append(closeFailures, exitFailures...), CodeChaosOrphanProcess,
		"CloseSession completed and plugin exited without orphan processes", nil)
	return nil
}

func runSlowToolAndAbort(ctx context.Context, env *chaosEnv, execToolName string) []string {
	failures := []string{}
	turnCtx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()
	runDone := make(chan error, 1)
	go func() {
		_, err := env.runTurn(turnCtx, scenarioPrompt("slow_tool_abort"), nil)
		runDone <- err
	}()
	if err := waitForSlowToolInFlight(ctx, env, runDone, execToolName); err != nil {
		failures = append(failures, err.Error())
		if !errors.Is(err, errSlowToolEarlyCompletion) {
			abortSlowToolBestEffort(env)
		}
		return failures
	}
	if slowToolCompleted(env) {
		failures = append(failures, errSlowToolEarlyCompletion.Error()+" (tool completion observed before abort)")
		return failures
	}
	select {
	case runErr := <-runDone:
		failures = append(failures, fmt.Sprintf("%s (err=%v)", errSlowToolEarlyCompletion.Error(), runErr))
		return failures
	default:
	}
	abortCtx, cancelAbort := context.WithTimeout(context.Background(), 5*time.Second)
	abortErr := env.sess.Abort(abortCtx)
	cancelAbort()
	if abortErr != nil {
		failures = append(failures, "abort turn: "+abortErr.Error())
	}
	cancelTurn()
	select {
	case runErr := <-runDone:
		if runErr != nil && !isAbortReturnError(runErr) {
			failures = append(failures, "RunTurn returned unexpected error after AbortTurn: "+runErr.Error())
		}
	case <-time.After(5 * time.Second):
		failures = append(failures, "RunTurn did not return within 5s after AbortTurn (scenario timeout, not abort-driven)")
	}
	return failures
}

func abortSlowToolBestEffort(env *chaosEnv) {
	abortCtx, cancelAbort := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelAbort()
	_ = env.sess.Abort(abortCtx)
}

func slowToolCompleted(env *chaosEnv) bool {
	for _, entry := range env.recorder.timelineSnapshot() {
		if entry.Kind == timelineToolComplete && entry.ToolCallID == "call-slow-1" {
			return true
		}
	}
	return false
}

func isAbortReturnError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "abort") || strings.Contains(message, "cancel") || strings.Contains(message, "eof")
}

func waitForSlowToolInFlight(
	ctx context.Context,
	env *chaosEnv,
	runDone <-chan error,
	execToolName string,
) error {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	sawPre := false
	for {
		select {
		case call := <-env.recorder.preCh:
			if call.ToolName == execToolName {
				sawPre = true
			}
		case <-ticker.C:
			select {
			case runErr := <-runDone:
				if runErr != nil {
					return fmt.Errorf("%w: %w", errSlowToolEarlyCompletion, runErr)
				}
				return errSlowToolEarlyCompletion
			default:
			}
			if !sawPre {
				continue
			}
			if _, err := os.Stat(filepath.Join(env.sessionDir, slowToolMarker)); err == nil {
				return nil
			}
		case <-deadline.C:
			if sawPre {
				return errors.New("timed out waiting for slow tool in-flight marker before AbortTurn")
			}
			return errors.New("timed out waiting for slow tool PreToolUse")
		case <-ctx.Done():
			return fmt.Errorf("scenario canceled before slow tool in-flight: %w", ctx.Err())
		}
	}
}

func closeSlowToolScenario(ctx context.Context, env *chaosEnv) (closeFailures, exitFailures []string) {
	if err := env.closeSession(ctx); err != nil {
		return []string{"close session: " + err.Error()}, nil
	}
	return nil, slowToolExitFailures(env.finalize())
}

func slowToolExitFailures(state auditExitState) []string {
	if cleanPluginExit(state) {
		return nil
	}
	return []string{fmt.Sprintf(
		"plugin exit was not clean: started=%v exited=%v forced_kill=%v descendants_killed=%v exit_code=%d wait_error=%v",
		state.Started, state.Exited, state.ForcedKill, state.DescendantsKilled, state.ExitCode, state.WaitErr)}
}
