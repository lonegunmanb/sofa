package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type handoffTestHooks struct {
	mu               sync.Mutex
	batches          [][]HumanInterjection
	checkpointResult CheckpointResult
	diaries          []DiaryInput
	drainErr         error
}

func (h *handoffTestHooks) enqueue(items ...HumanInterjection) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.batches = append(h.batches, append([]HumanInterjection(nil), items...))
}

func (h *handoffTestHooks) DrainInterjections(context.Context) ([]HumanInterjection, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.drainErr != nil {
		return nil, h.drainErr
	}
	if len(h.batches) == 0 {
		return nil, nil
	}
	next := h.batches[0]
	h.batches = h.batches[1:]
	return append([]HumanInterjection(nil), next...), nil
}

func (h *handoffTestHooks) OnCheckpointRequested(context.Context, DiaryInput) error { return nil }

func (h *handoffTestHooks) OnCheckpointRequestedWithResult(_ context.Context, diary DiaryInput) (CheckpointResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.diaries = append(h.diaries, diary)
	return h.checkpointResult, nil
}

func (h *handoffTestHooks) ValidateWorkspaceForHandoff(context.Context) ([]string, error) {
	return nil, nil
}

func (h *handoffTestHooks) diaryCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.diaries)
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

func (s *handoffTestSession) aborts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.abortCount
}

func (s *handoffTestSession) closes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeCount
}

func (s *handoffTestSession) flushes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flushCount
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

type handoffWorkspaceProbe struct {
	mu       sync.Mutex
	snapshot WorkspaceSnapshot
	requests []WorkspaceProbeRequest
}

func (p *handoffWorkspaceProbe) Snapshot(_ context.Context, req WorkspaceProbeRequest) (WorkspaceSnapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	return p.snapshot, nil
}

func (p *handoffWorkspaceProbe) sawHandoffDetails() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, req := range p.requests {
		if req.IncludeHandoffDetails {
			return true
		}
	}
	return false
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

func invokeGatePreTool(
	ctx context.Context,
	gates *GateController,
	callID, toolName string,
	category runtime.ToolCategory,
	preview string,
) (runtime.PreToolUseOutput, error) {
	return gates.PreToolUse(ctx, runtime.PreToolUseInput{
		HookCallID:     "hook-pre-" + callID,
		ToolCallID:     callID,
		ToolName:       toolName,
		ArgumentsJSON:  []byte(`{}`),
		Category:       category,
		CommandPreview: preview,
	})
}

func invokeGatePostToolContext(
	ctx context.Context,
	gates *GateController,
	callID, toolName string,
	succeeded bool,
	preview string,
) (runtime.PostToolUseOutput, error) {
	return gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID:     "hook-post-" + callID,
		ToolCallID:     callID,
		ToolName:       toolName,
		Succeeded:      succeeded,
		CommandPreview: preview,
	})
}

func requirePreemptSignal(t *testing.T, gates *GateController) TurnPreemptReason {
	t.Helper()
	select {
	case reason := <-gates.PreemptCh():
		return reason
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for preemption signal")
		return TurnPreemptNone
	}
}

func requireNoPreemptSignal(t *testing.T, gates *GateController) {
	t.Helper()
	select {
	case reason := <-gates.PreemptCh():
		t.Fatalf("unexpected preemption signal: %v", reason)
	default:
	}
}

