package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
	turngatedomain "github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type issue100Turn func(context.Context, *issue100Session, string, func(runtime.Event)) (runtime.TurnSummary, error)

type issue100Session struct {
	id    string
	turns []issue100Turn

	mu         sync.Mutex
	cfg        runtime.SessionConfig
	prompts    []string
	turnIdx    int
	closeCount int
}

func newIssue100Session(id string, turns ...issue100Turn) *issue100Session {
	return &issue100Session{id: id, turns: turns}
}

func (s *issue100Session) ID() string { return s.id }

func (s *issue100Session) RunTurn(ctx context.Context, prompt string, onEvent func(runtime.Event)) (runtime.TurnSummary, error) {
	s.mu.Lock()
	idx := s.turnIdx
	s.turnIdx++
	s.prompts = append(s.prompts, prompt)
	s.mu.Unlock()
	if idx < len(s.turns) {
		return s.turns[idx](ctx, s, prompt, onEvent)
	}
	return runtime.TurnSummary{TurnID: fmt.Sprintf("%s-turn-%d", s.id, idx+1), FinalContent: "done"}, nil
}

func (s *issue100Session) Abort(context.Context) error  { return nil }
func (s *issue100Session) Resume(context.Context) error { return nil }
func (s *issue100Session) Flush(context.Context) error  { return nil }

func (s *issue100Session) ReadMCPResource(context.Context, string, string) ([]runtime.MCPResourceContent, error) {
	return nil, nil
}

func (s *issue100Session) Close(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeCount++
	return nil
}

func (s *issue100Session) promptCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.prompts)
}

func (s *issue100Session) closes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeCount
}

type issue100Opener struct {
	mu       sync.Mutex
	sessions []*issue100Session
	opened   []runtime.SessionConfig
	attempts int
}

func (o *issue100Opener) Capabilities(context.Context) (runtime.Capabilities, error) {
	return withV2TestCapabilities(runtime.Capabilities{HarnessName: "issue100"}), nil
}

func (o *issue100Opener) Open(_ context.Context, cfg runtime.SessionConfig) (runtime.Session, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	attempt := o.attempts
	o.attempts++
	o.opened = append(o.opened, cfg)
	if attempt >= len(o.sessions) {
		return nil, fmt.Errorf("unexpected Open attempt %d", attempt+1)
	}
	sess := o.sessions[attempt]
	sess.mu.Lock()
	sess.cfg = cfg
	sess.mu.Unlock()
	return sess, nil
}

type issue100Hooks struct {
	mu        sync.Mutex
	batches   [][]HumanInterjection
	drained   []HumanInterjection
	postCalls []string
}

func (h *issue100Hooks) enqueue(items ...HumanInterjection) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.batches = append(h.batches, append([]HumanInterjection(nil), items...))
}

func (h *issue100Hooks) DrainInterjections(context.Context) ([]HumanInterjection, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.batches) == 0 {
		return nil, nil
	}
	next := h.batches[0]
	h.batches = h.batches[1:]
	h.drained = append(h.drained, next...)
	return append([]HumanInterjection(nil), next...), nil
}

func (h *issue100Hooks) OnCheckpointRequested(context.Context, DiaryInput) error { return nil }

func (h *issue100Hooks) ValidateWorkspaceForHandoff(context.Context) ([]string, error) {
	return nil, nil
}

func (h *issue100Hooks) PostBoardMessage(_ context.Context, message string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.postCalls = append(h.postCalls, message)
	return nil
}

func issue100HarnessError(status int32, category runtime.ErrorCategory, message string) *runtime.HarnessError {
	return &runtime.HarnessError{Category: category, HTTPStatusCode: status, Message: message}
}

func issue100TruncationError() *runtime.HarnessError {
	return issue100HarnessError(500, runtime.ErrorCategoryInternal, "Incomplete response returned, reason: max_output_tokens")
}

func issue100OrphanError() *runtime.HarnessError {
	return issue100HarnessError(400, runtime.ErrorCategoryInternal, "No tool output found for tool call call_issue100")
}

func issue100PreTool(ctx context.Context, cfg runtime.SessionConfig, callID, toolName string) (runtime.PreToolUseOutput, error) {
	return cfg.PreToolUseHook(ctx, runtime.PreToolUseInput{
		HookCallID:    "hook-pre-" + callID,
		ToolCallID:    callID,
		ToolName:      toolName,
		ArgumentsJSON: []byte(`{}`),
	})
}

func issue100PostTool(ctx context.Context, cfg runtime.SessionConfig, callID, toolName string) error {
	return cfg.PostToolUseHook(ctx, runtime.PostToolUseInput{
		HookCallID: "hook-post-" + callID,
		ToolCallID: callID,
		ToolName:   toolName,
		Succeeded:  true,
	})
}

