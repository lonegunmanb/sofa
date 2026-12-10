package session_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Byte-exact copies of the unexported session constants the pause contract pins.
const (
	pauseRequestedDenialLiteral = "pause requested: call sofa_pause with a structured diary entry (completed, next_steps) to hand control back to the controller before continuing"
	pauseRemediationGraceDenial = "remediation grace exhausted: call sofa_pause again after fixing the workspace, or call sofa_request_decision if the blocker cannot be fixed from inside the workspace"
	pauseReminderPromptLiteral  = "The run controller has requested a pause. Do not call any other tool. Call sofa_pause now with a structured diary entry (completed and next_steps) so your progress is saved and control returns to the controller. If you have not started yet, pass an empty completed array and describe your planned first steps in next_steps."
)

func pauseAlwaysRequested() func() bool { return func() bool { return true } }

// newPauseWorkGates wires the real Work protocol tool set (including sofa_pause) so the pause gate and
// handler are exercised exactly as an Agent would reach them.
func newPauseWorkGates(t *testing.T, cfg session.GateControllerConfig) (*session.GateController, map[string]runtime.ToolHandler) {
	t.Helper()
	if cfg.CheckpointInterval == 0 {
		cfg.CheckpointInterval = time.Hour
	}
	gates := session.NewGateController(cfg)
	_, handlers := session.WorkProtocolTools(gates, session.WorkProtocolOptions{
		WritablePaths:           []string{"internal/**"},
		AgentEscalatedFallbacks: []string{"replan"},
		GitignoreHost:           &fakeGitignoreHost{},
		GitignoreWorkspaceDir:   "/workspace",
	})
	require.Contains(t, handlers, session.ToolSofaPause)
	return gates, handlers
}

func pauseDiaryArgs() map[string]any {
	return map[string]any{"completed": []string{"work"}, "next_steps": []string{"continue"}}
}

func pauseRemediableLimitError() error {
	return &git.WorkspaceLimitError{
		ChangedFiles:   git.MaxStagedFiles + 1,
		FileLimit:      git.MaxStagedFiles,
		MaxFileBytes:   git.MaxStagedFileBytes,
		TopDirectories: []git.WorkspaceDirCount{{Dir: "node_modules", Files: 4000}},
		SamplePaths:    []string{"node_modules/a.js"},
	}
}

func TestPauseGate_DeniesBusinessToolsWhenRequested(t *testing.T) {
	gates, _ := newPauseWorkGates(t, session.GateControllerConfig{PauseRequested: pauseAlwaysRequested()})

	out, err := gates.PreToolUse(context.Background(), runtime.PreToolUseInput{
		HookCallID: "h1", ToolCallID: "tc-1", ToolName: "bash",
	})
	require.NoError(t, err)
	require.False(t, out.Allow, "a requested pause must lock every business tool")
	assert.Equal(t, pauseRequestedDenialLiteral, out.DenyReason)
}

func TestPauseGate_AllowsToolsWhenNotRequested(t *testing.T) {
	for name, cfg := range map[string]session.GateControllerConfig{
		"nil puller":       {},
		"always false":     {PauseRequested: func() bool { return false }},
		"deferred to host": {PauseRequested: func() bool { return false }},
	} {
		t.Run(name, func(t *testing.T) {
			gates, _ := newPauseWorkGates(t, cfg)
			out, err := gates.PreToolUse(context.Background(), runtime.PreToolUseInput{
				HookCallID: "h1", ToolCallID: "tc-1", ToolName: "bash",
			})
			require.NoError(t, err)
			assert.True(t, out.Allow, "an unwired pause signal must keep legacy behaviour")
		})
	}
}

func TestPauseGate_ExemptsAskAndBoardTools(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		tool string
		args map[string]any
	}{
		{session.ToolSofaRequestDecision, map[string]any{
			"question": "which retry budget wins?",
			"context":  "two packages duplicate the retry budget constant",
			"category": "architecture",
		}},
		{session.ToolSofaPauseForHuman, map[string]any{"reason": "operator sign-off required"}},
		{session.ToolSofaEscalate, map[string]any{"fallback": "replan", "summary": "blocked upstream"}},
		{session.ToolSofaPostMessage, map[string]any{"message": "acknowledged the pause request"}},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			gates, handlers := newPauseWorkGates(t, session.GateControllerConfig{PauseRequested: pauseAlwaysRequested()})
			out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers}, "tc-1", tc.tool, tc.args)
			require.NoError(t, err)
			require.NotEqual(t, runtime.HostToolResultFailure, out.ResultType, out.TextResultForLLM)
			assert.NotContains(t, out.TextResultForLLM, pauseRequestedDenialLiteral)
			assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
			_ = gates
		})
	}
}