func TestWatermarkHandoff_80PercentDrainsToCheckpointAndOpensFreshSession(t *testing.T) {
	ctx := context.Background()
	hooks := &handoffTestHooks{checkpointResult: CheckpointResult{NoChanges: true}}
	probe := &handoffWorkspaceProbe{snapshot: WorkspaceSnapshot{
		Digest:        "handoff-snapshot-1",
		DiffStat:      "internal/foo/bar.go | 12 ++++++------",
		RecentCommits: "abc1234 fix bar.go",
		StatusShort:   " M internal/foo/bar.go\n?? notes.md",
	}}
	const diaryTail = "HANDOFF-END-SENTINEL"
	diaryEntry := "internal/foo/bar.go:42:func Baz — apply exact next edit " +
		strings.Repeat("coordinate ", 1000) + diaryTail
	require.Greater(t, len(diaryEntry), 10*1024)

	var openedMu sync.Mutex
	var openedIDs []string
	onOpened := func(id string, _ runtime.Capabilities) {
		openedMu.Lock()
		openedIDs = append(openedIDs, id)
		openedMu.Unlock()
	}

	sess1 := newHandoffTestSession("handoff-1", func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		onEvent func(runtime.Event),
	) (runtime.TurnSummary, error) {
		onEvent(handoffPressureEvent(164000, 200000, 0.82))
		hooks.enqueue(HumanInterjection{ID: "human-1", Message: "Keep the public API stable"})
		pre, err := handoffInvokePreTool(tctx, cfg, "read-during-drain", "shell", runtime.ToolCategoryExec, "rg foo internal/foo")
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if pre.Allow {
			return runtime.TurnSummary{}, handoffTestFailure("read-only call must be denied during handoff draining")
		}
		if !strings.Contains(pre.DenyReason, "custom read deny") {
			return runtime.TurnSummary{}, handoffTestFailure("deny reason must use injected HandoffPolicy: %q", pre.DenyReason)
		}
		if !strings.Contains(strings.ToLower(pre.DenyReason), "checkpoint") {
			return runtime.TurnSummary{}, handoffTestFailure("deny reason must instruct sofa_checkpoint: %q", pre.DenyReason)
		}
		out, err := handoffInvokeHost(tctx, cfg, "ckpt-1", DefaultProtocolToolNames().Checkpoint, map[string]any{
			"completed":  []string{"mapped bar.go"},
			"next_steps": []string{diaryEntry},
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("checkpoint failed: %s", out.TextResultForLLM)
		}
		return s.waitAborted(tctx)
	})

	sess2 := newHandoffTestSession("handoff-2", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		_ func(runtime.Event),
	) (runtime.TurnSummary, error) {
		reply, err := handoffInvokeHost(tctx, cfg, "reply-1", DefaultProtocolToolNames().PostMessage, map[string]any{
			"message": "Acknowledged API stability.",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if reply.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("board reply failed: %s", reply.TextResultForLLM)
		}
		out, err := handoffInvokeHost(tctx, cfg, "complete-1", DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "handoff complete",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("complete work failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "handoff-turn-2", FinalContent: "done"}, nil
	})

	opener := &handoffTestOpener{
		caps: withV2TestCapabilities(runtime.Capabilities{
			HarnessName:             "handoff-test",
			DenyFeedbackMode:        runtime.DenyFeedbackInline,
			SupportsPostToolContext: true,
		}),
		sessions: []*handoffTestSession{sess1, sess2},
	}
	res, err := runGenericWorkPhase(ctx, GenericPhaseConfig{
		Opener:              opener,
		Prompt:              "Original task goal: fix internal/foo/bar.go",
		WorkspaceProbe:      probe,
		Hooks:               hooks,
		SessionRole:         "worker",
		OnSessionOpened:     onOpened,
		SessionCloseTimeout: time.Second,
		HandoffPolicy: HandoffPolicy{
			MaxRotations:              DefaultMaxHandoffRotations,
			DrainingAdvisory:          "custom drain advisory: record a checkpoint now",
			ReadOnlyDenyReason:        "custom read deny: record a checkpoint now",
			GraceExhaustedDenyReason:  "custom grace exhausted: record a checkpoint now",
			CheckpointReadyDenyReason: "custom checkpoint ready",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, 1, sess1.aborts(), "old session must be aborted on handoff")
	assert.Equal(t, 1, sess1.closes(), "old session must be closed before opening a fresh one")
	require.Equal(t, 2, opener.openCount())
	configs := opener.openConfigs()
	assert.Empty(t, configs[1].SessionID)
	assert.Empty(t, configs[1].ResumeSessionID)
	openedMu.Lock()
	ids := append([]string(nil), openedIDs...)
	openedMu.Unlock()
	assert.Equal(t, []string{"handoff-1", "handoff-2"}, ids)
	assert.True(t, probe.sawHandoffDetails(), "handoff snapshot must request DiffStat/RecentCommits/StatusShort")

	handoffPrompt := sess2.promptAt(0)
	assert.Contains(t, handoffPrompt, "Original task goal: fix internal/foo/bar.go")
	assert.Contains(t, handoffPrompt, diaryTail, "10 KiB handoff diary coordinates must survive intact")
	assert.Contains(t, handoffPrompt, probe.snapshot.DiffStat)
	assert.Contains(t, handoffPrompt, probe.snapshot.RecentCommits)
	assert.Contains(t, handoffPrompt, "M internal/foo/bar.go")
	assert.Contains(t, handoffPrompt, "Keep the public API stable")
}

func TestWatermarkHandoff_InjectedStructuredPolicyAllowsReadOnlyAndUsesPromptGuidance(t *testing.T) {
	ctx := context.Background()
	hooks := &handoffTestHooks{checkpointResult: CheckpointResult{NoChanges: true}}
	probe := &handoffWorkspaceProbe{snapshot: WorkspaceSnapshot{
		Digest:        "structured-handoff-snapshot",
		DiffStat:      "internal/foo/bar.go | 4 ++--",
		RecentCommits: "def5678 structured handoff",
		StatusShort:   " M internal/foo/bar.go",
	}}
	const (
		turnGuidance = "structured turn guidance"
		graceReason  = "structured grace exhausted"
	)
	policy := HandoffPolicy{
		StructuredHandoffOnly:     true,
		MaxRotations:              1,
		DrainingAdvisory:          "structured drain advisory",
		TurnPromptGuidance:        turnGuidance,
		ReadOnlyDenyReason:        "structured read deny",
		GraceExhaustedDenyReason:  graceReason,
		CheckpointReadyDenyReason: "structured checkpoint ready",
	}
	turns := 0
	sess1 := newHandoffTestSession("structured-1", func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		prompt string,
		onEvent func(runtime.Event),
	) (runtime.TurnSummary, error) {
		turns++
		if turns == 1 {
			onEvent(handoffPressureEvent(164000, 200000, 0.82))
			pre, err := handoffInvokePreTool(tctx, cfg, "structured-read", "read_file", runtime.ToolCategoryRead, "foo.go")
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			if !pre.Allow {
				return runtime.TurnSummary{}, handoffTestFailure("structured handoff must keep read-only tools allowed: %s", pre.DenyReason)
			}
			if _, err := handoffInvokePostTool(tctx, cfg, "structured-read", "read_file", true, "foo.go"); err != nil {
				return runtime.TurnSummary{}, err
			}
			return runtime.TurnSummary{TurnID: "structured-turn-1", FinalContent: "draining"}, nil
		}
		if !strings.Contains(prompt, turnGuidance) {
			return runtime.TurnSummary{}, handoffTestFailure("structured turn prompt missing guidance: %q", prompt)
		}
		if strings.Contains(prompt, graceReason) {
			return runtime.TurnSummary{}, handoffTestFailure("structured prompt must not report exhausted grace before the checkpoint: %q", prompt)
		}
		out, err := handoffInvokeHost(tctx, cfg, "structured-ckpt", DefaultProtocolToolNames().Checkpoint, map[string]any{
			"completed":  []string{"structured handoff checkpoint"},
			"next_steps": []string{"continue after structured handoff"},
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("checkpoint failed: %s", out.TextResultForLLM)
		}
		return s.waitAborted(tctx)
	})
	sess2 := newHandoffTestSession("structured-2", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		_ func(runtime.Event),
	) (runtime.TurnSummary, error) {
		out, err := handoffInvokeHost(tctx, cfg, "structured-complete", DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "done after structured handoff",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("complete work failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "structured-turn-2", FinalContent: "done"}, nil
	})
	opener := &handoffTestOpener{
		caps: withV2TestCapabilities(runtime.Capabilities{
			HarnessName:             "structured-handoff-test",
			DenyFeedbackMode:        runtime.DenyFeedbackInline,
			SupportsPostToolContext: true,
		}),
		sessions: []*handoffTestSession{sess1, sess2},
	}
	res, gates, err := runGenericPhaseWithGates(ctx, GenericPhaseConfig{
		Opener:                 opener,
		BaseSession:            runtime.SessionConfig{PermissionMode: readOnlyPermissionMode},
		Prompt:                 "Structured handoff task",
		WorkspaceProbe:         probe,
		Hooks:                  hooks,
		SessionRole:            "reviewer",
		ReadOnlyCheckpointRole: true,
		HandoffPolicy:          policy,
		SessionCloseTimeout:    time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, 2, opener.openCount())
	assert.True(t, gates.StructuredHandoffOnly())
	assert.Equal(t, 1, gates.HandoffRotations())
	assert.Equal(t, 1, gates.governor.MaxHandoffRotations())
	assert.True(t, probe.sawHandoffDetails())
	assert.Contains(t, sess1.promptAt(1), turnGuidance)
}

func TestWatermarkHandoff_CleanWorktreeCheckpointSucceedsWithoutNoChangePenalty(t *testing.T) {
	ctx := context.Background()
	hooks := &handoffTestHooks{checkpointResult: CheckpointResult{NoChanges: true}}
	probe := &handoffWorkspaceProbe{snapshot: WorkspaceSnapshot{Digest: "clean-worktree"}}
	makeRotationTurn := func() handoffTestTurn {
		return func(
			tctx context.Context,
			s *handoffTestSession,
			cfg runtime.SessionConfig,
			_ string,
			onEvent func(runtime.Event),
		) (runtime.TurnSummary, error) {
			onEvent(handoffPressureEvent(164000, 200000, 0.82))
			out, err := handoffInvokeHost(tctx, cfg, s.id+"-ckpt", DefaultProtocolToolNames().Checkpoint, map[string]any{
				"completed":  []string{"rotation checkpoint"},
				"next_steps": []string{"continue after handoff"},
			})
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			if out.ResultType != runtime.HostToolResultSuccess {
				return runtime.TurnSummary{}, handoffTestFailure("checkpoint failed: %s", out.TextResultForLLM)
			}
			return s.waitAborted(tctx)
		}
	}
	sessions := make([]*handoffTestSession, 0, DefaultMaxHandoffRotations+1)
	for i := 0; i < DefaultMaxHandoffRotations; i++ {
		sessions = append(sessions, newHandoffTestSession(fmt.Sprintf("clean-%d", i+1), makeRotationTurn()))
	}
	final := newHandoffTestSession("clean-final", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		onEvent func(runtime.Event),
	) (runtime.TurnSummary, error) {
		onEvent(handoffPressureEvent(164000, 200000, 0.82))
		pre, err := handoffInvokePreTool(tctx, cfg, "final-read", "shell", runtime.ToolCategoryExec, "rg foo")
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if !pre.Allow {
			return runtime.TurnSummary{}, handoffTestFailure("fifth 80%% watermark must not re-enter draining: %s", pre.DenyReason)
		}
		if _, err := handoffInvokePostTool(tctx, cfg, "final-read", "shell", true, "rg foo"); err != nil {
			return runtime.TurnSummary{}, err
		}
		out, err := handoffInvokeHost(tctx, cfg, "final-complete", DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "done after rotation cap",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("complete work failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "clean-final-turn", FinalContent: "done"}, nil
	})
	sessions = append(sessions, final)

	result, gates, err := runGenericPhaseWithGates(ctx, GenericPhaseConfig{
		Opener: &handoffTestOpener{
			caps:     withV2TestCapabilities(runtime.Capabilities{SupportsPostToolContext: true}),
			sessions: sessions,
		},
		Prompt:              "Rotate to the four-rotation cap",
		WorkspaceProbe:      probe,
		Hooks:               hooks,
		SessionRole:         "worker",
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, result.Outcome.Status)
	assert.Equal(t, DefaultMaxHandoffRotations, gates.HandoffRotations())
	assert.Zero(t, gates.ConsecutiveNoChangeCheckpoints())
	assert.False(t, gates.HandoffDraining())
	assert.Equal(t, DefaultMaxHandoffRotations, hooks.diaryCount())
}

func TestWatermarkHandoff_CompleteWorkDuringDrainingExitsWithoutExtraSession(t *testing.T) {
	ctx := context.Background()
	sess := newHandoffTestSession("complete-1", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		onEvent func(runtime.Event),
	) (runtime.TurnSummary, error) {
		onEvent(handoffPressureEvent(164000, 200000, 0.82))
		out, err := handoffInvokeHost(tctx, cfg, "complete-drain", DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "finished while draining",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("complete work failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "complete-turn", FinalContent: "finished"}, nil
	})
	opener := &handoffTestOpener{
		caps:     withV2TestCapabilities(runtime.Capabilities{SupportsPostToolContext: true}),
		sessions: []*handoffTestSession{sess},
	}
	result, err := runGenericWorkPhase(ctx, GenericPhaseConfig{
		Opener:      opener,
		Prompt:      "complete during drain",
		SessionRole: "worker",
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, result.Outcome.Status)
	assert.Equal(t, 1, opener.openCount(), "no extra empty session may be opened after a terminal outcome")
	assert.Equal(t, 1, sess.turns())
}

func TestWatermarkHandoff_StaleGenerationHighWatermarkIgnoredAfterRotation(t *testing.T) {
	ctx := context.Background()
	hooks := &handoffTestHooks{checkpointResult: CheckpointResult{NoChanges: true}}
	probe := &handoffWorkspaceProbe{snapshot: WorkspaceSnapshot{Digest: "stale-gen-snapshot"}}
	oldEmitters := make(chan func(runtime.Event), 1)

	sess1 := newHandoffTestSession("stale-1", func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		onEvent func(runtime.Event),
	) (runtime.TurnSummary, error) {
		oldEmitters <- onEvent
		onEvent(handoffPressureEvent(164000, 200000, 0.82))
		out, err := handoffInvokeHost(tctx, cfg, "stale-ckpt", DefaultProtocolToolNames().Checkpoint, map[string]any{
			"completed":  []string{"checkpoint before generation fence"},
			"next_steps": []string{"verify stale pressure is ignored"},
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("checkpoint failed: %s", out.TextResultForLLM)
		}
		return s.waitAborted(tctx)
	})
	sess2 := newHandoffTestSession("stale-2", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		_ func(runtime.Event),
	) (runtime.TurnSummary, error) {
		oldOnEvent := <-oldEmitters
		oldOnEvent(handoffPressureEvent(176000, 200000, 0.88))
		pre, err := handoffInvokePreTool(tctx, cfg, "fresh-read", "shell", runtime.ToolCategoryExec, "cat main.go")
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if !pre.Allow {
			return runtime.TurnSummary{}, handoffTestFailure("stale generation pressure must not re-enter draining: %s", pre.DenyReason)
		}
		if _, err := handoffInvokePostTool(tctx, cfg, "fresh-read", "shell", true, "cat main.go"); err != nil {
			return runtime.TurnSummary{}, err
		}
		out, err := handoffInvokeHost(tctx, cfg, "stale-complete", DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "fresh session stays active",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("complete work failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "stale-turn-2", FinalContent: "done"}, nil
	})
	opener := &handoffTestOpener{
		caps:     withV2TestCapabilities(runtime.Capabilities{SupportsPostToolContext: true}),
		sessions: []*handoffTestSession{sess1, sess2},
	}
	result, gates, err := runGenericPhaseWithGates(ctx, GenericPhaseConfig{
		Opener:              opener,
		Prompt:              "Ignore stale generation pressure",
		WorkspaceProbe:      probe,
		Hooks:               hooks,
		SessionRole:         "worker",
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, result.Outcome.Status)
	assert.Equal(t, 2, opener.openCount())
	assert.Equal(t, uint64(2), gates.SessionGeneration())
	assert.Equal(t, 1, gates.HandoffRotations())
	assert.False(t, gates.HandoffDraining(), "stale gen=1 pressure must not enter draining in gen=2")
}

func TestPassiveCompaction_ExplicitAndTokenDropIdempotentDedupAndSubagentFilter(t *testing.T) {
	t.Run("explicit compaction then sample drop does not double reinject", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{SessionRole: "worker"})
		gen := gates.SessionGeneration()
		require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(180000, 240000, 0.75)))
		assert.Equal(t, int64(180000), gates.governor.highWaterTokens)

		require.True(t, gates.ObserveSessionEvent(gen, runtime.Event{Kind: runtime.EventCompactionCompleted}))
		assert.Zero(t, gates.governor.highWaterTokens, "explicit compaction must zero highWaterTokens")
		assert.Zero(t, gates.pendingAdvisoryContext, "state machine returns need flag; caller enqueues")

		gates.EnqueueCompactionRecoverySnapshot()
		assert.Contains(t, gates.pendingAdvisoryContext, "## Physical Execution Fact Snapshot")

		require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(35000, 240000, 0.15)))
		assert.Equal(t, int64(35000), gates.governor.highWaterTokens)
	})

	t.Run("token drop infers compaction and late explicit event is ignored", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{SessionRole: "worker"})
		gen := gates.SessionGeneration()
		require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(180000, 240000, 0.75)))
		require.True(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(35000, 240000, 0.15)))
		assert.Equal(t, int64(35000), gates.governor.highWaterTokens)
		assert.Equal(t, gates.governor.sampleSeq, gates.governor.reinjectedAtSample)

		require.False(t, gates.ObserveSessionEvent(gen, runtime.Event{Kind: runtime.EventCompactionCompleted}))
		assert.Zero(t, gates.governor.highWaterTokens, "late explicit compaction must be idempotently ignored")
	})

	t.Run("small fluctuation and subagent events do not trigger", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{SessionRole: "worker"})
		gen := gates.SessionGeneration()
		require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(6000, 240000, 0.025)))
		require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(2000, 240000, 0.008)))
		assert.Equal(t, int64(6000), gates.governor.highWaterTokens)

		sub := handoffPressureEvent(12000, 240000, 0.05)
		sub.SubagentName = "explore-subagent"
		require.False(t, gates.ObserveSessionEvent(gen, sub))
		assert.Equal(t, int64(6000), gates.governor.highWaterTokens)

		subCompaction := runtime.Event{Kind: runtime.EventCompactionCompleted, SubagentName: "explore-subagent"}
		require.False(t, gates.ObserveSessionEvent(gen, subCompaction))
		assert.Equal(t, uint64(2), gates.governor.sampleSeq, "subagent events must not advance main-session samples")
	})

	t.Run("assistant usage L1 fallback detects silent compaction", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{SessionRole: "worker"})
		gen := gates.SessionGeneration()
		require.False(t, gates.ObserveSessionEvent(gen, runtime.Event{
			Kind:  runtime.EventAssistantUsage,
			Usage: &runtime.TokenUsage{InputTokens: 180000},
		}))
		require.True(t, gates.ObserveSessionEvent(gen, runtime.Event{
			Kind:  runtime.EventAssistantUsage,
			Usage: &runtime.TokenUsage{InputTokens: 35000},
		}))
	})
}

