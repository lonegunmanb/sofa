package session

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func issue100TruncationError(message string) *runtime.HarnessError {
	return &runtime.HarnessError{
		Category:       runtime.ErrorCategoryInternal,
		HTTPStatusCode: 400,
		Message:        message,
	}
}

func issue100HarnessError(status int32, message string) *runtime.HarnessError {
	return &runtime.HarnessError{
		Category:       runtime.ErrorCategoryInternal,
		HTTPStatusCode: status,
		Message:        message,
	}
}

func issue100RetryPolicy() provider.RetryPolicy {
	return provider.RetryPolicy{
		ModelCallRetries:  3,
		LifecycleRetries:  2,
		ErrorMessageRegex: []string{`(?i)incomplete response returned, reason: max_output_tokens`, `500`},
	}
}

func issue100InvokeHost(
	t *testing.T,
	ctx context.Context,
	cfg runtime.SessionConfig,
	callID, toolName string,
	args any,
) runtime.ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	handler, ok := cfg.ToolHandlers[toolName]
	require.True(t, ok, "host tool %q must be mounted", toolName)
	out, err := handler(ctx, runtime.ToolInvocation{
		ToolCallID:    callID,
		ToolName:      toolName,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	return out
}

func TestIssue100_OutputTruncationMatcher(t *testing.T) {
	t.Parallel()

	accepted := []string{
		"response incomplete: max_output_tokens",
		`{"error":{"message":"max_output_tokens exceeded"}}`,
		"stopped: max_output_tokens truncation",
		"max_output_tokens limit reached",
		"hit max_output_tokens",
		"output token limit reached",
		"output tokens limit exceeded",
		"reason: max_tokens",
		"stop_reason: max_tokens",
		"finish_reason: max_tokens",
		"finish_reason: length",
		"finish_reason: length\nrequest_id: req_qc100",
		"stop_reason: max_tokens\nrequest_id: req_qc100",
		"stop_reason: max_tokens\r\nrequest_id: req_qc100",
		"finish_reason: length (completion token cap reached)",
		`"finish_reason" : "max_tokens"`,
		`"stop_reason":"max_tokens"`,
		`{"finish_reason": "length"}`,
		`{"finish_reason" : "length"}`,
		`{"finish_reason":"length","usage":{}}`,
		`{"message":"captured tool stdout was empty","finish_reason":"length"}`,
		"finish_reason_max_tokens",
		"stop_reason_max_tokens",
		"Incomplete response returned (max_tokens)",
		"Incomplete response returned (length)",
		"Incomplete response returned, reason: max_output_tokens",
		"Invalid response: Incomplete response returned, reason: max_output_tokens",
		"Incomplete response returned, reason: max_output_tokens; captured tool stderr: invalid patch: hunk at line 17",
		"Incomplete response returned, reason: max_output_tokens; captured tool stderr: invalid value for max_output_tokens",
	}
	for _, message := range accepted {
		t.Run("accepted/"+message, func(t *testing.T) {
			assert.True(t, isOutputTruncatedMessage(message))
		})
	}

	rejected := []string{
		"unsupported parameter: max_output_tokens",
		"invalid value for max_output_tokens",
		"max_output_tokens must be greater than 0",
		"unknown parameter max_output_tokens",
		"unrecognized field max_output_tokens",
		"invalid value: max_output_tokens incomplete",
		"max_output_tokens: 1024",
		"context window exceeded",
		"finish_reason: stop",
		"finish_reason: length of input context",
		"stop_reason: max_tokens remaining",
		"reason: stop",
		"max_tokens is not a valid parameter",
		"Incomplete response returned: input context length exceeded",
		`Input context length exceeded; {"previous_finish_reason":"length"}`,
		`Input context length exceeded; {"previous.finish_reason":"length"}`,
		"Incomplete response returned: length of input context exceeds the context window",
		"Invalid 'max_output_tokens': integer is below the minimum limit of 16",
		"Parameter 'max_output_tokens' exceeds the model's allowed output token limit of 32768",
	}
	for _, message := range rejected {
		t.Run("rejected/"+message, func(t *testing.T) {
			assert.False(t, isOutputTruncatedMessage(message))
		})
	}
}

func TestIssue100_IsOutputTruncatedErrorFiltersHarnessCategories(t *testing.T) {
	t.Parallel()

	message := "response incomplete: max_output_tokens reached"
	assert.False(t, isOutputTruncatedError(nil))
	assert.False(t, isOutputTruncatedError(errors.New(message)))
	assert.True(t, isOutputTruncatedError(&runtime.HarnessError{Category: runtime.ErrorCategoryInternal, Message: message}))
	assert.True(t, isOutputTruncatedError(&runtime.HarnessError{Category: runtime.ErrorCategoryUnspecified, Message: message}))
	assert.False(t, isOutputTruncatedError(&runtime.HarnessError{Category: runtime.ErrorCategoryTransient, Message: message}))
	assert.False(t, isOutputTruncatedError(&runtime.HarnessError{Category: runtime.ErrorCategoryRateLimit, Message: message}))
	assert.False(t, isOutputTruncatedError(&runtime.HarnessError{Category: runtime.ErrorCategoryContextLimit, Message: message}))
	assert.False(t, isOutputTruncatedError(&runtime.HarnessError{Category: runtime.ErrorCategoryInternal, Message: "invalid value for max_output_tokens"}))
	assert.False(t, isOutputTruncatedError(&runtime.HarnessError{Category: runtime.ErrorCategoryInternal, Message: "max_output_tokens: 1024"}))
}

func TestIssue100_RetryExecutorNeverBlindRetriesOutputTruncation(t *testing.T) {
	t.Parallel()

	exec, err := NewRetryExecutor(provider.RetryPolicy{
		ModelCallRetries:  3,
		ErrorMessageRegex: []string{"incomplete", "500"},
	})
	require.NoError(t, err)

	truncations := []*runtime.HarnessError{
		{Category: runtime.ErrorCategoryInternal, HTTPStatusCode: 500, Message: "response incomplete: max_output_tokens reached"},
		{Category: runtime.ErrorCategoryUnspecified, Message: "incomplete: finish_reason: length"},
	}
	for _, truncErr := range truncations {
		assert.False(t, exec.isModelCallRetryable(truncErr), "output truncation must never be blind-retried: %s", truncErr.Message)
	}

	assert.True(t, exec.isModelCallRetryable(&runtime.HarnessError{
		Category:       runtime.ErrorCategoryInternal,
		HTTPStatusCode: 500,
		Message:        "upstream 500 server failure",
	}), "non-truncation regex retries must remain unchanged")
}

func TestIssue100_DrainDeferredInterjectionsKeepsPendingTurnInterjections(t *testing.T) {
	t.Parallel()

	var nilGates *GateController
	assert.Nil(t, nilGates.DrainDeferredInterjections())

	gates := NewGateController(GateControllerConfig{})
	deferred := HumanInterjection{ID: "ij-deferred", Message: "DEFERRED_MESSAGE"}
	inFlight := HumanInterjection{ID: "ij-inflight", Message: "INFLIGHT_MESSAGE"}
	gates.mu.Lock()
	gates.recordMidTurnInterjectionsLocked([]HumanInterjection{deferred}, true)
	gates.recordMidTurnInterjectionsLocked([]HumanInterjection{inFlight}, false)
	gates.mu.Unlock()

	assert.Equal(t, []HumanInterjection{deferred}, gates.DrainDeferredInterjections())
	assert.Empty(t, gates.DrainDeferredInterjections(), "draining must clear the deferred buffer")
	assert.Equal(t, []HumanInterjection{deferred, inFlight}, gates.PendingTurnInterjections(),
		"pendingTurnInterjections must remain intact for later Issue #82 recovery")
}

func TestIssue100_OutputTruncationContinuationPromptPhaseAware(t *testing.T) {
	t.Parallel()

	t.Run("work prompt includes incremental guidance, active reminders, and deferred interjections", func(t *testing.T) {
		gates := NewGateController(GateControllerConfig{PauseRequested: func() bool { return true }})
		deferred := HumanInterjection{ID: "ij-1", Message: "DEFERRED_WORK_MESSAGE"}
		gates.mu.Lock()
		gates.checkpointPending = true
		gates.mustPauseForHuman = true
		gates.recordMidTurnInterjectionsLocked([]HumanInterjection{deferred}, true)
		gates.mu.Unlock()

		prompt := outputTruncationContinuationPrompt(turnLoopParams{
			Gates:              gates,
			NativeTerminalTool: ToolSofaCompleteWork,
		})
		lower := strings.ToLower(prompt)
		assert.Contains(t, lower, "avoid oversized patches")
		assert.Contains(t, lower, "full-file rewrites")
		assert.Contains(t, lower, "smaller incremental steps")
		assert.Contains(t, lower, "current workspace state")
		assert.Contains(t, prompt, pauseReminderPrompt)
		assert.Contains(t, prompt, checkpointReminderPrompt())
		assert.Contains(t, prompt, humanPauseReminderPrompt())
		assert.Contains(t, prompt, "DEFERRED_WORK_MESSAGE")
		assert.Empty(t, gates.DrainDeferredInterjections(), "the nudge must drain deferred interjections")
		assert.Len(t, gates.PendingTurnInterjections(), 1, "pending turn interjections stay available for recovery")
	})

	t.Run("negotiation prompt stays concise and never mentions patches or locked tools", func(t *testing.T) {
		gates := NewGateController(GateControllerConfig{NegotiationOnly: true})
		prompt := outputTruncationContinuationPrompt(turnLoopParams{
			Gates:              gates,
			ProtocolReminder:   workNegotiationReminderPrompt(),
			NativeTerminalTool: ToolSofaQCRespondReview,
		})
		lower := strings.ToLower(prompt)
		assert.Contains(t, lower, "concise")
		assert.Contains(t, prompt, ToolSofaQCRespondReview)
		assert.NotContains(t, lower, "patch")
		assert.NotContains(t, lower, "locked")
		assert.NotContains(t, lower, "workspace")
		assert.NotContains(t, lower, "shell")
	})

	t.Run("arbitrator protocol reminder uses the negotiation path", func(t *testing.T) {
		prompt := outputTruncationContinuationPrompt(turnLoopParams{
			Gates:              NewGateController(GateControllerConfig{}),
			ProtocolReminder:   arbitratorProtocolReminderPrompt("expert1"),
			NativeTerminalTool: ArbitratorOpinionToolName,
		})
		lower := strings.ToLower(prompt)
		assert.Contains(t, lower, "concise")
		assert.Contains(t, prompt, ArbitratorOpinionToolName)
		assert.NotContains(t, lower, "patch")
	})

	t.Run("qc prompt uses read-only audit guidance", func(t *testing.T) {
		prompt := outputTruncationContinuationPrompt(turnLoopParams{
			Gates:              NewGateController(GateControllerConfig{SessionRole: "qc", PermissionMode: readOnlyPermissionMode}),
			IsQC:               true,
			NativeTerminalTool: ToolSofaQCSubmitVerdict,
		})
		lower := strings.ToLower(prompt)
		assert.Contains(t, lower, "read-only audit")
		assert.Contains(t, lower, "smaller steps")
		assert.Contains(t, prompt, ToolSofaQCSubmitVerdict)
		assert.NotContains(t, lower, "patch")
		assert.NotContains(t, lower, "full-file rewrites")
	})
}

func TestIssue100_SingleTruncationInSessionNudgeRecovery(t *testing.T) {
	ctx := context.Background()
	truncErr := issue100TruncationError("response incomplete: reason: max_tokens")
	sess := newIssue82Session("issue100-single")
	sess.turns = []issue82Turn{
		func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, truncErr
		},
		func(tctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error) {
			lower := strings.ToLower(prompt)
			assert.Contains(t, lower, "max_output_tokens")
			assert.Contains(t, lower, "smaller incremental steps")
			assert.Contains(t, lower, "current workspace state")
			out := issue82CallHost(t, tctx, s.cfg, "tc-complete", ToolSofaCompleteWork, map[string]any{"summary": "done"})
			require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
			return runtime.TurnSummary{TurnID: "turn-2", FinalContent: "done"}, nil
		},
	}
	opener := &issue82Opener{sessions: []*issue82Session{sess}}
	var events []runtime.Event

	res, err := RunWorkPhase(ctx, WorkSessionConfig{
		Opener:      opener,
		Prompt:      "ORIGINAL_TASK_ISSUE100",
		RetryPolicy: provider.RetryPolicy{ModelCallRetries: 3, ErrorMessageRegex: []string{"incomplete", "500"}},
		OnEvent:     func(ev runtime.Event) { events = append(events, ev) },
	})

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, "issue100-single", res.SessionID)
	assert.Len(t, opener.opened, 1, "in-session truncation nudge must not open a fresh session")
	assert.Equal(t, 2, sess.promptCount(), "one initial attempt plus exactly one nudge")
	assert.Equal(t, 1, sess.closes(), "session closes only at phase exit")

	warnings := issue82Warnings(events)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Text, "1/3")
	assert.Contains(t, warnings[0].Text, truncErr.Message)
	assert.Equal(t, truncErr.Error(), warnings[0].ErrorMessage)
}