func TestPauseGate_DeniesCheckpointAndCompleteWork(t *testing.T) {
	ctx := context.Background()
	for _, tool := range []string{session.ToolSofaCheckpoint, session.ToolSofaCompleteWork} {
		t.Run(tool, func(t *testing.T) {
			_, handlers := newPauseWorkGates(t, session.GateControllerConfig{PauseRequested: pauseAlwaysRequested()})
			args := pauseDiaryArgs()
			if tool == session.ToolSofaCompleteWork {
				args = map[string]any{"summary": "done"}
			}
			out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers}, "tc-1", tool, args)
			require.NoError(t, err)
			assert.Contains(t, out.TextResultForLLM, "pause requested")
			assert.NotContains(t, out.TextResultForLLM, `"accepted":true`)
		})
	}
}

func TestPauseGate_SkipsCheckpointGateWhenPauseRequested(t *testing.T) {
	ctx := context.Background()
	var paused atomic.Bool
	gates, _ := newPauseWorkGates(t, session.GateControllerConfig{
		CheckpointToolCalls: 1,
		PauseRequested:      paused.Load,
	})

	first, err := callBuiltInTool(ctx, runtime.SessionConfig{PreToolUseHook: gates.PreToolUse, PostToolUseHook: gates.PostToolUse},
		"tc-pre", "bash", map[string]any{"command": "ls"}, true)
	require.NoError(t, err)
	require.True(t, first.Allow)
	require.True(t, gates.CheckpointPending(), "Gate 2 must be armed for this scenario")

	paused.Store(true)
	out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{HookCallID: "h1", ToolCallID: "tc-1", ToolName: "bash"})
	require.NoError(t, err)
	require.False(t, out.Allow)
	assert.Contains(t, out.DenyReason, "pause requested")
	assert.NotContains(t, out.DenyReason, "checkpoint required",
		"the pause gate must pre-empt Gate 2 instead of letting both gates chase each other")
}

func TestSofaPause_RejectedWhenNotRequested(t *testing.T) {
	ctx := context.Background()
	gates, handlers := newPauseWorkGates(t, session.GateControllerConfig{})

	out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers}, "tc-1", session.ToolSofaPause, pauseDiaryArgs())
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, "only available after the controller requested a pause")
	assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
	_, ok := gates.Outcome()
	assert.False(t, ok, "a rejected sofa_pause must not complete the session")
}

func TestSofaPause_SuccessSetsOutcomePaused(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{}
	gates, handlers := newPauseWorkGates(t, session.GateControllerConfig{
		Hooks:          hooks,
		PauseRequested: pauseAlwaysRequested(),
	})

	out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers}, "tc-1", session.ToolSofaPause, pauseDiaryArgs())
	require.NoError(t, err)
	require.NotEqual(t, runtime.HostToolResultFailure, out.ResultType, out.TextResultForLLM)
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)

	outcome, ok := gates.Outcome()
	require.True(t, ok)
	assert.Equal(t, session.OutcomePaused, outcome.Status)

	hooks.mu.Lock()
	checkpoints := len(hooks.ckptCalls)
	hooks.mu.Unlock()
	assert.Equal(t, 1, checkpoints, "sofa_pause must persist exactly one checkpoint")
	assert.Len(t, gates.Diaries(), 1)
}

func TestSofaPause_ValidatesDiary(t *testing.T) {
	ctx := context.Background()
	gates, handlers := newPauseWorkGates(t, session.GateControllerConfig{PauseRequested: pauseAlwaysRequested()})

	out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers}, "tc-1", session.ToolSofaPause,
		map[string]any{"completed": []string{"work"}})
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
	_, ok := gates.Outcome()
	assert.False(t, ok)
}

func TestSofaPause_AfterOutcomeFurtherToolsDenied(t *testing.T) {
	ctx := context.Background()
	gates, handlers := newPauseWorkGates(t, session.GateControllerConfig{PauseRequested: pauseAlwaysRequested()})

	_, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers}, "tc-1", session.ToolSofaPause, pauseDiaryArgs())
	require.NoError(t, err)

	out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{HookCallID: "h1", ToolCallID: "tc-2", ToolName: "bash"})
	require.NoError(t, err)
	require.False(t, out.Allow)
	assert.Contains(t, out.DenyReason, "round already complete")
}