func TestBlindDenyFeedback_TwoStrikesPreemptsTurnAndDeliversDeduplicatedPrompt(t *testing.T) {
	ctx := context.Background()
	sess := newHandoffTestSession("blind-1", func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		_ func(runtime.Event),
	) (runtime.TurnSummary, error) {
		if s.turns() == 1 {
			return runBlindFirstTurn(tctx, s, cfg)
		}
		out, err := handoffInvokeHost(tctx, cfg, "blind-complete", DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "completed after blind feedback",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("complete work failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "blind-turn-2", FinalContent: "done"}, nil
	})
	opener := &handoffTestOpener{
		caps: withV2TestCapabilities(runtime.Capabilities{
			HarnessName:      "blind-test",
			DenyFeedbackMode: runtime.DenyFeedbackBlind,
		}),
		sessions: []*handoffTestSession{sess},
	}
	result, err := runGenericWorkPhase(ctx, GenericPhaseConfig{
		Opener:          opener,
		Prompt:          "blind deny test",
		ReadOnlyCallCap: 1,
		SessionRole:     "worker",
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, result.Outcome.Status)
	assert.Equal(t, 1, opener.openCount(), "blind preemption must keep the same session open")
	assert.Equal(t, 2, sess.turns())
	assert.Equal(t, 1, sess.aborts())

	secondPrompt := sess.promptAt(1)
	assert.Contains(t, secondPrompt, "[HARNESS GATE FEEDBACK]")
	assert.Contains(t, secondPrompt, "Read-only exploration quota exhausted")
	assert.Equal(t, 1, strings.Count(secondPrompt, "Read-only exploration quota exhausted"),
		"deduplicated deny reasons must appear once in the next-turn prompt")
}

func runBlindFirstTurn(
	ctx context.Context,
	s *handoffTestSession,
	cfg runtime.SessionConfig,
) (runtime.TurnSummary, error) {
	pre, err := handoffInvokePreTool(ctx, cfg, "blind-read-0", "shell", runtime.ToolCategoryExec, "rg alpha")
	if err != nil {
		return runtime.TurnSummary{}, err
	}
	if !pre.Allow {
		return runtime.TurnSummary{}, handoffTestFailure("first read should spend the single token: %s", pre.DenyReason)
	}
	if _, err := handoffInvokePostTool(ctx, cfg, "blind-read-0", "shell", true, "rg alpha"); err != nil {
		return runtime.TurnSummary{}, err
	}
	for i := 1; i <= 2; i++ {
		denied, err := handoffInvokePreTool(ctx, cfg, fmt.Sprintf("blind-read-%d", i), "shell", runtime.ToolCategoryExec, "rg beta")
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if denied.Allow {
			return runtime.TurnSummary{}, handoffTestFailure("read %d must be denied after tokens reach zero", i)
		}
	}
	return s.waitAborted(ctx)
}

func TestContextHandoff_ForcedGracePrefersCurrentLedgerOverOlderDiary(t *testing.T) {
	ctx := context.Background()
	hooks := &handoffTestHooks{checkpointResult: CheckpointResult{NoChanges: true}}
	probe := &handoffWorkspaceProbe{snapshot: WorkspaceSnapshot{Digest: "forced-ledger-snapshot"}}

	sess1 := newHandoffTestSession("forced-1", func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		onEvent func(runtime.Event),
	) (runtime.TurnSummary, error) {
		onEvent(handoffPressureEvent(164000, 200000, 0.82))
		for i := 0; i < DefaultHandoffGraceToolCalls; i++ {
			callID := fmt.Sprintf("forced-write-%d", i)
			preview := fmt.Sprintf("edit_file internal/file%d.go", i)
			pre, err := handoffInvokePreTool(tctx, cfg, callID, "edit_file", runtime.ToolCategoryWrite, preview)
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			if !pre.Allow {
				return runtime.TurnSummary{}, handoffTestFailure("grace write %d denied: %s", i, pre.DenyReason)
			}
			if _, err := handoffInvokePostTool(tctx, cfg, callID, "edit_file", true, preview); err != nil {
				return runtime.TurnSummary{}, err
			}
		}
		return s.waitAborted(tctx)
	})
	sess2 := newHandoffTestSession("forced-2", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		_ func(runtime.Event),
	) (runtime.TurnSummary, error) {
		out, err := handoffInvokeHost(tctx, cfg, "forced-complete", DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "forced handoff complete",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("complete failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "forced-turn-2", FinalContent: "done"}, nil
	})
	opener := &handoffTestOpener{
		caps: withV2TestCapabilities(runtime.Capabilities{
			DenyFeedbackMode:        runtime.DenyFeedbackInline,
			SupportsPostToolContext: true,
		}),
		sessions: []*handoffTestSession{sess1, sess2},
	}
	result, err := runGenericWorkPhase(ctx, GenericPhaseConfig{
		Opener:         opener,
		Prompt:         "finish without checkpointing",
		WorkspaceProbe: probe,
		Hooks:          hooks,
		SessionRole:    "worker",
		InitialRecentDiaries: []TimelineCheckpoint{{
			Seq: 1,
			Diary: DiaryInput{
				Completed: []string{"PRIOR DIARY SENTINEL"},
				NextSteps: []string{"obsolete continuation"},
			},
		}},
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, result.Outcome.Status)
	require.Equal(t, 2, opener.openCount())

	handoffPrompt := sess2.promptAt(0)
	assert.Contains(t, handoffPrompt, "## Physical Execution Fact Snapshot")
	assert.Contains(t, handoffPrompt, "edit_file")
	assert.NotContains(t, handoffPrompt, "PRIOR DIARY SENTINEL",
		"forced handoff must use the current fact ledger instead of an older diary")
}

func TestContextHandoff_FastCheckpointRotatesBeforeNextOldTurn(t *testing.T) {
	ctx := context.Background()
	hooks := &handoffTestHooks{checkpointResult: CheckpointResult{NoChanges: true}}

	sess1 := newHandoffTestSession("fast-1", func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		onEvent func(runtime.Event),
	) (runtime.TurnSummary, error) {
		if s.turns() > 1 {
			return s.waitAborted(tctx)
		}
		onEvent(handoffPressureEvent(164000, 200000, 0.82))
		out, err := handoffInvokeHost(tctx, cfg, "fast-checkpoint", DefaultProtocolToolNames().Checkpoint, map[string]any{
			"completed":  []string{"saved"},
			"next_steps": []string{"continue in fresh session"},
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("checkpoint failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "fast-turn-1", FinalContent: "checkpointed"}, nil
	})
	sess2 := newHandoffTestSession("fast-2", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		_ func(runtime.Event),
	) (runtime.TurnSummary, error) {
		time.Sleep(25 * time.Millisecond)
		out, err := handoffInvokeHost(tctx, cfg, "fast-complete", DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "fast checkpoint complete",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("complete failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "fast-turn-2", FinalContent: "done"}, nil
	})
	opener := &handoffTestOpener{
		caps: withV2TestCapabilities(runtime.Capabilities{
			DenyFeedbackMode:        runtime.DenyFeedbackInline,
			SupportsPostToolContext: true,
		}),
		sessions: []*handoffTestSession{sess1, sess2},
	}
	result, err := runGenericWorkPhase(ctx, GenericPhaseConfig{
		Opener:              opener,
		Prompt:              "fast checkpoint race",
		Hooks:               hooks,
		SessionRole:         "worker",
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, result.Outcome.Status)
	assert.Equal(t, 1, sess1.turns(), "the old session must not receive a continuation turn")
	assert.Equal(t, 1, sess1.closes(), "the old session must close before the fresh session runs")
	assert.Equal(t, 2, opener.openCount())
	assert.Zero(t, sess2.aborts(), "the delayed checkpoint signal must not abort the fresh session")
}

func TestContextHandoff_Issue97IncidentAFlushReclaimImmediatePreempt(t *testing.T) {
	ctx := context.Background()
	hooks := &handoffTestHooks{checkpointResult: CheckpointResult{NoChanges: true}}

	sess1 := newHandoffTestSession("issue97-1", func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		onEvent func(runtime.Event),
	) (runtime.TurnSummary, error) {
		if s.turns() > 1 {
			return s.waitAborted(tctx)
		}
		pre, err := handoffInvokePreTool(tctx, cfg, "orphan-patch", "apply_patch", runtime.ToolCategoryWrite, "edit")
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if !pre.Allow {
			return runtime.TurnSummary{}, handoffTestFailure("apply_patch must be approved before watermark: %s", pre.DenyReason)
		}
		onEvent(runtime.Event{Kind: runtime.EventModelStepStarted})
		onEvent(handoffPressureEvent(164000, 200000, 0.82))
		out, err := handoffInvokeHost(tctx, cfg, "issue97-checkpoint", DefaultProtocolToolNames().Checkpoint, map[string]any{
			"completed":  []string{"saved orphan flush"},
			"next_steps": []string{"continue in fresh session"},
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("checkpoint failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "issue97-turn-1", FinalContent: "checkpointed"}, nil
	})
	sess2 := newHandoffTestSession("issue97-2", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		_ func(runtime.Event),
	) (runtime.TurnSummary, error) {
		out, err := handoffInvokeHost(tctx, cfg, "issue97-complete", DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "issue 97 incident A complete",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("complete failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "issue97-turn-2", FinalContent: "done"}, nil
	})
	opener := &handoffTestOpener{
		caps: withV2TestCapabilities(runtime.Capabilities{
			ProtocolVersion:         2,
			DenyFeedbackMode:        runtime.DenyFeedbackInline,
			SupportsPostToolContext: true,
			BuiltinTools: []runtime.BuiltinToolSpec{
				{Name: "apply_patch", Category: runtime.ToolCategoryWrite, PathArgKeys: []string{"path"}, ExpectsStreamStart: true},
				{Name: "shell", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
				{Name: "read_file", Category: runtime.ToolCategoryRead},
			},
		}),
		sessions: []*handoffTestSession{sess1, sess2},
	}
	result, gates, err := runGenericPhaseWithGates(ctx, GenericPhaseConfig{
		Opener:              opener,
		Prompt:              "issue 97 incident A",
		Hooks:               hooks,
		SessionRole:         "worker",
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, result.Outcome.Status)
	assert.Equal(t, 1, sess1.turns(), "the old session must not receive a continuation turn")
	assert.Equal(t, 1, sess1.closes(), "the old session must close before the fresh session runs")
	assert.Equal(t, 1, sess1.flushes(), "sofa_checkpoint must Flush to reclaim the orphaned apply_patch")
	assert.Equal(t, 2, opener.openCount())
	assert.Zero(t, sess2.aborts(), "the immediate preempt must not abort the fresh session")
	assert.Zero(t, gates.turnGate.activeCount(), "Flush reclaim must remove the orphaned apply_patch slot")
}

func TestContextHandoff_BlindDenyAfterCheckpointPrefersReadyHandoff(t *testing.T) {
	ctx := context.Background()
	hooks := &handoffTestHooks{checkpointResult: CheckpointResult{NoChanges: true}}

	sess1 := newHandoffTestSession("blind-handoff-1", func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		onEvent func(runtime.Event),
	) (runtime.TurnSummary, error) {
		if s.turns() > 1 {
			return runtime.TurnSummary{}, handoffTestFailure("old session received a second turn after a persisted draining checkpoint")
		}
		onEvent(handoffPressureEvent(164000, 200000, 0.82))
		out, err := handoffInvokeHost(tctx, cfg, "blind-handoff-ckpt", DefaultProtocolToolNames().Checkpoint, map[string]any{
			"completed":  []string{"saved before blind denial"},
			"next_steps": []string{"continue in fresh session"},
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("checkpoint failed: %s", out.TextResultForLLM)
		}
		pre, err := handoffInvokePreTool(tctx, cfg, "blind-after-ckpt-read", "shell", runtime.ToolCategoryExec, "rg handlers")
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if pre.Allow {
			return runtime.TurnSummary{}, handoffTestFailure("read must be denied during draining")
		}
		return s.waitAborted(tctx)
	})
	sess2 := newHandoffTestSession("blind-handoff-2", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		_ func(runtime.Event),
	) (runtime.TurnSummary, error) {
		out, err := handoffInvokeHost(tctx, cfg, "blind-handoff-complete", DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "fresh session completed after blind denial",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("complete failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "blind-handoff-turn-2", FinalContent: "done"}, nil
	})

	opener := &handoffTestOpener{
		caps: withV2TestCapabilities(runtime.Capabilities{
			DenyFeedbackMode:        runtime.DenyFeedbackBlind,
			SupportsPostToolContext: true,
		}),
		sessions: []*handoffTestSession{sess1, sess2},
	}
	result, err := runGenericWorkPhase(ctx, GenericPhaseConfig{
		Opener:              opener,
		Prompt:              "blind denial after draining checkpoint",
		Hooks:               hooks,
		MaxTurns:            2,
		SessionRole:         "worker",
		SessionCloseTimeout: time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, result.Outcome.Status)
	assert.Equal(t, 2, opener.openCount(), "ready handoff must open the fresh session")
	assert.Equal(t, 1, sess1.turns(), "old session must not receive the blind feedback turn")
	assert.Equal(t, 1, sess2.turns(), "fresh session must receive the remaining turn")
	assert.Equal(t, 1, sess1.closes())
	assert.Zero(t, sess2.aborts())
}

func assertBlindBurstCoalesced(
	t *testing.T,
	gates *GateController,
	callPrefix, preview string,
) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		out, err := invokeGatePreTool(ctx, gates, fmt.Sprintf("%s-%d", callPrefix, i), "shell", runtime.ToolCategoryExec, preview)
		require.NoError(t, err)
		require.False(t, out.Allow)
	}
	assert.Equal(t, TurnPreemptBlindGateDeny, requirePreemptSignal(t, gates))
	requireNoPreemptSignal(t, gates)
	require.NotEmpty(t, gates.DrainBlindDenyReasons())
	gates.BeginTurn()
	requireNoPreemptSignal(t, gates)
}

func TestBlindDenyFeedback_CoalescesBurstAndFencesFeedbackTurn(t *testing.T) {
	t.Run("draining burst", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{
			SessionRole:      "worker",
			DenyFeedbackMode: runtime.DenyFeedbackBlind,
			ReadOnlyCallCap:  1,
		})
		gates.BeginTurn()
		gen := gates.SessionGeneration()
		require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(164000, 200000, 0.82)))
		assertBlindBurstCoalesced(t, gates, "drain-deny", "rg handlers")
	})

	t.Run("zero token burst", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{
			SessionRole:      "worker",
			DenyFeedbackMode: runtime.DenyFeedbackBlind,
			ReadOnlyCallCap:  1,
		})
		ctx := context.Background()
		gates.BeginTurn()
		first, err := invokeGatePreTool(ctx, gates, "zero-read-0", "shell", runtime.ToolCategoryExec, "rg alpha")
		require.NoError(t, err)
		require.True(t, first.Allow)
		if _, err := invokeGatePostToolContext(ctx, gates, "zero-read-0", "shell", true, "rg alpha"); err != nil {
			require.NoError(t, err)
		}
		assertBlindBurstCoalesced(t, gates, "zero-deny", "rg beta")
	})
}

func assertCompactionRemovedHandoffAdvisory(
	t *testing.T,
	trigger func(*GateController, uint64) bool,
) {
	t.Helper()
	gates := newTestGateController(GateControllerConfig{
		SessionRole:             "worker",
		DenyFeedbackMode:        runtime.DenyFeedbackInline,
		SupportsPostToolContext: true,
	})
	gen := gates.SessionGeneration()
	require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(164000, 200000, 0.82)))
	require.True(t, gates.HandoffDraining())
	gates.mu.Lock()
	gates.queuePendingAdvisoryLocked("[HARNESS BUDGET] unrelated advisory")
	gates.mu.Unlock()

	require.True(t, trigger(gates, gen))
	gates.EnqueueCompactionRecoverySnapshot()
	require.False(t, gates.HandoffDraining())

	out, err := invokeGatePreTool(context.Background(), gates, "post-compaction-read", "shell", runtime.ToolCategoryExec, "rg foo")
	require.NoError(t, err)
	require.True(t, out.Allow)
	assert.NotContains(t, out.AdditionalContext, "[HARNESS HANDOFF 80%]")
	assert.Contains(t, out.AdditionalContext, "[HARNESS BUDGET] unrelated advisory")
	assert.Contains(t, out.AdditionalContext, "## Physical Execution Fact Snapshot")
}

func TestPassiveCompaction_RemovesStaleHandoffAdvisory(t *testing.T) {
	t.Run("explicit compaction", func(t *testing.T) {
		assertCompactionRemovedHandoffAdvisory(t, func(gates *GateController, gen uint64) bool {
			return gates.ObserveSessionEvent(gen, runtime.Event{Kind: runtime.EventCompactionCompleted})
		})
	})
	t.Run("inferred compaction", func(t *testing.T) {
		assertCompactionRemovedHandoffAdvisory(t, func(gates *GateController, gen uint64) bool {
			return gates.ObserveSessionEvent(gen, handoffPressureEvent(30000, 200000, 0.15))
		})
	})
}

func TestContextHandoff_ForcedBlindRotationDropsStaleHandoffAdvisory(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		SessionRole:             "worker",
		DenyFeedbackMode:        runtime.DenyFeedbackBlind,
		SupportsPostToolContext: true,
	})
	gates.BeginTurn()
	gen := gates.SessionGeneration()
	require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(164000, 200000, 0.82)))
	gates.mu.Lock()
	gates.queuePendingAdvisoryLocked("[HARNESS BUDGET] unrelated advisory")
	gates.mu.Unlock()

	for i := 0; i < DefaultHandoffGraceToolCalls; i++ {
		preview := fmt.Sprintf("edit_file internal/file%d.go", i)
		out, err := invokeGatePreTool(ctx, gates, fmt.Sprintf("write-%d", i), "edit_file", runtime.ToolCategoryWrite, preview)
		require.NoError(t, err)
		require.True(t, out.Allow, out.DenyReason)
	}
	for i := 0; i < DefaultHandoffGraceToolCalls; i++ {
		preview := fmt.Sprintf("edit_file internal/file%d.go", i)
		_, err := invokeGatePostToolContext(ctx, gates, fmt.Sprintf("write-%d", i), "edit_file", true, preview)
		require.NoError(t, err)
	}
	assert.Equal(t, TurnPreemptContextHandoff, requirePreemptSignal(t, gates))

	gates.AbortTurnCleanup(true)
	gates.AdvanceGeneration()
	readTool := gates.WrapHostTool("fresh_read", HostToolReadOnly, "", func(
		context.Context,
		runtime.ToolInvocation,
	) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "fresh-read-ok"}, nil
	})
	out, err := readTool(ctx, runtime.ToolInvocation{
		ToolCallID:    "fresh-host-read",
		ToolName:      "fresh_read",
		ArgumentsJSON: []byte(`{"path":"fresh.go"}`),
	})
	require.NoError(t, err)
	require.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
	assert.NotContains(t, out.TextResultForLLM, "[HARNESS HANDOFF 80%]")
	assert.Contains(t, out.TextResultForLLM, "[HARNESS BUDGET] unrelated advisory")
}