func TestIssue100_ConsecutiveOutputTruncationsStopAtBound(t *testing.T) {
	truncErr := issue100TruncationError("max_output_tokens limit reached: incomplete")
	sess := newIssue82Session("issue100-consecutive-bound")
	for i := 0; i < 10; i++ {
		sess.turns = append(sess.turns, func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, truncErr
		})
	}
	opener := &issue82Opener{sessions: []*issue82Session{sess}}
	var events []runtime.Event

	_, err := RunWorkPhase(context.Background(), WorkSessionConfig{
		Opener:              opener,
		Prompt:              "persistent truncation",
		MaxProtocolAttempts: 100,
		MaxTurns:            10,
		OnEvent:             func(ev runtime.Event) { events = append(events, ev) },
	})

	require.Error(t, err)
	var harnessErr *runtime.HarnessError
	require.ErrorAs(t, err, &harnessErr)
	assert.Same(t, truncErr, harnessErr, "the original harness error must be surfaced")
	assert.Equal(t, 4, sess.promptCount(), "initial attempt plus three bounded nudges")
	warnings := issue82Warnings(events)
	require.Len(t, warnings, 3)
	assert.Contains(t, warnings[0].Text, "1/3")
	assert.Contains(t, warnings[1].Text, "2/3")
	assert.Contains(t, warnings[2].Text, "3/3")
}