func issue100CallHost(t *testing.T, ctx context.Context, cfg runtime.SessionConfig, callID, toolName string, args any) runtime.ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	handler, ok := cfg.ToolHandlers[toolName]
	require.True(t, ok, "host tool %q must be mounted", toolName)
	out, err := handler(ctx, runtime.ToolInvocation{ToolCallID: callID, ToolName: toolName, ArgumentsJSON: raw})
	require.NoError(t, err)
	return out
}

func issue100CompleteWork(t *testing.T, ctx context.Context, cfg runtime.SessionConfig) (runtime.TurnSummary, error) {
	t.Helper()
	completed := issue100CallHost(t, ctx, cfg, "tc-complete", DefaultProtocolToolNames().Complete, map[string]any{
		"summary": "completed after issue 100 recovery",
	})
	require.Equal(t, runtime.HostToolResultSuccess, completed.ResultType, completed.TextResultForLLM)
	return runtime.TurnSummary{TurnID: "issue100-complete", FinalContent: "completed"}, nil
}

func issue100Warnings(events []runtime.Event) []runtime.Event {
	var out []runtime.Event
	for _, ev := range events {
		if ev.Kind == runtime.EventSessionWarning {
			out = append(out, ev)
		}
	}
	return out
}

func TestIssue100_OutputTruncationMatcher(t *testing.T) {
	t.Parallel()

	accepted := []string{
		"Incomplete response returned, reason: max_output_tokens",
		"response truncated: max_output_tokens exceeded",
		"model hit max_output_tokens limit",
		"max_output_tokens stopped generation",
		"output token limit reached",
		"the provider returned output tokens limit",
		"reason: max_tokens",
		"stop_reason: max_tokens",
		"finish_reason: max_tokens",
		"finish_reason: length",
		`{"finish_reason": "length"}`,
		`{"finish_reason" : "length"}`,
		`{"stop_reason" : "max_tokens"}`,
		`{'reason':'max_tokens'}`,
		"Incomplete response returned with max_tokens reached",
		"finish_reason_max_tokens",
		"stop_reason_max_tokens",
	}
	for _, message := range accepted {
		t.Run("accepted/"+message, func(t *testing.T) {
			t.Parallel()
			assert.True(t, isOutputTruncatedMessage(message), "message must be recognized as output truncation")
		})
	}

	rejected := []string{
		"unsupported parameter: max_output_tokens",
		"Invalid value for 'max_output_tokens': must be a positive integer",
		"max_output_tokens must be between 1 and 4096",
		"unknown parameter max_output_tokens",
		"unrecognized field max_output_tokens_limit",
		"unsupported parameter max_output_tokens: reason: max_tokens",
		"Invalid value for max_output_tokens: response truncated",
		"context window exceeded",
		"max_tokens exceeded context length",
		"max_output_tokens",
	}
	for _, message := range rejected {
		t.Run("rejected/"+message, func(t *testing.T) {
			t.Parallel()
			assert.False(t, isOutputTruncatedMessage(message), "parameter/config errors must never match output truncation")
		})
	}

	truncErr := issue100TruncationError()
	truncUnspecified := issue100HarnessError(0, runtime.ErrorCategoryUnspecified, "reason: max_tokens")
	wrapped := fmt.Errorf("turn failed: %w", truncErr)
	assert.True(t, isOutputTruncatedError(truncErr))
	assert.True(t, isOutputTruncatedError(truncUnspecified))
	assert.True(t, isOutputTruncatedError(wrapped))
	assert.False(t, isOutputTruncatedError(nil))
	assert.False(t, isOutputTruncatedError(errors.New("Incomplete response returned, reason: max_output_tokens")))
	assert.False(t, isOutputTruncatedError(issue100HarnessError(500, runtime.ErrorCategoryTransient, truncErr.Message)))
	assert.False(t, isOutputTruncatedError(issue100HarnessError(500, runtime.ErrorCategoryContextLimit, truncErr.Message)))
	assert.False(t, isOutputTruncatedError(issue100HarnessError(500, runtime.ErrorCategoryInternal, "context window exceeded")))
}

func TestIssue100_RetryExecutorNeverRetriesOutputTruncation(t *testing.T) {
	t.Parallel()

	exec, err := NewRetryExecutor(provider.RetryPolicy{
		ModelCallRetries:  3,
		ErrorMessageRegex: []string{"incomplete", "500"},
	})
	require.NoError(t, err)

	truncationErrors := []error{
		issue100TruncationError(),
		issue100HarnessError(0, runtime.ErrorCategoryUnspecified, "stop_reason: max_tokens"),
	}
	for _, truncErr := range truncationErrors {
		assert.False(t, exec.isModelCallRetryable(truncErr), "output truncation must never be blind-retried: %v", truncErr)
	}
	assert.True(t, exec.isModelCallRetryable(errors.New("incomplete transport envelope")), "non-truncation regex matches must still retry")
	assert.True(t, exec.isModelCallRetryable(issue100HarnessError(500, runtime.ErrorCategoryInternal, "upstream 500")), "non-truncation 500 regex matches must still retry")
}