func assertNonHostWritesDrainBeforeForcedHandoff(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		SessionRole:             "worker",
		DenyFeedbackMode:        runtime.DenyFeedbackInline,
		SupportsPostToolContext: true,
	})
	gates.BeginTurn()
	gen := gates.SessionGeneration()
	require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(164000, 200000, 0.82)))
	for i := 0; i < DefaultHandoffGraceToolCalls; i++ {
		preview := fmt.Sprintf("edit_file internal/file%d.go", i)
		out, err := invokeGatePreTool(ctx, gates, fmt.Sprintf("write-%d", i), "edit_file", runtime.ToolCategoryWrite, preview)
		require.NoError(t, err)
		require.True(t, out.Allow)
	}
	for _, index := range []int{0, 2, 4, 1} {
		preview := fmt.Sprintf("edit_file internal/file%d.go", index)
		_, err := invokeGatePostToolContext(ctx, gates, fmt.Sprintf("write-%d", index), "edit_file", true, preview)
		require.NoError(t, err)
		requireNoPreemptSignal(t, gates)
		assert.False(t, gates.governor.ForcedLedgerHandoff())
	}
	_, err := invokeGatePostToolContext(ctx, gates, "write-3", "edit_file", true, "edit_file internal/file3.go")
	require.NoError(t, err)
	assert.Equal(t, TurnPreemptContextHandoff, requirePreemptSignal(t, gates))
}