func TestIssue100_PerPhaseOutputTruncationsStopAtBound(t *testing.T) {
	truncErr := issue100TruncationError("output token limit reached")
	sess := newIssue82Session("issue100-phase-bound")
	call := 0
	for i := 0; i < 8; i++ {
		sess.turns = append(sess.turns,
			func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
				call++
				return runtime.TurnSummary{}, truncErr
			},
			func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
				call++
				return runtime.TurnSummary{TurnID: "turn-ok", FinalContent: "made progress"}, nil
			},
		)
	}
	sess.turns = append(sess.turns, func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
		call++
		return runtime.TurnSummary{}, truncErr
	})
	opener := &issue82Opener{sessions: []*issue82Session{sess}}
	var events []runtime.Event

	_, err := RunWorkPhase(context.Background(), WorkSessionConfig{
		Opener:              opener,
		Prompt:              "interleaved truncations",
		MaxProtocolAttempts: 100,
		MaxTurns:            100,
		OnEvent:             func(ev runtime.Event) { events = append(events, ev) },
	})

	require.Error(t, err)
	var harnessErr *runtime.HarnessError
	require.ErrorAs(t, err, &harnessErr)
	assert.Same(t, truncErr, harnessErr)
	assert.Equal(t, 17, call, "eight alternating truncations are nudged, then the ninth stops")
	warnings := issue82Warnings(events)
	require.Len(t, warnings, 8)
	for _, warning := range warnings {
		assert.Contains(t, warning.Text, "1/3", "successful turns reset the consecutive counter")
	}
}

func TestIssue100_ConfigErrorMentioningMaxOutputTokensIsNotTruncated(t *testing.T) {
	configErr := &runtime.HarnessError{
		Category:       runtime.ErrorCategoryInternal,
		HTTPStatusCode: 400,
		Message:        "invalid value for max_output_tokens: must be greater than 0",
	}
	sess := newIssue82Session("issue100-config-error", func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
		return runtime.TurnSummary{}, configErr
	})
	opener := &issue82Opener{sessions: []*issue82Session{sess}}
	var events []runtime.Event

	_, err := RunWorkPhase(context.Background(), WorkSessionConfig{
		Opener:  opener,
		Prompt:  "config error",
		OnEvent: func(ev runtime.Event) { events = append(events, ev) },
	})

	require.ErrorIs(t, err, configErr)
	assert.Equal(t, 1, sess.promptCount(), "config errors must not be nudged or retried as truncation")
	assert.Len(t, opener.opened, 1)
	assert.Empty(t, issue82Warnings(events), "config errors must not emit truncation warnings")
}

func TestIssue100_TurnZeroTruncationPreservesPreTurnBoardMessageAcrossIssue82Recovery(t *testing.T) {
	ctx := context.Background()
	hooks := &issue82Hooks{}
	hooks.enqueue(HumanInterjection{ID: "ij-preturn", Message: "PRE_TURN_HUMAN_BOARD_MESSAGE"})

	truncErr := issue100TruncationError("response incomplete: max_output_tokens")
	poisoned := newIssue82Session("issue100-turnzero-poisoned")
	poisoned.turns = []issue82Turn{
		func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, truncErr
		},
		func(_ context.Context, _ *issue82Session, prompt string) (runtime.TurnSummary, error) {
			assert.Contains(t, prompt, "max_output_tokens")
			assert.NotContains(t, prompt, "PRE_TURN_HUMAN_BOARD_MESSAGE")
			return runtime.TurnSummary{}, issue82OrphanError(400, runtime.ErrorCategoryInternal)
		},
	}
	fresh := newIssue82Session("issue100-turnzero-fresh", func(tctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error) {
		assert.Contains(t, prompt, "ORIGINAL_TASK_ISSUE100")
		assert.Contains(t, prompt, "PRE_TURN_HUMAN_BOARD_MESSAGE")
		lower := strings.ToLower(prompt)
		assert.Contains(t, lower, "smaller incremental steps")
		return issue82CompleteWork(t, tctx, s)
	})
	opener := &issue82Opener{sessions: []*issue82Session{poisoned, fresh}}
	var events []runtime.Event

	res, err := RunWorkPhase(ctx, WorkSessionConfig{
		Opener:  opener,
		Prompt:  "ORIGINAL_TASK_ISSUE100",
		Hooks:   hooks,
		OnEvent: func(ev runtime.Event) { events = append(events, ev) },
	})

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, "issue100-turnzero-fresh", res.SessionID)
	require.Len(t, opener.opened, 2)
	assert.Empty(t, opener.opened[1].SessionID)
	assert.Empty(t, opener.opened[1].ResumeSessionID)
	assert.Equal(t, 2, poisoned.promptCount())
	assert.Equal(t, 1, fresh.promptCount())
	assert.Equal(t, []string{"acknowledged interjections"}, hooks.postCalls, "Gate 4 must observe the board reply")
	warnings := issue82Warnings(events)
	require.Len(t, warnings, 2, "one truncation warning and one Issue #82 recovery warning")
	assert.Contains(t, warnings[0].Text, "1/3")
	assert.Equal(t, truncErr.Error(), warnings[0].ErrorMessage)
}