func TestIssue100_SingleTruncationRecoversInSession(t *testing.T) {
	ctx := context.Background()
	sess := newIssue100Session("issue100-single")
	sess.turns = []issue100Turn{
		func(context.Context, *issue100Session, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, issue100TruncationError()
		},
		func(tctx context.Context, s *issue100Session, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			assert.Contains(t, prompt, "oversized patches")
			assert.Contains(t, prompt, "full-file rewrites")
			assert.Contains(t, prompt, "smaller incremental steps")
			assert.Contains(t, prompt, "current workspace state")
			return issue100CompleteWork(t, tctx, s.cfg)
		},
	}
	opener := &issue100Opener{sessions: []*issue100Session{sess}}
	var events []runtime.Event

	res, err := RunGenericPhase(ctx, GenericPhaseConfig{
		EnableRecovery:     true,
		BuildProtocolTools: genericRecoveryTestTools,
		Opener:             opener,
		Prompt:             "continue the fix",
		Hooks:              &issue100Hooks{},
		SessionRole:        "work",
		Round:              1,
		Model:              "issue100-model",
		OnEvent:            func(ev runtime.Event) { events = append(events, ev) },
	})

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, "issue100-single", res.SessionID)
	assert.Len(t, opener.opened, 1, "in-session nudge must not reopen the session")
	assert.Equal(t, 2, sess.promptCount())
	assert.Equal(t, 1, sess.closes(), "session must close once at phase end, not on truncation")

	warnings := issue100Warnings(events)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Text, "1/3")
	assert.Contains(t, warnings[0].Text, "max_output_tokens")
	assert.Contains(t, warnings[0].ErrorMessage, "max_output_tokens")
	assert.Equal(t, "work", warnings[0].SessionRole)
	assert.Equal(t, 1, warnings[0].Round)
	assert.Equal(t, "issue100-model", warnings[0].Model)
	assert.Equal(t, "issue100-single", warnings[0].SessionID)
}

func TestIssue100_ConsecutiveTruncationBoundSurfacesOriginalError(t *testing.T) {
	ctx := context.Background()
	errs := make([]*runtime.HarnessError, maxConsecutiveOutputTruncations+1)
	turns := make([]issue100Turn, 0, len(errs))
	for i := range errs {
		attempt := i + 1
		turns = append(turns, func(context.Context, *issue100Session, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			errs[i] = issue100HarnessError(500, runtime.ErrorCategoryInternal,
				fmt.Sprintf("Incomplete response returned, reason: max_output_tokens (attempt %d)", attempt))
			return runtime.TurnSummary{}, errs[i]
		})
	}
	sess := newIssue100Session("issue100-consecutive", turns...)
	opener := &issue100Opener{sessions: []*issue100Session{sess}}
	var events []runtime.Event

	_, err := RunGenericPhase(ctx, GenericPhaseConfig{
		EnableRecovery:     true,
		BuildProtocolTools: genericRecoveryTestTools,
		Opener:             opener,
		Prompt:             "keep truncating",
		Hooks:              &issue100Hooks{},
		OnEvent:            func(ev runtime.Event) { events = append(events, ev) },
	})

	require.Error(t, err)
	var got *runtime.HarnessError
	require.ErrorAs(t, err, &got)
	assert.Equal(t, errs[maxConsecutiveOutputTruncations].Message, got.Message, "must surface the original final truncation error")
	assert.Equal(t, len(errs), sess.promptCount(), "initial turn plus three nudges")
	assert.Len(t, opener.opened, 1)

	warnings := issue100Warnings(events)
	require.Len(t, warnings, maxConsecutiveOutputTruncations)
	assert.Contains(t, warnings[0].Text, "1/3")
	assert.Contains(t, warnings[1].Text, "2/3")
	assert.Contains(t, warnings[2].Text, "3/3")
	assert.Contains(t, warnings[2].ErrorMessage, "attempt 3")
}