func waitHostWriteDone(t *testing.T, done <-chan string, want string) {
	t.Helper()
	select {
	case got := <-done:
		require.Equal(t, want, got)
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for host write %s", want)
	}
}

func assertHostWritesDrainBeforeForcedHandoff(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		SessionRole:             "worker",
		DenyFeedbackMode:        runtime.DenyFeedbackInline,
		SupportsPostToolContext: true,
	})
	gates.BeginTurn()
	gen := gates.SessionGeneration()
	require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(164000, 200000, 0.82)))

	const count = DefaultHandoffGraceToolCalls
	releases := make(map[string]chan struct{}, count)
	for i := 0; i < count; i++ {
		releases[fmt.Sprintf("host-write-%d", i)] = make(chan struct{})
	}
	started := make(chan string, count)
	done := make(chan string, count)
	handler := gates.WrapHostTool("edit_file", HostToolBusiness, "", func(
		_ context.Context,
		call runtime.ToolInvocation,
	) (runtime.ToolOutput, error) {
		started <- call.ToolCallID
		<-releases[call.ToolCallID]
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "ok"}, nil
	})
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("host-write-%d", i)
		go func(callID string) {
			_, _ = handler(ctx, runtime.ToolInvocation{ToolCallID: callID, ToolName: "edit_file", ArgumentsJSON: []byte(`{"path":"file.go"}`)})
			done <- callID
		}(id)
	}
	for i := 0; i < count; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for concurrent host writes to start")
		}
	}
	for _, index := range []int{0, 2, 4, 1} {
		id := fmt.Sprintf("host-write-%d", index)
		close(releases[id])
		waitHostWriteDone(t, done, id)
		requireNoPreemptSignal(t, gates)
		assert.False(t, gates.governor.ForcedLedgerHandoff())
	}
	close(releases["host-write-3"])
	waitHostWriteDone(t, done, "host-write-3")
	assert.Equal(t, TurnPreemptContextHandoff, requirePreemptSignal(t, gates))
}