func TestIssue100_TurnZeroRecoveryRebuildAddsActivePauseReminders(t *testing.T) {
	t.Parallel()

	gates := NewGateController(GateControllerConfig{PauseRequested: func() bool { return true }})
	gates.mu.Lock()
	gates.mustPauseForHuman = true
	gates.mu.Unlock()

	prompt := buildTurnZeroRecoveryPrompt("ORIGINAL_TASK + BOARD_MESSAGE", turnLoopParams{Gates: gates})
	assert.Contains(t, prompt, "ORIGINAL_TASK + BOARD_MESSAGE")
	assert.Contains(t, prompt, pauseReminderPrompt)
	assert.Contains(t, prompt, humanPauseReminderPrompt())
	lower := strings.ToLower(prompt)
	assert.Contains(t, lower, "smaller incremental steps")
}

func TestIssue100_ContextHandoffTakesPriorityOverTruncationNudge(t *testing.T) {
	ctx := context.Background()
	hooks := &handoffTestHooks{}
	probe := &handoffWorkspaceProbe{snapshot: WorkspaceSnapshot{
		DiffStat:      " M internal/foo.go | 2 +-\n",
		RecentCommits: "abc123 previous work",
		StatusShort:   " M internal/foo.go",
	}}
	truncErr := issue100TruncationError("max_output_tokens exceeded")
	sess1 := newHandoffTestSession("issue100-handoff-1", func(
		tctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		onEvent func(runtime.Event),
	) (runtime.TurnSummary, error) {
		onEvent(handoffPressureEvent(164000, 200000, 0.82))
		out, err := handoffInvokeHost(tctx, cfg, "ckpt-1", ToolSofaCheckpoint, map[string]any{
			"completed":  []string{"saved work"},
			"next_steps": []string{"continue in fresh session"},
		})
		require.NoError(t, err)
		require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
		return runtime.TurnSummary{}, truncErr
	})
	sess2 := newHandoffTestSession("issue100-handoff-2", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		_ func(runtime.Event),
	) (runtime.TurnSummary, error) {
		out, err := handoffInvokeHost(tctx, cfg, "complete-2", ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)
		require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
		return runtime.TurnSummary{TurnID: "handoff-2-turn", FinalContent: "done"}, nil
	})
	opener := &handoffTestOpener{
		caps: runtime.Capabilities{
			HarnessName:             "handoff-test",
			DenyFeedbackMode:        runtime.DenyFeedbackInline,
			SupportsPostToolContext: true,
		},
		sessions: []*handoffTestSession{sess1, sess2},
	}
	var events []runtime.Event

	res, err := RunWorkPhase(ctx, WorkSessionConfig{
		Opener:              opener,
		Prompt:              "ORIGINAL_HANDOFF_TASK_ISSUE100",
		WorkspaceProbe:      probe,
		Hooks:               hooks,
		SessionRole:         "worker",
		SessionCloseTimeout: time.Second,
		OnEvent:             func(ev runtime.Event) { events = append(events, ev) },
	})

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	require.Equal(t, 2, opener.openCount(), "handoff must rotate to a fresh session")
	assert.Equal(t, 1, sess1.turns(), "the full truncated session must not be nudged")
	assert.Equal(t, 1, sess2.turns())
	handoffPrompt := sess2.promptAt(0)
	assert.Contains(t, handoffPrompt, "[HARNESS CONTEXT HANDOFF]")
	assert.Contains(t, handoffPrompt, "ORIGINAL_HANDOFF_TASK_ISSUE100")
	assert.NotContains(t, handoffPrompt, "Avoid oversized patches")
	for _, warning := range issue82Warnings(events) {
		assert.NotContains(t, warning.Text, "1/3", "rotation replaces the truncation nudge")
	}
}

func TestIssue100_TruncationHandoffPriorityWithoutPreemptSignal(t *testing.T) {
	t.Parallel()

	gates := NewGateController(GateControllerConfig{SessionRole: "worker"})
	gates.governor.SetHandoffDraining(true)
	require.True(t, gates.governor.MarkHandoffCheckpointReady())
	require.Equal(t, TurnPreemptContextHandoff, gates.PendingTurnPreempt(),
		"checkpoint-ready handoff must be pending even when no preempt signal fired")

	truncErr := issue100TruncationError("max_output_tokens exceeded")
	fresh := newIssue82Session("issue100-handoff-unit-fresh")
	rotations := 0
	var events []runtime.Event
	params := turnLoopParams{
		Session: newIssue82Session("issue100-handoff-unit-old"),
		Gates:   gates,
		OnEvent: func(ev runtime.Event) { events = append(events, ev) },
		RotateForContextHandoff: func(context.Context) (runtime.Session, func(runtime.Event), string, error) {
			rotations++
			return fresh, nil, "[HARNESS CONTEXT HANDOFF]\ncontinue from the handoff checkpoint", nil
		},
	}
	counters := outputTruncationCounters{}

	nextPrompt, handled, err := handleOutputTruncationError(context.Background(), &params, 0, &counters, truncErr)

	require.NoError(t, err)
	require.True(t, handled)
	assert.Equal(t, 1, rotations, "pending handoff must rotate the session instead of nudging")
	assert.Contains(t, nextPrompt, "[HARNESS CONTEXT HANDOFF]")
	assert.Same(t, fresh, params.Session)
	assert.Zero(t, counters.consecutive, "rotation must not consume the truncation nudge budget")
	assert.Zero(t, counters.perPhase)
	assert.False(t, counters.turnZeroNudging)
	assert.Empty(t, issue82Warnings(events), "rotation must not emit a truncation nudge warning")
}

func TestIssue100_RunQCPhaseTruncationNudge(t *testing.T) {
	truncErr := issue100TruncationError("max_output_tokens: incomplete")
	sess := newIssue82Session("issue100-qc")
	sess.turns = []issue82Turn{
		func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, truncErr
		},
		func(tctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error) {
			lower := strings.ToLower(prompt)
			assert.Contains(t, lower, "read-only audit")
			assert.Contains(t, lower, "smaller steps")
			assert.Contains(t, prompt, ToolSofaQCSubmitVerdict)
			assert.NotContains(t, lower, "patch")
			assert.NotContains(t, lower, "full-file rewrites")
			out := issue82CallHost(t, tctx, s.cfg, "qc-verdict", ToolSofaQCSubmitVerdict, map[string]any{
				"decision": "pass",
				"summary":  "clean",
			})
			require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
			return runtime.TurnSummary{TurnID: "qc-turn-2", FinalContent: "done"}, nil
		},
	}
	opener := &issue82Opener{sessions: []*issue82Session{sess}}
	var events []runtime.Event

	res, err := RunQCPhase(context.Background(), QCSessionConfig{
		Opener:      opener,
		Prompt:      "audit the change",
		Criteria:    map[string]string{"tests": "all tests pass"},
		SessionRole: "qc",
		OnEvent:     func(ev runtime.Event) { events = append(events, ev) },
	})

	require.NoError(t, err)
	assert.Equal(t, "pass", res.Verdict.Decision)
	assert.Len(t, opener.opened, 1)
	assert.Equal(t, 2, sess.promptCount())
	warnings := issue82Warnings(events)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Text, "1/3")
	assert.Equal(t, truncErr.Error(), warnings[0].ErrorMessage)
}