func TestIssue100_PerPhaseTruncationBoundStopsAtEight(t *testing.T) {
	ctx := context.Background()
	truncErrs := make([]*runtime.HarnessError, 0, maxOutputTruncationsPerPhase+1)
	var turns []issue100Turn
	for i := 0; i < (maxOutputTruncationsPerPhase+1)*2; i++ {
		turnIndex := i
		if turnIndex%2 == 0 {
			turns = append(turns, func(context.Context, *issue100Session, string, func(runtime.Event)) (runtime.TurnSummary, error) {
				truncErr := issue100HarnessError(500, runtime.ErrorCategoryInternal,
					fmt.Sprintf("Incomplete response returned, reason: max_output_tokens (phase %d)", len(truncErrs)+1))
				truncErrs = append(truncErrs, truncErr)
				return runtime.TurnSummary{}, truncErr
			})
			continue
		}
		turns = append(turns, func(context.Context, *issue100Session, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{TurnID: fmt.Sprintf("empty-%d", turnIndex)}, nil
		})
	}
	sess := newIssue100Session("issue100-per-phase", turns...)
	opener := &issue100Opener{sessions: []*issue100Session{sess}}
	var events []runtime.Event

	_, err := RunGenericPhase(ctx, GenericPhaseConfig{
		EnableRecovery:      true,
		BuildProtocolTools:  genericRecoveryTestTools,
		Opener:              opener,
		Prompt:              "alternate truncation and empty turns",
		Hooks:               &issue100Hooks{},
		MaxProtocolAttempts: 100,
		MaxTurns:            100,
		OnEvent:             func(ev runtime.Event) { events = append(events, ev) },
	})

	require.Error(t, err)
	var got *runtime.HarnessError
	require.ErrorAs(t, err, &got)
	require.Len(t, truncErrs, maxOutputTruncationsPerPhase+1)
	assert.Equal(t, truncErrs[maxOutputTruncationsPerPhase].Message, got.Message,
		"ninth truncation must surface the original error even after consecutive resets")
	assert.Equal(t, (maxOutputTruncationsPerPhase+1)*2-1, sess.promptCount())

	warnings := issue100Warnings(events)
	require.Len(t, warnings, maxOutputTruncationsPerPhase)
	for _, warning := range warnings {
		assert.Contains(t, warning.Text, "1/3", "successful interleaved turns reset only the consecutive counter")
	}
}

func TestIssue100_DrainDeferredInterjectionsPreservesPendingForRecovery(t *testing.T) {
	ctx := context.Background()
	hooks := &issue100Hooks{}
	var nilGates *GateController
	assert.Nil(t, nilGates.DrainDeferredInterjections(), "nil receiver must be safe")

	gates := newTestGateController(GateControllerConfig{Hooks: hooks})
	first, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolCallID: "tc-1", ToolName: "view"})
	require.NoError(t, err)
	require.True(t, first.Allow)

	hooks.enqueue(HumanInterjection{ID: "ij-deferred", Message: "DEFERRED_NUDGE_100"})
	second, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolCallID: "tc-2", ToolName: "view"})
	require.NoError(t, err)
	assert.True(t, second.Allow)
	assert.Empty(t, second.AdditionalContext)
	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{ToolCallID: "tc-1", ToolName: "view", Succeeded: true}))
	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{ToolCallID: "tc-2", ToolName: "view", Succeeded: true}))

	drained := gates.DrainDeferredInterjections()
	require.Len(t, drained, 1)
	assert.Equal(t, "DEFERRED_NUDGE_100", drained[0].Message)
	assert.Empty(t, gates.DrainDeferredInterjections(), "deferred buffer must be cleared after drain")
	pending := gates.PendingTurnInterjections()
	require.Len(t, pending, 1, "pending turn interjections must remain for a later Issue #82 recovery")
	assert.Equal(t, "DEFERRED_NUDGE_100", pending[0].Message)
}