func TestContextHandoff_ForcedGraceWaitsForOutstandingWrites(t *testing.T) {
	t.Run("non-host writes", assertNonHostWritesDrainBeforeForcedHandoff)
	t.Run("host writes", assertHostWritesDrainBeforeForcedHandoff)
	t.Run("denied host call", assertDeniedHostCallDrainsBeforeForcedHandoff)
}

type blockingDrainHooks struct {
	handoffTestHooks
	block   <-chan struct{}
	entered chan struct{}
	release chan struct{}
}

func (h *blockingDrainHooks) DrainInterjections(context.Context) ([]HumanInterjection, error) {
	select {
	case <-h.block:
		select {
		case <-h.entered:
		default:
			close(h.entered)
		}
		<-h.release
	default:
	}
	return nil, nil
}

func assertDeniedHostCallDrainsBeforeForcedHandoff(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	block := make(chan struct{})
	hooks := &blockingDrainHooks{
		block:   block,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	gates := newTestGateController(GateControllerConfig{
		Hooks:                   hooks,
		SessionRole:             "worker",
		DenyFeedbackMode:        runtime.DenyFeedbackInline,
		SupportsPostToolContext: true,
	})
	gates.BeginTurn()
	gen := gates.SessionGeneration()
	require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(164000, 200000, 0.82)))
	for i := 0; i < DefaultHandoffGraceToolCalls; i++ {
		preview := fmt.Sprintf("edit_file internal/file%d.go", i)
		out, err := invokeGatePreTool(ctx, gates, fmt.Sprintf("drained-write-%d", i), "edit_file", runtime.ToolCategoryWrite, preview)
		require.NoError(t, err)
		require.True(t, out.Allow)
	}
	close(block)
	host := gates.WrapHostTool("read_file", HostToolReadOnly, "", func(
		context.Context,
		runtime.ToolInvocation,
	) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess}, nil
	})
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		_, _ = host(ctx, runtime.ToolInvocation{ToolCallID: "overlapping-host-read", ToolName: "read_file"})
	}()
	select {
	case <-hooks.entered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for denied host call to enter")
	}
	for i := 0; i < DefaultHandoffGraceToolCalls; i++ {
		preview := fmt.Sprintf("edit_file internal/file%d.go", i)
		_, err := invokeGatePostToolContext(ctx, gates, fmt.Sprintf("drained-write-%d", i), "edit_file", true, preview)
		require.NoError(t, err)
		requireNoPreemptSignal(t, gates)
	}
	assert.False(t, gates.governor.ForcedLedgerHandoff())
	close(hooks.release)
	select {
	case <-hostDone:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for denied host call to exit")
	}
	assert.Equal(t, TurnPreemptContextHandoff, requirePreemptSignal(t, gates))
}