func issue100ArbitratorOpinionCall(t *testing.T, ctx context.Context, cfg runtime.SessionConfig, callID string) runtime.ToolOutput {
	t.Helper()
	out := issue100InvokeHost(t, ctx, cfg, callID, ArbitratorOpinionToolName, map[string]any{
		"verdict": ArbitratorVerdictOverruleQC,
		"summary": "QC verdict was wrong",
		"evidence": []map[string]any{{
			"file":  "internal/foo.go",
			"line":  12,
			"quote": "verified behavior",
		}},
	})
	require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
	return out
}

func TestIssue100_RunArbitratorPhaseTruncationNudge(t *testing.T) {
	truncErr := issue100TruncationError("finish_reason: length")
	sess := newIssue82Session("issue100-arbitrator")
	sess.turns = []issue82Turn{
		func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, truncErr
		},
		func(tctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error) {
			lower := strings.ToLower(prompt)
			assert.Contains(t, lower, "concise")
			assert.Contains(t, prompt, ArbitratorOpinionToolName)
			assert.NotContains(t, lower, "patch")
			assert.NotContains(t, lower, "locked")
			issue100ArbitratorOpinionCall(t, tctx, s.cfg, "arb-opinion")
			return runtime.TurnSummary{TurnID: "arb-turn-2", FinalContent: "done"}, nil
		},
	}
	opener := &issue82Opener{sessions: []*issue82Session{sess}}
	var events []runtime.Event

	res, err := RunArbitratorPhase(context.Background(), ArbitratorSessionConfig{
		Opener:      opener,
		Prompt:      "arbitrate the dispute",
		Criteria:    map[string]string{"tests": "all tests pass"},
		ExpertRole:  "expert1",
		SessionRole: "expert1",
		OnEvent:     func(ev runtime.Event) { events = append(events, ev) },
	})

	require.NoError(t, err)
	assert.Equal(t, ArbitratorVerdictOverruleQC, res.Opinion.Verdict)
	assert.Equal(t, "issue100-arbitrator", res.SessionID)
	assert.Len(t, opener.opened, 1)
	assert.Equal(t, 2, sess.promptCount())
	warnings := issue82Warnings(events)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Text, "1/3")
	assert.Equal(t, truncErr.Error(), warnings[0].ErrorMessage)
}

func TestIssue100_RunArbitratorPhaseRecoversFreshSession(t *testing.T) {
	poisoned := newIssue82Session("issue100-arb-poisoned", func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
		return runtime.TurnSummary{}, issue82OrphanError(400, runtime.ErrorCategoryInternal)
	})
	fresh := newIssue82Session("issue100-arb-fresh", func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
		issue100ArbitratorOpinionCall(t, tctx, s.cfg, "arb-opinion-fresh")
		return runtime.TurnSummary{TurnID: "arb-fresh-turn", FinalContent: "done"}, nil
	})
	opener := &issue82Opener{sessions: []*issue82Session{poisoned, fresh}}
	var openedIDs []string

	res, err := RunArbitratorPhase(context.Background(), ArbitratorSessionConfig{
		Opener:      opener,
		Prompt:      "recover arbitration",
		Criteria:    map[string]string{"tests": "all tests pass"},
		ExpertRole:  "expert2",
		SessionRole: "expert2",
		OnSessionOpened: func(sessionID string, _ runtime.Capabilities) {
			openedIDs = append(openedIDs, sessionID)
		},
	})

	require.NoError(t, err)
	assert.Equal(t, ArbitratorVerdictOverruleQC, res.Opinion.Verdict)
	assert.Equal(t, "issue100-arb-fresh", res.SessionID)
	require.Len(t, opener.opened, 2, "Issue #82 recovery must open a fresh arbitrator session")
	assert.Empty(t, opener.opened[1].SessionID)
	assert.Empty(t, opener.opened[1].ResumeSessionID)
	assert.Contains(t, opener.opened[1].SystemPrompt, "Corrupted Session Handoff")
	assert.Equal(t, []string{"issue100-arb-poisoned", "issue100-arb-fresh"}, openedIDs)
}

func TestIssue100_RunWorkNegotiationTurnTruncationNudge(t *testing.T) {
	truncErr := issue100TruncationError("stop_reason_max_tokens")
	ledger := &qcListIssuesFakeLedger{
		open: []QCIssue{{ID: "QC-001", Severity: QCSeverityBlocker}},
	}
	sess := newIssue82Session("issue100-negotiation")
	sess.turns = []issue82Turn{
		func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, truncErr
		},
		func(tctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error) {
			lower := strings.ToLower(prompt)
			assert.Contains(t, lower, "concise")
			assert.Contains(t, prompt, ToolSofaQCRespondReview)
			assert.NotContains(t, lower, "patch")
			assert.NotContains(t, lower, "locked")
			assert.NotContains(t, lower, "workspace")
			out := issue82CallHost(t, tctx, s.cfg, "respond-review", ToolSofaQCRespondReview, map[string]any{
				"decisions": []map[string]any{{
					"issue_id":  "QC-001",
					"action":    "accept",
					"rationale": "addressed in workspace",
				}},
			})
			require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
			return runtime.TurnSummary{TurnID: "neg-turn-2", FinalContent: "done"}, nil
		},
	}
	opener := &issue82Opener{sessions: []*issue82Session{sess}}
	var events []runtime.Event

	res, err := RunWorkNegotiationTurn(context.Background(), WorkNegotiationConfig{
		Opener:           opener,
		Prompt:           "respond to review",
		Ledger:           ledger,
		PendingIssueIDs:  []string{"QC-001"},
		NegotiationRound: 1,
		OnEvent:          func(ev runtime.Event) { events = append(events, ev) },
	})

	require.NoError(t, err)
	assert.Equal(t, []string{"QC-001"}, res.AcceptedIDs)
	assert.Equal(t, "issue100-negotiation", res.SessionID)
	assert.Len(t, opener.opened, 1)
	assert.Equal(t, 2, sess.promptCount())
	warnings := issue82Warnings(events)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Text, "1/3")
	assert.Equal(t, truncErr.Error(), warnings[0].ErrorMessage)
}