func TestSofaPause_AllowedWhileMustPauseForHuman(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{interjections: [][]session.HumanInterjection{
		{{ID: "ij-1", Message: "confirm the rollout plan", WaitForConfirmation: true}},
	}}
	gates, handlers := newPauseWorkGates(t, session.GateControllerConfig{
		Hooks:          hooks,
		PauseRequested: pauseAlwaysRequested(),
	})
	_, err := gates.DrainTurnInterjections(ctx)
	require.NoError(t, err)
	require.True(t, gates.MustPauseForHuman())

	out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers}, "tc-1", session.ToolSofaPause, pauseDiaryArgs())
	require.NoError(t, err)
	assert.NotContains(t, out.TextResultForLLM, "human confirmation required")
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)

	outcome, ok := gates.Outcome()
	require.True(t, ok)
	assert.Equal(t, session.OutcomePaused, outcome.Status)
}

func TestSofaPause_WorkspaceValidationFailureIsRemediable(t *testing.T) {
	ctx := context.Background()
	gates, handlers := newPauseWorkGates(t, session.GateControllerConfig{
		Hooks:          guardHooks{validateErr: pauseRemediableLimitError()},
		PauseRequested: pauseAlwaysRequested(),
	})

	out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers}, "tc-1", session.ToolSofaPause, pauseDiaryArgs())
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultFailure, out.ResultType)
	assert.Contains(t, out.TextResultForLLM, "node_modules")
	_, ok := gates.Outcome()
	assert.False(t, ok, "a rejected workspace must not complete the pause")

	// The rejection is Agent-fixable, so the next non-pause call runs inside the grace budget.
	allowed, preErr := gates.PreToolUse(ctx, runtime.PreToolUseInput{HookCallID: "h1", ToolCallID: "tc-2", ToolName: "bash"})
	require.NoError(t, preErr)
	assert.True(t, allowed.Allow, "a remediable rejection must unlock the repair tools")
}

func TestPauseGate_RemediationGrantedWhenPauseRequested(t *testing.T) {
	ctx := context.Background()
	gates, handlers := newPauseWorkGates(t, session.GateControllerConfig{
		Hooks:          guardHooks{validateErr: pauseRemediableLimitError()},
		PauseRequested: pauseAlwaysRequested(),
	})

	out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers}, "tc-0", session.ToolSofaPause, pauseDiaryArgs())
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, "remediation grace budget")
	assert.Contains(t, out.TextResultForLLM, session.ToolSofaPause)
	assert.NotContains(t, out.TextResultForLLM, "call sofa_checkpoint again")

	// Spend nine of the ten grace calls on built-in tools, then one on a non-handoff host tool.
	for i := 0; i < session.RemediationGraceCalls-1; i++ {
		pre, preErr := callBuiltInTool(ctx, runtime.SessionConfig{PreToolUseHook: gates.PreToolUse, PostToolUseHook: gates.PostToolUse},
			"grace-"+string(rune('a'+i)), "bash", map[string]any{"command": "rm -rf build"}, true)
		require.NoError(t, preErr)
		require.Truef(t, pre.Allow, "grace call %d must be allowed", i+1)
	}
	ignored, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers}, "tc-gi", session.ToolSofaGitignore,
		map[string]any{"action": "read"})
	require.NoError(t, err)
	assert.Contains(t, ignored.TextResultForLLM, `"accepted":true`)

	denied, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{HookCallID: "h-exhausted", ToolCallID: "tc-exhausted", ToolName: "bash"})
	require.NoError(t, err)
	require.False(t, denied.Allow)
	assert.Equal(t, pauseRemediationGraceDenial, denied.DenyReason)
}

func TestPauseGate_RemediationExhaustedEscalates(t *testing.T) {
	ctx := context.Background()
	gates, handlers := newPauseWorkGates(t, session.GateControllerConfig{
		Hooks:          guardHooks{validateErr: pauseRemediableLimitError()},
		PauseRequested: pauseAlwaysRequested(),
	})

	for i := 0; i < 4; i++ {
		_, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers}, "tc-"+string(rune('0'+i)),
			session.ToolSofaPause, pauseDiaryArgs())
		require.NoError(t, err)
	}

	denied, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{HookCallID: "h1", ToolCallID: "tc-x", ToolName: "bash"})
	require.NoError(t, err)
	require.False(t, denied.Allow)
	assert.Contains(t, denied.DenyReason, "Call "+session.ToolSofaRequestDecision)

	decision, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers}, "tc-dec", session.ToolSofaRequestDecision,
		map[string]any{
			"question": "how should the oversized artifacts be handled?",
			"context":  "the workspace keeps 4000 generated files under node_modules",
			"category": "architecture",
		})
	require.NoError(t, err)
	assert.Contains(t, decision.TextResultForLLM, `"accepted":true`)
}