func TestPassiveCompaction_NativePressureWinsOverUsageFallback(t *testing.T) {
	usage := func(tokens int64) runtime.Event {
		return runtime.Event{
			Kind:  runtime.EventAssistantUsage,
			Usage: &runtime.TokenUsage{InputTokens: tokens},
		}
	}
	gates := newTestGateController(GateControllerConfig{SessionRole: "worker"})
	gen := gates.SessionGeneration()

	require.False(t, gates.ObserveSessionEvent(gen, usage(180000)))
	require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(180000, 240000, 0.75)))
	require.False(t, gates.ObserveSessionEvent(gen, usage(35000)),
		"usage fallback must not run after native pressure is observed")
	require.True(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(35000, 240000, 0.146)))
	require.False(t, gates.ObserveSessionEvent(gen, runtime.Event{Kind: runtime.EventCompactionCompleted}),
		"explicit compaction after the paired pressure drop must be idempotently ignored")
}

func TestBlindDenyFeedback_EarlyPreToolDenialIsAccounted(t *testing.T) {
	t.Run("interjection drain failure", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{
			Hooks:            &handoffTestHooks{drainErr: errors.New("hook unavailable")},
			SessionRole:      "worker",
			DenyFeedbackMode: runtime.DenyFeedbackBlind,
		})
		gates.BeginTurn()
		gen := gates.SessionGeneration()
		require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(164000, 200000, 0.82)))

		out, err := invokeGatePreTool(context.Background(), gates, "early-deny", "shell", runtime.ToolCategoryExec, "rg foo")
		require.NoError(t, err)
		require.False(t, out.Allow)
		assert.Contains(t, out.DenyReason, "drain human interjections: hook unavailable")
		assert.Equal(t, TurnPreemptBlindGateDeny, requirePreemptSignal(t, gates))
		reasons := gates.DrainBlindDenyReasons()
		require.Len(t, reasons, 1)
		assert.Contains(t, reasons[0], "hook unavailable")
	})

	t.Run("locked phase", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{
			SessionRole:      "worker",
			DenyFeedbackMode: runtime.DenyFeedbackBlind,
			Policy:           testLockedPhasePolicy("locked phase active: call test_review_tool", "test_review_tool"),
		})
		gates.SetLockedPhaseActive(true)
		gates.BeginTurn()
		gen := gates.SessionGeneration()
		require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(164000, 200000, 0.82)))

		out, err := invokeGatePreTool(context.Background(), gates, "locked-phase-deny", "shell", runtime.ToolCategoryExec, "rg foo")
		require.NoError(t, err)
		require.False(t, out.Allow)
		assert.Contains(t, out.DenyReason, "locked phase active")
		assert.Equal(t, TurnPreemptBlindGateDeny, requirePreemptSignal(t, gates))
		require.NotEmpty(t, gates.DrainBlindDenyReasons())
	})
}