func issue100CompleteWork(t *testing.T, ctx context.Context, s *issue82Session, callID string) (runtime.TurnSummary, error) {
	t.Helper()
	out := issue82CallHost(t, ctx, s.cfg, callID, ToolSofaCompleteWork, map[string]any{"summary": "done"})
	require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
	return runtime.TurnSummary{TurnID: callID + "-turn", FinalContent: "done"}, nil
}

func TestIssue100_IncompleteResponseVariantsNudgeRecovery(t *testing.T) {
	cases := []struct {
		name    string
		message string
	}{
		{name: "wrapped_incomplete_max_tokens", message: "Incomplete response returned (max_tokens)"},
		{name: "wrapped_incomplete_length", message: "Incomplete response returned (length)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			truncErr := issue100HarnessError(0, tc.message)
			sess := newIssue82Session("issue100-incomplete")
			sess.turns = []issue82Turn{
				func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
					return runtime.TurnSummary{}, truncErr
				},
				func(tctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error) {
					assert.Contains(t, strings.ToLower(prompt), "current workspace state")
					return issue100CompleteWork(t, tctx, s, "tc-complete")
				},
			}
			opener := &issue82Opener{sessions: []*issue82Session{sess}}
			var events []runtime.Event

			res, err := RunWorkPhase(context.Background(), WorkSessionConfig{
				Opener:      opener,
				Prompt:      "ORIGINAL_TASK",
				RetryPolicy: issue100RetryPolicy(),
				OnEvent:     func(ev runtime.Event) { events = append(events, ev) },
			})

			require.NoError(t, err)
			assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
			assert.Len(t, opener.opened, 1)
			assert.Equal(t, 2, sess.promptCount())
			warnings := issue82Warnings(events)
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0].Text, "1/3")
			assert.Contains(t, warnings[0].Text, truncErr.Message)
			assert.Equal(t, truncErr.Error(), warnings[0].ErrorMessage)
		})
	}
}

func TestIssue100_IncompleteResponseInputContextLengthIsNotTruncation(t *testing.T) {
	contextErr := issue100HarnessError(0, "Incomplete response returned: input context length exceeded")
	sess := newIssue82Session("issue100-incomplete-context", func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
		return runtime.TurnSummary{}, contextErr
	})
	opener := &issue82Opener{sessions: []*issue82Session{sess}}
	var events []runtime.Event

	_, err := RunWorkPhase(context.Background(), WorkSessionConfig{
		Opener:      opener,
		Prompt:      "ORIGINAL_TASK",
		RetryPolicy: issue100RetryPolicy(),
		OnEvent:     func(ev runtime.Event) { events = append(events, ev) },
	})

	require.ErrorIs(t, err, contextErr)
	assert.Len(t, opener.opened, 1)
	assert.Equal(t, 1, sess.promptCount())
	assert.Empty(t, issue82Warnings(events))
}

func TestIssue100_HTTP400ConfigDiagnosticsAreNotTruncation(t *testing.T) {
	cases := []struct {
		name    string
		message string
	}{
		{name: "config_400_numeric_range", message: "Invalid 'max_output_tokens': integer is below the minimum limit of 16"},
		{name: "config_400_provider_maximum", message: "Parameter 'max_output_tokens' exceeds the model's allowed output token limit of 32768"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			configErr := issue100HarnessError(400, tc.message)
			sess := newIssue82Session("issue100-config-400")
			sess.turns = []issue82Turn{
				func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
					return runtime.TurnSummary{}, configErr
				},
				func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
					return issue100CompleteWork(t, tctx, s, "tc-complete")
				},
			}
			opener := &issue82Opener{sessions: []*issue82Session{sess}}
			var events []runtime.Event

			_, err := RunWorkPhase(context.Background(), WorkSessionConfig{
				Opener:      opener,
				Prompt:      "ORIGINAL_TASK",
				RetryPolicy: issue100RetryPolicy(),
				OnEvent:     func(ev runtime.Event) { events = append(events, ev) },
			})

			require.ErrorIs(t, err, configErr)
			assert.Len(t, opener.opened, 1)
			assert.Equal(t, 1, sess.promptCount())
			assert.Empty(t, issue82Warnings(events))
		})
	}
}

func TestIssue100_HTTP400IncompleteResponseStillNudges(t *testing.T) {
	truncErr := issue100HarnessError(400, "Incomplete response returned, reason: max_output_tokens")
	sess := newIssue82Session("issue100-http400-positive")
	sess.turns = []issue82Turn{
		func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, truncErr
		},
		func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
			return issue100CompleteWork(t, tctx, s, "tc-complete")
		},
	}
	opener := &issue82Opener{sessions: []*issue82Session{sess}}
	var events []runtime.Event

	res, err := RunWorkPhase(context.Background(), WorkSessionConfig{
		Opener:      opener,
		Prompt:      "ORIGINAL_TASK",
		RetryPolicy: issue100RetryPolicy(),
		OnEvent:     func(ev runtime.Event) { events = append(events, ev) },
	})

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.Len(t, opener.opened, 1)
	assert.Equal(t, 2, sess.promptCount())
	warnings := issue82Warnings(events)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Text, "1/3")
}

func TestIssue100_ReasonKeyRequiresFieldBoundary(t *testing.T) {
	t.Run("similarly_named_reason_key_negative_control", func(t *testing.T) {
		contextErr := issue100HarnessError(0, `Input context length exceeded; {"previous_finish_reason":"length"}`)
		sess := newIssue82Session("issue100-reason-key-negative")
		sess.turns = []issue82Turn{
			func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
				return runtime.TurnSummary{}, contextErr
			},
			func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
				return issue100CompleteWork(t, tctx, s, "tc-complete")
			},
		}
		opener := &issue82Opener{sessions: []*issue82Session{sess}}
		var events []runtime.Event

		_, err := RunWorkPhase(context.Background(), WorkSessionConfig{
			Opener:      opener,
			Prompt:      "ORIGINAL_TASK",
			RetryPolicy: issue100RetryPolicy(),
			OnEvent:     func(ev runtime.Event) { events = append(events, ev) },
		})

		require.ErrorIs(t, err, contextErr)
		assert.Len(t, opener.opened, 1)
		assert.Equal(t, 1, sess.promptCount())
		assert.Empty(t, issue82Warnings(events))
	})

	t.Run("finish_reason_length_json_positive_control", func(t *testing.T) {
		truncErr := issue100HarnessError(0, `{"finish_reason" : "length"}`)
		sess := newIssue82Session("issue100-reason-key-positive")
		sess.turns = []issue82Turn{
			func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
				return runtime.TurnSummary{}, truncErr
			},
			func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
				return issue100CompleteWork(t, tctx, s, "tc-complete")
			},
		}
		opener := &issue82Opener{sessions: []*issue82Session{sess}}
		var events []runtime.Event

		res, err := RunWorkPhase(context.Background(), WorkSessionConfig{
			Opener:      opener,
			Prompt:      "ORIGINAL_TASK",
			RetryPolicy: issue100RetryPolicy(),
			OnEvent:     func(ev runtime.Event) { events = append(events, ev) },
		})

		require.NoError(t, err)
		assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
		assert.Len(t, opener.opened, 1)
		assert.Equal(t, 2, sess.promptCount())
		warnings := issue82Warnings(events)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Text, "1/3")
	})
}