func TestIssue100_NudgeMergesDeferredInterjections(t *testing.T) {
	ctx := context.Background()
	hooks := &issue100Hooks{}
	sess := newIssue100Session("issue100-deferred")
	sess.turns = []issue100Turn{
		func(tctx context.Context, s *issue100Session, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			first, err := issue100PreTool(tctx, s.cfg, "tc-1", "view")
			require.NoError(t, err)
			require.True(t, first.Allow)
			hooks.enqueue(HumanInterjection{ID: "ij-1", Message: "DEFERRED_INTO_NUDGE_100"})
			second, err := issue100PreTool(tctx, s.cfg, "tc-2", "view")
			require.NoError(t, err)
			require.True(t, second.Allow)
			assert.Empty(t, second.AdditionalContext)
			require.NoError(t, issue100PostTool(tctx, s.cfg, "tc-1", "view"))
			require.NoError(t, issue100PostTool(tctx, s.cfg, "tc-2", "view"))
			return runtime.TurnSummary{}, issue100TruncationError()
		},
		func(tctx context.Context, s *issue100Session, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			assert.Contains(t, prompt, "DEFERRED_INTO_NUDGE_100")
			assert.Contains(t, prompt, "Respond to each message with "+DefaultProtocolToolNames().PostMessage)
			posted := issue100CallHost(t, tctx, s.cfg, "tc-post-deferred", DefaultProtocolToolNames().PostMessage, map[string]any{
				"message": "acknowledged deferred message",
			})
			require.Equal(t, runtime.HostToolResultSuccess, posted.ResultType, posted.TextResultForLLM)
			return issue100CompleteWork(t, tctx, s.cfg)
		},
	}
	opener := &issue100Opener{sessions: []*issue100Session{sess}}

	res, err := RunGenericPhase(ctx, GenericPhaseConfig{
		EnableRecovery:     true,
		BuildProtocolTools: genericRecoveryTestTools,
		Opener:             opener,
		Prompt:             "task with deferred message",
		Hooks:              hooks,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	require.Len(t, hooks.drained, 1, "deferred interjection must only be drained once")
}

func TestIssue100_ContinuationPromptAppendsActiveGateReminders(t *testing.T) {
	ctx := context.Background()
	sentinel := errors.New("stop after capturing nudge")
	gates := newTestGateController(GateControllerConfig{
		Hooks:          &issue100Hooks{},
		PauseRequested: func() bool { return true },
	})
	gates.mu.Lock()
	gates.checkpointPending = true
	gates.mustPauseForHuman = true
	gates.mu.Unlock()

	sess := newIssue100Session("issue100-reminders",
		func(context.Context, *issue100Session, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, issue100TruncationError()
		},
		func(_ context.Context, _ *issue100Session, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			assert.Contains(t, prompt, "run controller has requested a pause")
			assert.Contains(t, prompt, "periodic checkpoint is required")
			assert.Contains(t, prompt, "Human confirmation is required")
			return runtime.TurnSummary{}, sentinel
		},
	)
	exec, err := NewRetryExecutor(provider.RetryPolicy{})
	require.NoError(t, err)
	var events []runtime.Event

	_, err = driveTurnLoop(ctx, turnLoopParams{
		Session:             sess,
		Gates:               gates,
		RetryExec:           exec,
		InitialPrompt:       "task",
		MaxProtocolAttempts: 5,
		MaxTurns:            5,
		AllowHumanPause:     true,
		OnEvent:             func(ev runtime.Event) { events = append(events, ev) },
	})
	require.ErrorIs(t, err, sentinel)
	warnings := issue100Warnings(events)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Text, "1/3")
}

func TestIssue100_TurnZeroTruncationThenIssue82RecoveryPreservesBoardMessage(t *testing.T) {
	ctx := context.Background()
	hooks := &issue100Hooks{}
	hooks.enqueue(HumanInterjection{ID: "ij-preturn", Message: "PRETURN_BOARD_GUARD_100"})

	poisoned := newIssue100Session("issue100-turn0-poisoned")
	poisoned.turns = []issue100Turn{
		func(_ context.Context, _ *issue100Session, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			assert.Contains(t, prompt, "ORIGINAL_TASK_PROMPT_100")
			assert.Contains(t, prompt, "PRETURN_BOARD_GUARD_100")
			assert.Contains(t, prompt, "PRETURN_DIARY_SECRET")
			return runtime.TurnSummary{}, issue100TruncationError()
		},
		func(_ context.Context, _ *issue100Session, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			assert.Contains(t, prompt, "smaller incremental steps")
			return runtime.TurnSummary{}, issue100OrphanError()
		},
	}
	fresh := newIssue100Session("issue100-turn0-fresh", func(tctx context.Context, s *issue100Session, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		s.mu.Lock()
		cfg := s.cfg
		s.mu.Unlock()
		assert.Empty(t, cfg.SessionID)
		assert.Empty(t, cfg.ResumeSessionID)
		assert.Contains(t, prompt, "ORIGINAL_TASK_PROMPT_100")
		assert.Contains(t, prompt, "PRETURN_BOARD_GUARD_100")
		assert.Contains(t, prompt, "smaller incremental steps")
		assert.NotContains(t, prompt, "PRETURN_DIARY_SECRET", "recovery prompt rebuild must exclude RecentDiarySummary")

		posted := issue100CallHost(t, tctx, cfg, "tc-100-post", DefaultProtocolToolNames().PostMessage, map[string]any{
			"message": "acknowledging the pre-turn board message",
		})
		require.Equal(t, runtime.HostToolResultSuccess, posted.ResultType, posted.TextResultForLLM)
		require.Contains(t, posted.TextResultForLLM, `"accepted":true`)
		return issue100CompleteWork(t, tctx, cfg)
	})
	opener := &issue100Opener{sessions: []*issue100Session{poisoned, fresh}}
	var events []runtime.Event

	res, err := runGenericWorkPhase(ctx, GenericPhaseConfig{
		Opener: opener,
		BaseSession: runtime.SessionConfig{
			SessionID:       "stale-session-id",
			ResumeSessionID: "stale-resume-id",
			SystemPrompt:    "BASE_SYSTEM_PROMPT_100",
		},
		Prompt:                "ORIGINAL_TASK_PROMPT_100",
		InitialRecentDiaries:  []TimelineCheckpoint{{Seq: 1, Diary: DiaryInput{Completed: []string{"PRETURN_DIARY_SECRET"}}}},
		Hooks:                 hooks,
		OnEvent:               func(ev runtime.Event) { events = append(events, ev) },
		OnSessionOpened:       func(string, runtime.Capabilities) {},
		CheckpointEveryRounds: 5,
	})

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, "issue100-turn0-fresh", res.SessionID)
	require.Len(t, opener.opened, 2)
	freshCfg := opener.opened[1]
	assert.Empty(t, freshCfg.SessionID)
	assert.Empty(t, freshCfg.ResumeSessionID)
	assert.Contains(t, freshCfg.SystemPrompt, "BASE_SYSTEM_PROMPT_100")
	assert.Contains(t, freshCfg.SystemPrompt, "PRETURN_DIARY_SECRET")
	assert.Contains(t, freshCfg.SystemPrompt, "workspace edits from prior turns remain on disk")
	assert.Equal(t, 1, poisoned.closes())
	assert.Equal(t, 1, fresh.closes())
	require.Len(t, hooks.postCalls, 1)
	assert.Equal(t, "acknowledging the pre-turn board message", hooks.postCalls[0])

	warnings := issue100Warnings(events)
	var truncWarning, recoveryWarning *runtime.Event
	for i := range warnings {
		switch {
		case strings.Contains(warnings[i].Text, "1/3"):
			truncWarning = &warnings[i]
		case strings.Contains(warnings[i].Text, "1/2"):
			recoveryWarning = &warnings[i]
		}
	}
	require.NotNil(t, truncWarning, "turn-zero truncation must emit a 1/3 warning")
	require.NotNil(t, recoveryWarning, "Issue #82 recovery must emit a 1/2 warning")
}