func TestDriveTurnLoop_UsesPauseReminderPrompt(t *testing.T) {
	ctx := context.Background()
	var paused atomic.Bool
	hooks := &mockHooks{}
	var pauseOut runtime.ToolOutput
	sess := newScriptedSession("s-pause", runtime.SessionConfig{},
		func(tctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			started, err := callBuiltInTool(tctx, s.cfg, "tc-1", "bash", map[string]any{"command": "ls"}, true)
			require.NoError(t, err)
			require.True(t, started.Allow)
			paused.Store(true) // the controller asks for the pause while turn 1 is in flight
			return runtime.TurnSummary{FinalContent: "working"}, nil
		},
		func(tctx context.Context, s *scriptedSession, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			require.Equal(t, pauseReminderPromptLiteral, prompt)
			var err error
			pauseOut, err = callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaPause, pauseDiaryArgs())
			require.NoError(t, err)
			return runtime.TurnSummary{FinalContent: "paused"}, nil
		},
	)
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:         opener,
		Prompt:         "implement the pause slice",
		Hooks:          hooks,
		PauseRequested: paused.Load,
	})
	require.NoError(t, err)
	assert.Contains(t, pauseOut.TextResultForLLM, `"accepted":true`)
	assert.Equal(t, session.OutcomePaused, res.Outcome.Status)
}

func TestDriveTurnLoop_FirstTurnKeepsInitialPrompt(t *testing.T) {
	ctx := context.Background()
	sess := newScriptedSession("s-pause-first", runtime.SessionConfig{},
		func(tctx context.Context, s *scriptedSession, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			require.Contains(t, prompt, "implement the cooperative pause slice")
			require.Contains(t, prompt, pauseReminderPromptLiteral)
			_, err := callHostTool(tctx, s.cfg, "tc-1", session.ToolSofaPause, pauseDiaryArgs())
			require.NoError(t, err)
			return runtime.TurnSummary{FinalContent: "paused"}, nil
		},
	)
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:         opener,
		Prompt:         "implement the cooperative pause slice",
		Hooks:          &mockHooks{},
		PauseRequested: pauseAlwaysRequested(),
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomePaused, res.Outcome.Status)
	assert.Equal(t, 1, len(sess.prompts))
}

func TestDriveTurnLoop_PauseReminderCountsProtocolAttempts(t *testing.T) {
	ctx := context.Background()
	sess := newScriptedSession("s-pause-stub", runtime.SessionConfig{},
		func(_ context.Context, _ *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{FinalContent: "still thinking"}, nil
		},
	)
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	_, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:              opener,
		Prompt:              "work",
		Hooks:               &mockHooks{},
		MaxProtocolAttempts: 2,
		PauseRequested:      pauseAlwaysRequested(),
	})
	require.ErrorIs(t, err, session.ErrProtocolAttemptsExhausted)
	assert.LessOrEqual(t, sess.turnIdx, 3, "the pause reminder must consume the protocol budget instead of the max-turn ceiling")
}

func TestQCGatesIgnorePauseRequested(t *testing.T) {
	ctx := context.Background()
	var bashAllowed, pauseToolMounted bool
	sess := newScriptedSession("qc-pause", runtime.SessionConfig{},
		func(tctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			pre, err := callBuiltInTool(tctx, s.cfg, "tc-1", "bash", map[string]any{"command": "go test ./..."}, true)
			require.NoError(t, err)
			bashAllowed = pre.Allow
			_, pauseToolMounted = s.cfg.ToolHandlers[session.ToolSofaPause]
			_, err = callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaQCSubmitVerdict,
				map[string]any{"decision": "pass", "summary": "ok"})
			require.NoError(t, err)
			return runtime.TurnSummary{}, nil
		},
	)
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}
	ledger, err := session.NewQCLedger(map[string]string{"tests": "pass"})
	require.NoError(t, err)

	_, err = session.RunQCPhase(ctx, session.QCSessionConfig{
		Opener: opener,
		Prompt: "audit",
		Ledger: ledger,
		Hooks:  &mockHooks{},
	})
	require.NoError(t, err)
	assert.True(t, bashAllowed, "QC sessions never receive the pause signal (D4)")
	assert.False(t, pauseToolMounted, "sofa_pause is a Work-only tool")
}