func TestIssue100_Round2MatcherRecovery(t *testing.T) {
	cases := []struct {
		name       string
		status     int32
		message    string
		truncation bool
	}{
		{
			name:       "punctuated_reason_key_suffix",
			status:     0,
			message:    `Input context length exceeded; {"previous.finish_reason":"length"}`,
			truncation: false,
		},
		{
			name:       "underscore_reason_key_suffix",
			status:     0,
			message:    `Input context length exceeded; {"previous_finish_reason":"length"}`,
			truncation: false,
		},
		{
			name:       "length_prefix_in_input_context_prose",
			status:     0,
			message:    "Incomplete response returned: length of input context exceeds the context window",
			truncation: false,
		},
		{
			name:       "input_context_length_exceeded",
			status:     0,
			message:    "Incomplete response returned: input context length exceeded",
			truncation: false,
		},
		{
			name:       "config_400_numeric_range",
			status:     400,
			message:    "Invalid 'max_output_tokens': integer is below the minimum limit of 16",
			truncation: false,
		},
		{
			name:       "config_400_provider_maximum",
			status:     400,
			message:    "Parameter 'max_output_tokens' exceeds the model's allowed output token limit of 32768",
			truncation: false,
		},
		{
			name:       "truncation_with_invalid_patch_stderr",
			status:     0,
			message:    "Incomplete response returned, reason: max_output_tokens; captured tool stderr: invalid patch: hunk at line 17",
			truncation: true,
		},
		{
			name:       "json_finish_reason_length",
			status:     0,
			message:    ` {"finish_reason" : "length"}`,
			truncation: true,
		},
		{
			name:       "wrapped_incomplete_max_tokens",
			status:     0,
			message:    "Incomplete response returned (max_tokens)",
			truncation: true,
		},
		{
			name:       "wrapped_incomplete_length",
			status:     0,
			message:    "Incomplete response returned (length)",
			truncation: true,
		},
		{
			name:       "http400_incomplete_max_output_tokens",
			status:     400,
			message:    "Incomplete response returned, reason: max_output_tokens",
			truncation: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := issue100HarnessError(tc.status, tc.message)
			sess := newIssue82Session("issue100-round2-" + tc.name)
			sess.turns = []issue82Turn{
				func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
					return runtime.TurnSummary{}, original
				},
				func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
					return issue100CompleteWork(t, tctx, s, "tc-complete")
				},
			}
			opener := &issue82Opener{sessions: []*issue82Session{sess}}
			var events []runtime.Event
			backoffs := 0
			policy := issue100RetryPolicy()
			policy.Interval = time.Millisecond

			res, err := RunWorkPhase(context.Background(), WorkSessionConfig{
				Opener:      opener,
				Prompt:      "ORIGINAL_TASK",
				RetryPolicy: policy,
				Sleep: func(context.Context, time.Duration) error {
					backoffs++
					return nil
				},
				OnEvent: func(ev runtime.Event) { events = append(events, ev) },
			})

			if !tc.truncation {
				require.ErrorIs(t, err, original)
				assert.Len(t, opener.opened, 1)
				assert.Equal(t, 1, sess.promptCount())
				assert.Empty(t, issue82Warnings(events))
				assert.Zero(t, backoffs)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
			assert.Len(t, opener.opened, 1)
			assert.Equal(t, 2, sess.promptCount())
			secondPrompt := sess.promptAt(1)
			assert.Contains(t, secondPrompt, "Avoid oversized patches")
			assert.Contains(t, secondPrompt, "current workspace state")
			assert.NotContains(t, secondPrompt, "ORIGINAL_TASK")
			warnings := issue82Warnings(events)
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0].Text, "1/3")
			assert.Equal(t, original.Error(), warnings[0].ErrorMessage)
			assert.Zero(t, backoffs)
		})
	}
}