func TestIssue100_TurnPreemptContextHandoffRotatesBeforeNudge(t *testing.T) {
	ctx := context.Background()
	hooks := &handoffTestHooks{checkpointResult: CheckpointResult{NoChanges: true}}

	sess1 := newHandoffTestSession("issue100-handoff-1", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		onEvent func(runtime.Event),
	) (runtime.TurnSummary, error) {
		onEvent(handoffPressureEvent(164000, 200000, 0.82))
		out, err := handoffInvokeHost(tctx, cfg, "issue100-ckpt", DefaultProtocolToolNames().Checkpoint, map[string]any{
			"completed":  []string{"saved work before handoff"},
			"next_steps": []string{"continue in fresh session"},
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("checkpoint failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{}, issue100TruncationError()
	})
	sess2 := newHandoffTestSession("issue100-handoff-2", func(
		tctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		prompt string,
		_ func(runtime.Event),
	) (runtime.TurnSummary, error) {
		assert.Contains(t, prompt, "[HARNESS CONTEXT HANDOFF]")
		assert.NotContains(t, prompt, "oversized patches", "a rotated session must receive the handoff prompt, not a truncation nudge")
		out, err := handoffInvokeHost(tctx, cfg, "issue100-handoff-complete", DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "handoff complete",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("complete failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "issue100-handoff-turn-2", FinalContent: "done"}, nil
	})
	opener := &handoffTestOpener{
		caps: withV2TestCapabilities(runtime.Capabilities{
			HarnessName:             "issue100-handoff",
			DenyFeedbackMode:        runtime.DenyFeedbackInline,
			SupportsPostToolContext: true,
		}),
		sessions: []*handoffTestSession{sess1, sess2},
	}

	res, err := runGenericWorkPhase(ctx, GenericPhaseConfig{
		Opener:         opener,
		Prompt:         "handoff original goal",
		Hooks:          hooks,
		WorkspaceProbe: &handoffWorkspaceProbe{snapshot: WorkspaceSnapshot{Digest: "issue100-handoff"}},
		SessionRole:    "worker",
	})

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, 2, opener.openCount())
	assert.Equal(t, 1, sess1.turns(), "full locked session must not receive a truncation nudge")
	assert.Equal(t, 1, sess1.closes())
	assert.Equal(t, 1, sess2.turns())
	assert.Contains(t, sess2.promptAt(0), "handoff original goal")
}

func TestIssue100_CrossPhaseRecovery(t *testing.T) {
	t.Run("RunGenericPhase_QC", func(t *testing.T) {
		ctx := context.Background()
		sess := newIssue100Session("issue100-qc")
		sess.turns = []issue100Turn{
			func(context.Context, *issue100Session, string, func(runtime.Event)) (runtime.TurnSummary, error) {
				return runtime.TurnSummary{}, issue100TruncationError()
			},
			func(tctx context.Context, s *issue100Session, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
				assert.Contains(t, prompt, "read-only audit")
				assert.Contains(t, prompt, "sofa_qc_submit_verdict")
				assert.NotContains(t, prompt, "oversized patches")
				out := issue100CallHost(t, tctx, s.cfg, "tc-qc-verdict", "sofa_qc_submit_verdict", map[string]any{
					"decision": "pass",
					"summary":  "audit completed after truncation recovery",
				})
				require.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
				return runtime.TurnSummary{TurnID: "qc-turn-2", FinalContent: "pass"}, nil
			},
		}
		opener := &issue100Opener{sessions: []*issue100Session{sess}}
		var events []runtime.Event

		res, err := RunGenericPhase(ctx, GenericPhaseConfig{
			Opener:                   opener,
			Prompt:                   "audit the change",
			ReadOnly:                 true,
			ReadOnlyCheckpointRole:   true,
			OutputTruncationGuidance: "Continue the read-only audit in smaller inspection steps, keep your output concise, record minor non-blocking observations as severity nit or suggestion, include realistic_trigger for any blocker, and finish the audit by calling sofa_qc_submit_verdict (pass requires zero open blockers; revise requires at least one open blocker).",
			Policy: SessionPolicy{
				ReviewOnly:           true,
				SuppressDiarySummary: true,
			},
			NativeTerminalTool: "sofa_qc_submit_verdict",
			OnEvent:            func(ev runtime.Event) { events = append(events, ev) },
			BuildProtocolTools: func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
				specs := []runtime.HostToolSpec{{Name: "sofa_qc_submit_verdict", RequiresNonHostDrain: true}}
				handlers := map[string]runtime.ToolHandler{
					"sofa_qc_submit_verdict": gates.WrapHostTool("sofa_qc_submit_verdict", HostToolHandoff, "", func(_ context.Context, _ runtime.ToolInvocation) (runtime.ToolOutput, error) {
						gates.CompleteRound(PhaseOutcome{Status: OutcomeSucceeded, Summary: "audit completed after truncation recovery", Payload: "pass"})
						return modelAcceptedJSON(map[string]any{"accepted": true}), nil
					}),
				}
				gates.RegisterHostToolSpecs(specs)
				return specs, handlers
			},
		})
		require.NoError(t, err)
		assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
		assert.Equal(t, "pass", res.Outcome.Payload)
		assert.Len(t, opener.opened, 1)
		assert.Equal(t, 2, sess.promptCount())
		warnings := issue100Warnings(events)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Text, "1/3")
	})

	t.Run("RunGenericPhase_ProtocolReminderFreshRecovery", func(t *testing.T) {
		ctx := context.Background()
		poisoned := newIssue100Session("issue100-arb-poisoned")
		poisoned.turns = []issue100Turn{
			func(context.Context, *issue100Session, string, func(runtime.Event)) (runtime.TurnSummary, error) {
				return runtime.TurnSummary{}, issue100TruncationError()
			},
			func(_ context.Context, _ *issue100Session, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
				assert.Contains(t, prompt, "test_submit_opinion")
				assert.NotContains(t, strings.ToLower(prompt), "workspace")
				assert.NotContains(t, strings.ToLower(prompt), "patch")
				return runtime.TurnSummary{}, issue100OrphanError()
			},
		}
		fresh := newIssue100Session("issue100-arb-fresh", func(tctx context.Context, s *issue100Session, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			s.mu.Lock()
			cfg := s.cfg
			s.mu.Unlock()
			assert.Empty(t, cfg.SessionID)
			assert.Empty(t, cfg.ResumeSessionID)
			assert.Contains(t, prompt, "arbitrate issue 100")
			assert.Contains(t, prompt, "test_submit_opinion")
			out := issue100CallHost(t, tctx, cfg, "tc-arb-opinion", "test_submit_opinion", map[string]any{
				"verdict": "approve",
				"summary": "verified the integration test",
			})
			require.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
			return runtime.TurnSummary{TurnID: "arb-turn-1", FinalContent: "opinion submitted"}, nil
		})
		opener := &issue100Opener{sessions: []*issue100Session{poisoned, fresh}}
		var events []runtime.Event

		res, err := RunGenericPhase(ctx, GenericPhaseConfig{
			Opener:                 opener,
			Prompt:                 "arbitrate issue 100",
			EnableRecovery:         true,
			RecoveryRole:           "reviewer",
			SessionRole:            "reviewer",
			ReadOnly:               true,
			ReadOnlyExecMode:       turngatedomain.ReadOnlyExecAllow,
			SuppressHumanBoardGate: true,
			ProtocolReminder:       "Protocol reminder: finish by calling test_submit_opinion.",
			NativeTerminalTool:     "test_submit_opinion",
			Policy:                 testReadOnlyPolicy("reviewer"),
			OnEvent:                func(ev runtime.Event) { events = append(events, ev) },
			BuildProtocolTools: func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
				specs := []runtime.HostToolSpec{{Name: "test_submit_opinion", RequiresNonHostDrain: true}}
				handlers := map[string]runtime.ToolHandler{
					"test_submit_opinion": gates.WrapHostTool("test_submit_opinion", HostToolHandoff, "", func(_ context.Context, _ runtime.ToolInvocation) (runtime.ToolOutput, error) {
						gates.CompleteRound(PhaseOutcome{Status: OutcomeSucceeded, Summary: "opinion submitted", Payload: "approve"})
						return modelAcceptedJSON(map[string]any{"accepted": true}), nil
					}),
				}
				gates.RegisterHostToolSpecs(specs)
				return specs, handlers
			},
		})
		require.NoError(t, err)
		assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
		assert.Equal(t, "approve", res.Outcome.Payload)
		assert.Equal(t, "issue100-arb-fresh", res.SessionID)
		assert.Len(t, opener.opened, 2, "generic phase protocol reminder must use Issue #82 fresh-session recovery parity")
		assert.Empty(t, opener.opened[1].SessionID)
		assert.Empty(t, opener.opened[1].ResumeSessionID)
		assert.Contains(t, opener.opened[1].SystemPrompt, "workspace edits from prior turns remain on disk")
		assert.Equal(t, 1, poisoned.closes())
		assert.Equal(t, 1, fresh.closes())
		warnings := issue100Warnings(events)
		var sawTruncation, sawRecovery bool
		for _, warning := range warnings {
			sawTruncation = sawTruncation || strings.Contains(warning.Text, "1/3")
			sawRecovery = sawRecovery || strings.Contains(warning.Text, "1/2")
		}
		assert.True(t, sawTruncation)
		assert.True(t, sawRecovery)
	})

	t.Run("RunGenericPhase_LockedPhase", func(t *testing.T) {
		ctx := context.Background()
		sess := newIssue100Session("issue100-negotiation")
		sess.turns = []issue100Turn{
			func(context.Context, *issue100Session, string, func(runtime.Event)) (runtime.TurnSummary, error) {
				return runtime.TurnSummary{}, issue100TruncationError()
			},
			func(tctx context.Context, s *issue100Session, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
				assert.Contains(t, prompt, "test_review_tool")
				lower := strings.ToLower(prompt)
				assert.NotContains(t, lower, "workspace")
				assert.NotContains(t, lower, "patch")
				out := issue100CallHost(t, tctx, s.cfg, "tc-locked-phase", "test_review_tool", map[string]any{
					"decisions": []map[string]any{
						{"issue_id": "BLOCK-001", "action": "accept", "rationale": "failing test was fixed"},
					},
				})
				require.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
				return runtime.TurnSummary{TurnID: "neg-turn-2", FinalContent: "accepted"}, nil
			},
		}
		opener := &issue100Opener{sessions: []*issue100Session{sess}}
		var events []runtime.Event

		res, err := RunGenericPhase(ctx, GenericPhaseConfig{
			Opener:             opener,
			Prompt:             "resolve blocker BLOCK-001",
			Policy:             testLockedPhasePolicy("locked phase active: call test_review_tool", "test_review_tool"),
			NativeTerminalTool: "test_review_tool",
			OnEvent:            func(ev runtime.Event) { events = append(events, ev) },
			BuildProtocolTools: func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
				specs := []runtime.HostToolSpec{{Name: "test_review_tool", RequiresNonHostDrain: true}}
				handlers := map[string]runtime.ToolHandler{
					"test_review_tool": gates.WrapHostTool("test_review_tool", HostToolLockedPhase, "", func(_ context.Context, _ runtime.ToolInvocation) (runtime.ToolOutput, error) {
						gates.CompleteRound(PhaseOutcome{Status: OutcomeSucceeded, Summary: "accepted"})
						return modelAcceptedJSON(map[string]any{"accepted": true}), nil
					}),
				}
				gates.RegisterHostToolSpecs(specs)
				return specs, handlers
			},
		})
		require.NoError(t, err)
		assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
		assert.Len(t, opener.opened, 1)
		assert.Equal(t, 2, sess.promptCount())
		warnings := issue100Warnings(events)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Text, "1/3")
	})
}
