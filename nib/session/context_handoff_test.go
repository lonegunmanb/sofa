package session

import (
	"context"
	"encoding/json"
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
}

func (h *handoffTestHooks) enqueue(items ...HumanInterjection) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.batches = append(h.batches, append([]HumanInterjection(nil), items...))
}

func (h *handoffTestHooks) DrainInterjections(context.Context) ([]HumanInterjection, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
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

func runWorkPhaseWithGates(ctx context.Context, cfg WorkSessionConfig) (WorkResult, *GateController, error) {
	holder := &sessionHolder{}
	setup, err := prepareWorkPhase(cfg, holder)
	if err != nil {
		return WorkResult{}, nil, err
	}
	opened, err := openWorkPhaseSession(ctx, cfg, setup, holder)
	if err != nil {
		return WorkResult{}, setup.gates, err
	}
	defer func() { opened.closeCurrent(holder.current()) }()
	outcome, err := driveWorkPhase(ctx, cfg, setup, opened)
	return workPhaseResult(holder, setup, outcome, err), setup.gates, err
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
		if !strings.Contains(strings.ToLower(pre.DenyReason), "checkpoint") {
			return runtime.TurnSummary{}, handoffTestFailure("deny reason must instruct sofa_checkpoint: %q", pre.DenyReason)
		}
		out, err := handoffInvokeHost(tctx, cfg, "ckpt-1", ToolSofaCheckpoint, map[string]any{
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
		reply, err := handoffInvokeHost(tctx, cfg, "reply-1", ToolSofaPostMessage, map[string]any{
			"message": "Acknowledged API stability.",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if reply.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("board reply failed: %s", reply.TextResultForLLM)
		}
		out, err := handoffInvokeHost(tctx, cfg, "complete-1", ToolSofaCompleteWork, map[string]any{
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
		caps: runtime.Capabilities{
			HarnessName:             "handoff-test",
			DenyFeedbackMode:        runtime.DenyFeedbackInline,
			SupportsPostToolContext: true,
		},
		sessions: []*handoffTestSession{sess1, sess2},
	}
	res, err := RunWorkPhase(ctx, WorkSessionConfig{
		Opener:              opener,
		Prompt:              "Original task goal: fix internal/foo/bar.go",
		WorkspaceProbe:      probe,
		Hooks:               hooks,
		SessionRole:         "worker",
		OnSessionOpened:     onOpened,
		SessionCloseTimeout: time.Second,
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
			out, err := handoffInvokeHost(tctx, cfg, s.id+"-ckpt", ToolSofaCheckpoint, map[string]any{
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
		out, err := handoffInvokeHost(tctx, cfg, "final-complete", ToolSofaCompleteWork, map[string]any{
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

	result, gates, err := runWorkPhaseWithGates(ctx, WorkSessionConfig{
		Opener: &handoffTestOpener{
			caps:     runtime.Capabilities{SupportsPostToolContext: true},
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
		out, err := handoffInvokeHost(tctx, cfg, "complete-drain", ToolSofaCompleteWork, map[string]any{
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
		caps:     runtime.Capabilities{SupportsPostToolContext: true},
		sessions: []*handoffTestSession{sess},
	}
	result, err := RunWorkPhase(ctx, WorkSessionConfig{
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
		out, err := handoffInvokeHost(tctx, cfg, "stale-ckpt", ToolSofaCheckpoint, map[string]any{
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
		out, err := handoffInvokeHost(tctx, cfg, "stale-complete", ToolSofaCompleteWork, map[string]any{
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
		caps:     runtime.Capabilities{SupportsPostToolContext: true},
		sessions: []*handoffTestSession{sess1, sess2},
	}
	result, gates, err := runWorkPhaseWithGates(ctx, WorkSessionConfig{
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
		gates := NewGateController(GateControllerConfig{SessionRole: "worker"})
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
		gates := NewGateController(GateControllerConfig{SessionRole: "worker"})
		gen := gates.SessionGeneration()
		require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(180000, 240000, 0.75)))
		require.True(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(35000, 240000, 0.15)))
		assert.Equal(t, int64(35000), gates.governor.highWaterTokens)
		assert.Equal(t, gates.governor.sampleSeq, gates.governor.reinjectedAtSample)

		require.False(t, gates.ObserveSessionEvent(gen, runtime.Event{Kind: runtime.EventCompactionCompleted}))
		assert.Zero(t, gates.governor.highWaterTokens, "late explicit compaction must be idempotently ignored")
	})

	t.Run("small fluctuation and subagent events do not trigger", func(t *testing.T) {
		gates := NewGateController(GateControllerConfig{SessionRole: "worker"})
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
		assert.Equal(t, gates.governor.reinjectedAtSample, gates.governor.reinjectedAtSample)
		assert.Zero(t, gates.governor.sampleSeq-2, "subagent events must not advance main-session samples")
	})

	t.Run("assistant usage L1 fallback detects silent compaction", func(t *testing.T) {
		gates := NewGateController(GateControllerConfig{SessionRole: "worker"})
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
		pre, err := handoffInvokePreTool(tctx, cfg, "blind-read-0", "shell", runtime.ToolCategoryExec, "rg alpha")
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if !pre.Allow {
			return runtime.TurnSummary{}, handoffTestFailure("first read should spend the single token: %s", pre.DenyReason)
		}
		if _, err := handoffInvokePostTool(tctx, cfg, "blind-read-0", "shell", true, "rg alpha"); err != nil {
			return runtime.TurnSummary{}, err
		}
		for i := 1; i <= 2; i++ {
			denied, err := handoffInvokePreTool(tctx, cfg, fmt.Sprintf("blind-read-%d", i), "shell", runtime.ToolCategoryExec, "rg beta")
			if err != nil {
				return runtime.TurnSummary{}, err
			}
			if denied.Allow {
				return runtime.TurnSummary{}, handoffTestFailure("read %d must be denied after tokens reach zero", i)
			}
		}
		return s.waitAborted(tctx)
	})
	sess.turn = func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		prompt string,
		onEvent func(runtime.Event),
	) (runtime.TurnSummary, error) {
		if s.turns() == 1 {
			return runBlindFirstTurn(tctx, s, cfg, onEvent)
		}
		out, err := handoffInvokeHost(tctx, cfg, "blind-complete", ToolSofaCompleteWork, map[string]any{
			"summary": "completed after blind feedback",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("complete work failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "blind-turn-2", FinalContent: "done"}, nil
	}
	opener := &handoffTestOpener{
		caps: runtime.Capabilities{
			HarnessName:      "blind-test",
			DenyFeedbackMode: runtime.DenyFeedbackBlind,
		},
		sessions: []*handoffTestSession{sess},
	}
	result, err := RunWorkPhase(ctx, WorkSessionConfig{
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
	_ func(runtime.Event),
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