func TestIssue100_Round3MatcherRecovery(t *testing.T) {
	cases := []struct {
		name       string
		status     int32
		message    string
		truncation bool
	}{
		{
			name:       "finish_reason_before_metadata_line",
			status:     0,
			message:    "finish_reason: length\nrequest_id: req_qc100",
			truncation: true,
		},
		{
			name:       "stop_reason_before_metadata_line",
			status:     0,
			message:    "stop_reason: max_tokens\r\nrequest_id: req_qc100",
			truncation: true,
		},
		{
			name:       "finish_reason_before_annotation",
			status:     0,
			message:    "finish_reason: length (completion token cap reached)",
			truncation: true,
		},
		{
			name:       "real_truncation_with_invalid_response_wrapper",
			status:     0,
			message:    "Invalid response: Incomplete response returned, reason: max_output_tokens",
			truncation: true,
		},
		{
			name:       "structured_reason_after_captured_output_mention",
			status:     0,
			message:    `{"message":"captured tool stdout was empty","finish_reason":"length"}`,
			truncation: true,
		},
		{
			name:       "punctuated_reason_key_suffix",
			status:     0,
			message:    `Input context length exceeded; {"previous.finish_reason":"length"}`,
			truncation: false,
		},
		{
			name:       "underscore_reason_key_suffix",
			status:     0,
			message:    `Input context length exceeded; {"previous_finish_reason":"length"}`,
			truncation: false,
		},
		{
			name:       "input_context_length_exceeded",
			status:     0,
			message:    "Incomplete response returned: input context length exceeded",
			truncation: false,
		},
		{
			name:       "length_prefix_in_input_context_prose",
			status:     0,
			message:    "Incomplete response returned: length of input context exceeds the context window",
			truncation: false,
		},
		{
			name:       "config_400_numeric_range",
			status:     400,
			message:    "Invalid 'max_output_tokens': integer is below the minimum limit of 16",
			truncation: false,
		},
		{
			name:       "config_400_provider_maximum",
			status:     400,
			message:    "Parameter 'max_output_tokens' exceeds the model's allowed output token limit of 32768",
			truncation: false,
		},
		{
			name:       "truncation_with_invalid_patch_stderr",
			status:     0,
			message:    "Incomplete response returned, reason: max_output_tokens; captured tool stderr: invalid patch: hunk at line 17",
			truncation: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := issue100HarnessError(tc.status, tc.message)
			old := newIssue82Session("issue100-round3-old-" + tc.name)
			old.turns = []issue82Turn{
				func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
					return runtime.TurnSummary{}, original
				},
				func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
					return issue100CompleteWork(t, tctx, s, "tc-complete")
				},
			}
			spare := newIssue82Session("issue100-round3-spare-" + tc.name)
			opener := &issue82Opener{sessions: []*issue82Session{old, spare}}
			var events []runtime.Event
			backoffs := 0
			policy := issue100RetryPolicy()
			policy.Interval = time.Millisecond

			res, err := RunWorkPhase(context.Background(), WorkSessionConfig{
				Opener:      opener,
				Prompt:      "ORIGINAL_TASK",
				RetryPolicy: policy,
				Sleep: func(context.Context, time.Duration) error {
					backoffs++
					return nil
				},
				OnEvent: func(ev runtime.Event) { events = append(events, ev) },
			})

			if !tc.truncation {
				require.ErrorIs(t, err, original)
				assert.Len(t, opener.opened, 1)
				assert.Equal(t, 1, old.promptCount())
				assert.Zero(t, spare.promptCount())
				assert.Empty(t, issue82Warnings(events))
				assert.Zero(t, backoffs)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
			assert.Len(t, opener.opened, 1)
			assert.Equal(t, 2, old.promptCount())
			assert.Zero(t, spare.promptCount())
			secondPrompt := old.promptAt(1)
			assert.Contains(t, secondPrompt, "Avoid oversized patches")
			assert.Contains(t, secondPrompt, "current workspace state")
			assert.NotContains(t, secondPrompt, "ORIGINAL_TASK")
			warnings := issue82Warnings(events)
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0].Text, "1/3")
			assert.Equal(t, original.Error(), warnings[0].ErrorMessage)
			assert.Zero(t, backoffs)
		})
	}
}

func TestIssue100_TruncationWithTransportWordsAvoidsReopen(t *testing.T) {
	truncErr := issue100HarnessError(500, "Incomplete response returned, reason: max_output_tokens; captured tool stderr: broken pipe")
	old := newIssue82Session("issue100-transport-words-old")
	old.turns = []issue82Turn{
		func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, truncErr
		},
		func(tctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error) {
			assert.Contains(t, prompt, "Avoid oversized patches")
			return issue100CompleteWork(t, tctx, s, "tc-complete")
		},
	}
	reopened := newIssue82Session("issue100-transport-words-reopened", func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
		return issue100CompleteWork(t, tctx, s, "tc-reopened")
	})
	opener := &issue82Opener{sessions: []*issue82Session{old, reopened}}
	var events []runtime.Event

	res, err := RunWorkPhase(context.Background(), WorkSessionConfig{
		Opener:      opener,
		Prompt:      "ORIGINAL_TASK",
		RetryPolicy: issue100RetryPolicy(),
		OnEvent:     func(ev runtime.Event) { events = append(events, ev) },
	})

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.Len(t, opener.opened, 1)
	assert.Equal(t, 2, old.promptCount())
	assert.Equal(t, 0, reopened.promptCount())
	assert.Contains(t, old.promptAt(1), "Avoid oversized patches")
	warnings := issue82Warnings(events)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Text, "1/3")
	assert.NotContains(t, warnings[0].Text, "harness transport disconnected")
}

func TestIssue100_TruncationAfterTransportReopenUsesActiveSession(t *testing.T) {
	closedErr := errors.New("RunTurn called on closed original session")
	old := newIssue82Session("issue100-reopen-old")
	old.turns = []issue82Turn{
		func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, io.ErrUnexpectedEOF
		},
		func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, closedErr
		},
	}
	truncErr := issue100HarnessError(500, "Incomplete response returned, reason: max_output_tokens")
	reopened := newIssue82Session("issue100-reopen-new")
	reopened.turns = []issue82Turn{
		func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, truncErr
		},
		func(tctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error) {
			assert.Contains(t, prompt, "Avoid oversized patches")
			return issue100CompleteWork(t, tctx, s, "tc-reopened")
		},
	}
	opener := &issue82Opener{sessions: []*issue82Session{old, reopened}}
	var events []runtime.Event

	res, err := RunWorkPhase(context.Background(), WorkSessionConfig{
		Opener:      opener,
		Prompt:      "ORIGINAL_TASK",
		RetryPolicy: issue100RetryPolicy(),
		OnEvent:     func(ev runtime.Event) { events = append(events, ev) },
	})

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	require.Len(t, opener.opened, 2)
	assert.Equal(t, "issue100-reopen-old", opener.opened[1].ResumeSessionID)
	assert.Equal(t, 1, old.promptCount())
	assert.Equal(t, 2, reopened.promptCount())
	assert.Contains(t, reopened.promptAt(1), "Avoid oversized patches")
	warnings := issue82Warnings(events)
	require.Len(t, warnings, 2)
	assert.Contains(t, warnings[0].Text, "harness transport disconnected")
	assert.Contains(t, warnings[1].Text, "1/3")
	assert.Equal(t, truncErr.Error(), warnings[1].ErrorMessage)
}

func TestIssue100_OrdinaryTransportReopenWithoutTruncation(t *testing.T) {
	old := newIssue82Session("issue100-ordinary-old", func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
		return runtime.TurnSummary{}, io.ErrUnexpectedEOF
	})
	reopened := newIssue82Session("issue100-ordinary-new", func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
		return issue100CompleteWork(t, tctx, s, "tc-reopened")
	})
	opener := &issue82Opener{sessions: []*issue82Session{old, reopened}}
	var events []runtime.Event

	res, err := RunWorkPhase(context.Background(), WorkSessionConfig{
		Opener:      opener,
		Prompt:      "ORIGINAL_TASK",
		RetryPolicy: issue100RetryPolicy(),
		OnEvent:     func(ev runtime.Event) { events = append(events, ev) },
	})

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	require.Len(t, opener.opened, 2)
	assert.Equal(t, "issue100-ordinary-old", opener.opened[1].ResumeSessionID)
	assert.Equal(t, 1, old.promptCount())
	assert.Equal(t, 1, reopened.promptCount())
	warnings := issue82Warnings(events)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Text, "harness transport disconnected")
}