func TestPassiveCompaction_QueuedRecoveryRefreshesAtDelivery(t *testing.T) {
	t.Run("compaction before edit settlement delivers updated modified warning", func(t *testing.T) {
		probe := &handoffWorkspaceProbe{snapshot: WorkspaceSnapshot{Digest: "snap-1"}}
		gates := newTestGateController(GateControllerConfig{
			SessionRole:             "worker",
			WorkspaceProbe:          probe,
			SupportsPostToolContext: true,
		})
		gates.BeginTurn()
		gen := gates.SessionGeneration()

		// Read a.txt lines 1-10 and settle it cleanly.
		readOut, err := gates.PreToolUse(context.Background(), runtime.PreToolUseInput{
			HookCallID:     "hook-pre-read-1",
			ToolCallID:     "read-1",
			ToolName:       "read_file",
			Category:       runtime.ToolCategoryRead,
			CommandPreview: "a.txt",
			ArgumentsJSON:  []byte(`{"path":"a.txt","start_line":1,"end_line":10}`),
		})
		require.NoError(t, err)
		require.True(t, readOut.Allow)
		_, err = gates.PostToolUseContext(context.Background(), runtime.PostToolUseInput{
			HookCallID: "hook-post-read-1",
			ToolCallID: "read-1",
			ToolName:   "read_file",
			Succeeded:  true,
		})
		require.NoError(t, err)

		// Admit edit_file on a.txt, then observe explicit compaction BEFORE edit settles.
		editOut, err := gates.PreToolUse(context.Background(), runtime.PreToolUseInput{
			HookCallID:     "hook-pre-edit-1",
			ToolCallID:     "edit-1",
			ToolName:       "edit_file",
			Category:       runtime.ToolCategoryWrite,
			CommandPreview: "a.txt",
			ArgumentsJSON:  []byte(`{"path":"a.txt"}`),
		})
		require.NoError(t, err)
		require.True(t, editOut.Allow)

		require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(160000, 200000, 0.80)))
		require.True(t, gates.ObserveSessionEvent(gen, runtime.Event{Kind: runtime.EventCompactionCompleted}))
		gates.queuePendingAdvisoryLocked("[UNRELATED ADVISORY] keep me")
		gates.EnqueueCompactionRecoverySnapshot()

		// Now the edit settles with updated digest and ChangedFiles=[a.txt].
		probe.mu.Lock()
		probe.snapshot = WorkspaceSnapshot{Digest: "snap-2", ChangedFiles: []string{"a.txt"}}
		probe.mu.Unlock()
		_, err = gates.PostToolUseContext(context.Background(), runtime.PostToolUseInput{
			HookCallID:     "hook-post-edit-1",
			ToolCallID:     "edit-1",
			ToolName:       "edit_file",
			CommandPreview: "a.txt",
			Succeeded:      true,
		})
		require.NoError(t, err)

		// Next allowed PreToolUse must deliver refreshed facts reflecting modified a.txt and preserve unrelated advisory.
		nextOut, err := gates.PreToolUse(context.Background(), runtime.PreToolUseInput{
			HookCallID:     "hook-pre-read-2",
			ToolCallID:     "read-2",
			ToolName:       "read_file",
			Category:       runtime.ToolCategoryRead,
			CommandPreview: "b.txt",
			ArgumentsJSON:  []byte(`{"path":"b.txt","start_line":1,"end_line":5}`),
		})
		require.NoError(t, err)
		require.True(t, nextOut.Allow)
		assert.Contains(t, nextOut.AdditionalContext, "[UNRELATED ADVISORY] keep me")
		assert.Contains(t, nextOut.AdditionalContext, "a.txt")
		assert.Contains(t, nextOut.AdditionalContext, "MODIFIED SINCE LAST READ")

		// Strictly one-time consumption: subsequent PreToolUse must not re-deliver compaction facts.
		thirdOut, err := gates.PreToolUse(context.Background(), runtime.PreToolUseInput{
			HookCallID:     "hook-pre-read-3",
			ToolCallID:     "read-3",
			ToolName:       "read_file",
			Category:       runtime.ToolCategoryRead,
			CommandPreview: "c.txt",
			ArgumentsJSON:  []byte(`{"path":"c.txt","start_line":1,"end_line":5}`),
		})
		require.NoError(t, err)
		require.True(t, thirdOut.Allow)
		assert.NotContains(t, thirdOut.AdditionalContext, "## Physical Execution Fact Snapshot")
	})

	t.Run("compaction between event success and hook verifier failure delivers failed result", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{
			SessionRole:             "worker",
			WorkspaceProbe:          &handoffWorkspaceProbe{snapshot: WorkspaceSnapshot{Digest: "snap-1"}},
			SupportsPostToolContext: true,
		})
		gates.BeginTurn()
		gen := gates.SessionGeneration()

		execOut, err := gates.PreToolUse(context.Background(), runtime.PreToolUseInput{
			HookCallID:     "hook-pre-test-1",
			ToolCallID:     "test-1",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "go test ./pkg",
			ArgumentsJSON:  []byte(`{"command":"go test ./pkg"}`),
		})
		require.NoError(t, err)
		require.True(t, execOut.Allow)

		// Event-only completion arrives first with optimistic success, then compaction fires.
		_, err = gates.PostToolUseContext(context.Background(), runtime.PostToolUseInput{
			HookCallID:     eventFallbackHookPrefix + "test-1",
			ToolCallID:     "test-1",
			ToolName:       "shell",
			CommandPreview: "go test ./pkg",
			Succeeded:      true,
		})
		require.NoError(t, err)
		require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(160000, 200000, 0.80)))
		require.True(t, gates.ObserveSessionEvent(gen, runtime.Event{Kind: runtime.EventCompactionCompleted}))
		gates.EnqueueCompactionRecoverySnapshot()

		// Definitive PostToolUseContext reports failure before the queued recovery snapshot is delivered.
		_, err = gates.PostToolUseContext(context.Background(), runtime.PostToolUseInput{
			HookCallID:     "hook-post-test-1",
			ToolCallID:     "test-1",
			ToolName:       "shell",
			CommandPreview: "go test ./pkg",
			Succeeded:      false,
			ErrorMessage:   "exit status 1",
			ExitCode:       1,
			HasExitCode:    true,
		})
		require.NoError(t, err)

		nextOut, err := gates.PreToolUse(context.Background(), runtime.PreToolUseInput{
			HookCallID:     "hook-pre-read-after-fail",
			ToolCallID:     "read-after-fail",
			ToolName:       "read_file",
			Category:       runtime.ToolCategoryRead,
			CommandPreview: "pkg/foo.go",
			ArgumentsJSON:  []byte(`{"path":"pkg/foo.go","start_line":1,"end_line":20}`),
		})
		require.NoError(t, err)
		require.True(t, nextOut.Allow)
		assert.Contains(t, nextOut.AdditionalContext, "## Physical Execution Fact Snapshot")
		assert.Contains(t, nextOut.AdditionalContext, "failed")
		assert.NotContains(t, nextOut.AdditionalContext, "go test ./pkg: succeeded")
	})
}
