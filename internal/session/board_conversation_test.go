package session_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/session"
	ctyvalidator "github.com/lonegunmanb/sofa/internal/tool/ctyvalidator"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const restoredWatermarkPrefix = "--- [Restored Workspace HEAD: Checkpoint #"

// recordingBoardHooks captures PostBoardMessage calls made through sofa_post_message.
type recordingBoardHooks struct {
	mu       sync.Mutex
	messages []string
	err      error
}

func (h *recordingBoardHooks) PostBoardMessage(_ context.Context, message string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return h.err
	}
	h.messages = append(h.messages, message)
	return nil
}

func (h *recordingBoardHooks) Messages() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.messages...)
}

func (h *recordingBoardHooks) setErr(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.err = err
}

func eventTexts(events []runtime.Event, kind runtime.EventKind) []string {
	out := make([]string, 0, len(events))
	for _, ev := range events {
		if ev.Kind == kind {
			out = append(out, ev.Text)
		}
	}
	return out
}

func TestFormatInterleavedTimeline_ChronologicalWithRestoredWatermark(t *testing.T) {
	checkpoints := []session.TimelineCheckpoint{
		{
			Seq:         1,
			TimelineSeq: 3,
			Epoch:       1,
			FinalSHA:    "sha-one",
			Diary:       session.DiaryInput{Completed: []string{"CP_ONE_COMPLETED"}, NextSteps: []string{"CP_ONE_NEXT"}},
		},
		{
			Seq:         2,
			TimelineSeq: 4,
			Epoch:       1,
			FinalSHA:    "sha-two",
			Diary:       session.DiaryInput{Completed: []string{"CP_TWO_COMPLETED"}, NextSteps: []string{"CP_TWO_NEXT"}},
		},
	}
	entries := []session.ConversationEntry{
		{ID: "1", TimelineSeq: 1, Kind: session.ConversationKindHumanMessage, Text: "HUMAN_ONE_TEXT"},
		{ID: "2", TimelineSeq: 2, Kind: session.ConversationKindAgentReply, Text: "AGENT_REPLY_TEXT"},
		{ID: "4", TimelineSeq: 4, Kind: session.ConversationKindDecisionRequest, Question: "DECISION_QUESTION_TEXT", Options: []string{"OPTION_A_TEXT", "OPTION_B_TEXT"}, Recommended: "OPTION_B_TEXT"},
		{ID: "5", TimelineSeq: 5, Kind: session.ConversationKindDecisionResponse, SelectedOption: "OPTION_B_TEXT", Text: "HUMAN_DECISION_REPLY_TEXT"},
		{ID: "6", TimelineSeq: 6, Kind: session.ConversationKindHumanMessage, Text: "HUMAN_SIX_TEXT"},
		{ID: "archived", TimelineSeq: 7, Kind: session.ConversationKindHumanMessage, Text: "ARCHIVED_ENTRY_TEXT", Archived: true},
	}

	got := session.FormatInterleavedTimeline(checkpoints, entries, 2)
	require.NotEmpty(t, got)
	assert.NotContains(t, got, "ARCHIVED_ENTRY_TEXT", "archived entries must never be replayed")

	ordered := []string{
		"HUMAN_ONE_TEXT",
		"AGENT_REPLY_TEXT",
		"CP_ONE_COMPLETED",
		"DECISION_QUESTION_TEXT",
		"CP_TWO_COMPLETED",
		restoredWatermarkPrefix,
		"HUMAN_DECISION_REPLY_TEXT",
		"HUMAN_SIX_TEXT",
	}
	last := -1
	for _, marker := range ordered {
		idx := strings.Index(got, marker)
		require.NotEqual(t, -1, idx, "timeline must contain %q\n%s", marker, got)
		assert.Greater(t, idx, last, "timeline marker %q must appear after the previous marker\n%s", marker, got)
		last = idx
	}

	assert.Contains(t, got, "Checkpoint #2 (sha-two)", "watermark must name the restored checkpoint and SHA")
	exactWatermark := "--- [Restored Workspace HEAD: Checkpoint #2 (sha-two) — uncommitted file edits after this point were rolled back on recovery, but all board messages below are authoritative and remain in effect] ---"
	assert.Contains(t, got, exactWatermark, "the recovery watermark must be byte-exact")
	assert.Contains(t, got, "[Agent Question]", "decision requests must render as an agent question block")
	assert.Contains(t, got, "[Human Decision Reply]", "decision responses must render as a human decision reply block")
	assert.Equal(t, got, session.FormatInterleavedTimeline(checkpoints, entries, 2), "rendering must be deterministic")
	assert.Empty(t, session.FormatInterleavedTimeline(nil, nil, 0), "empty inputs must render an empty string")
}

func TestUnrepliedHumanMessage_HardGateBlocksCompletionUntilBoardReply(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{
		interjections: [][]session.HumanInterjection{
			{{ID: "ij-1", Message: "please handle the path compatibility", WaitForConfirmation: false}},
		},
	}
	board := &recordingBoardHooks{}
	collector := &eventCollector{}

	var rejected, accepted runtime.ToolOutput
	sess := newScriptedSession("s-board", runtime.SessionConfig{}, func(tctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		var err error
		rejected, err = callHostTool(tctx, s.cfg, "tc-1", session.ToolSofaCompleteWork, map[string]any{"summary": "all done"})
		require.NoError(t, err)
		posted, err := callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaPostMessage, map[string]any{"message": "  已完成路径兼容处理 \n"})
		require.NoError(t, err)
		require.Equal(t, runtime.HostToolResultSuccess, posted.ResultType)
		require.Contains(t, posted.TextResultForLLM, `"accepted":true`)
		accepted, err = callHostTool(tctx, s.cfg, "tc-3", session.ToolSofaCompleteWork, map[string]any{"summary": "all done"})
		require.NoError(t, err)
		return runtime.TurnSummary{FinalContent: "done"}, nil
	})
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:                opener,
		Prompt:                "implement feature",
		Hooks:                 hooks,
		BoardHooks:            board,
		CheckpointEveryRounds: 5,
		OnEvent:               collector.collect,
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, runtime.HostToolResultSuccess, rejected.ResultType)
	assert.Contains(t, rejected.TextResultForLLM, "unanswered human board message(s) pending")
	assert.Contains(t, rejected.TextResultForLLM, session.ToolSofaPostMessage)
	assert.Contains(t, accepted.TextResultForLLM, `"accepted":true`)
	assert.Equal(t, []string{"已完成路径兼容处理"}, board.Messages())

	events := collector.snapshot()
	assert.Equal(t, []string{"please handle the path compatibility"}, eventTexts(events, runtime.EventHumanInterjection))
	assert.Equal(t, []string{"已完成路径兼容处理"}, eventTexts(events, runtime.EventBoardMessage))
}

func TestUnrepliedHumanMessage_HardGateBlocksCustomTerminateUntilBoardReply(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{
		interjections: [][]session.HumanInterjection{
			{{ID: "ij-term", Message: "confirm the rollout plan", WaitForConfirmation: false}},
		},
	}
	board := &recordingBoardHooks{}
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator: ctyvalidator.New(),
		Exec: func(_ context.Context, _ string, _ []string, _ map[string]string, _ []byte) (string, string, int, error) {
			return `{"accepted":true,"output":{"verdict":"ok"}}`, "", 0, nil
		},
	})
	binding := toolruntime.ToolBinding{
		Spec: plan.ToolSpec{
			ID:         "tool_finish_22222222-2222-2222-2222-222222222222",
			Kind:       "go",
			InputType:  []byte(`["object",{"note":"string"}]`),
			OutputType: []byte(`["object",{"verdict":"string"}]`),
		}.RuntimeDTO(),
		ExposedName: "submit_result",
		Terminate:   true,
	}

	var rejected, accepted runtime.ToolOutput
	sess := newScriptedSession("s-board-term", runtime.SessionConfig{}, func(tctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		var err error
		rejected, err = callHostTool(tctx, s.cfg, "tc-1", "submit_result", map[string]any{"note": "v1"})
		require.NoError(t, err)
		posted, err := callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaPostMessage, map[string]any{"message": "rollout plan confirmed"})
		require.NoError(t, err)
		require.Equal(t, runtime.HostToolResultSuccess, posted.ResultType)
		accepted, err = callHostTool(tctx, s.cfg, "tc-3", "submit_result", map[string]any{"note": "v2"})
		require.NoError(t, err)
		return runtime.TurnSummary{FinalContent: "done"}, nil
	})
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:                opener,
		Prompt:                "work",
		Hooks:                 hooks,
		BoardHooks:            board,
		ToolExecutor:          exec,
		ToolBindings:          []toolruntime.ToolBinding{binding},
		CheckpointEveryRounds: 5,
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, runtime.HostToolResultSuccess, rejected.ResultType)
	assert.Contains(t, rejected.TextResultForLLM, "unanswered human board message(s) pending")
	assert.Equal(t, runtime.HostToolResultSuccess, accepted.ResultType)
	assert.Equal(t, []string{"rollout plan confirmed"}, board.Messages())
}

func TestWaitForConfirmation_BoardReplyAllowedButPauseStillRequired(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{
		interjections: [][]session.HumanInterjection{
			{{ID: "ij-wait", Message: "Which database should we target?", WaitForConfirmation: true}},
		},
	}
	board := &recordingBoardHooks{}

	var viewOut runtime.PreToolUseOutput
	var bashOut runtime.PreToolUseOutput
	var completeOut runtime.ToolOutput
	var replyOut runtime.ToolOutput
	sess := newScriptedSession("s-board-wait", runtime.SessionConfig{}, func(tctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		var err error
		viewOut, err = callBuiltInTool(tctx, s.cfg, "tc-1", "view", map[string]any{"path": "docs/architecture-contract.md"}, true)
		require.NoError(t, err)
		replyOut, err = callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaPostMessage, map[string]any{"message": "PostgreSQL is the current default"})
		require.NoError(t, err)
		bashOut, err = callBuiltInTool(tctx, s.cfg, "tc-3", "bash", map[string]any{"command": "rm -rf /"}, true)
		require.NoError(t, err)
		completeOut, err = callHostTool(tctx, s.cfg, "tc-4", session.ToolSofaCompleteWork, map[string]any{"summary": "skip confirmation"})
		require.NoError(t, err)
		pauseOut, err := callHostTool(tctx, s.cfg, "tc-5", session.ToolSofaPauseForHuman, map[string]any{"reason": "answered database question; awaiting confirmation"})
		require.NoError(t, err)
		require.Equal(t, runtime.HostToolResultSuccess, pauseOut.ResultType)
		return runtime.TurnSummary{FinalContent: "waiting"}, nil
	})
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:                opener,
		Prompt:                "implement storage",
		Hooks:                 hooks,
		BoardHooks:            board,
		CheckpointEveryRounds: 5,
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeWaitingHuman, res.Outcome.Status)
	assert.True(t, viewOut.Allow, "read-only tools stay available")
	assert.Equal(t, runtime.HostToolResultSuccess, replyOut.ResultType, "board reply is allowed during a human pause")
	assert.Equal(t, []string{"PostgreSQL is the current default"}, board.Messages())
	assert.False(t, bashOut.Allow, "mutating tools stay blocked while confirmation is pending")
	assert.Equal(t, runtime.HostToolResultFailure, completeOut.ResultType)
	assert.Contains(t, completeOut.TextResultForLLM, "human confirmation required")
}

func TestRunWorkPhase_PreTurnInterjectionMergedIntoFirstTurn(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{
		interjections: [][]session.HumanInterjection{
			{{ID: "ij-pre", Message: "PRE_TURN_INTERJECTION_TEXT", WaitForConfirmation: false}},
		},
	}
	board := &recordingBoardHooks{}
	collector := &eventCollector{}

	var firstPrompt, secondPrompt string
	var doneOut runtime.ToolOutput
	sess := newScriptedSession("s-pre-merge", runtime.SessionConfig{},
		func(tctx context.Context, s *scriptedSession, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			firstPrompt = prompt
			out, err := callHostTool(tctx, s.cfg, "tc-1", session.ToolSofaPostMessage, map[string]any{"message": "acknowledged the guidance"})
			require.NoError(t, err)
			require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
			return runtime.TurnSummary{FinalContent: "acknowledged"}, nil
		},
		func(tctx context.Context, s *scriptedSession, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			secondPrompt = prompt
			var err error
			doneOut, err = callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
			require.NoError(t, err)
			return runtime.TurnSummary{FinalContent: "done"}, nil
		},
	)
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:                opener,
		Prompt:                "INITIAL_TASK_PROMPT",
		Hooks:                 hooks,
		BoardHooks:            board,
		CheckpointEveryRounds: 5,
		OnEvent:               collector.collect,
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	require.Len(t, sess.prompts, 2, "the interjection must not consume its own turn")
	assert.Contains(t, firstPrompt, "INITIAL_TASK_PROMPT")
	assert.Contains(t, firstPrompt, "## Latest Human Board Messages")
	assert.Contains(t, firstPrompt, "PRE_TURN_INTERJECTION_TEXT")
	assert.NotContains(t, secondPrompt, "INITIAL_TASK_PROMPT", "the initial prompt must never be sent twice")
	assert.Contains(t, doneOut.TextResultForLLM, `"accepted":true`)
	assert.Equal(t, []string{"acknowledged the guidance"}, board.Messages())

	events := collector.snapshot()
	assert.Equal(t, []string{"PRE_TURN_INTERJECTION_TEXT"}, eventTexts(events, runtime.EventHumanInterjection))
	assert.Equal(t, []string{"acknowledged the guidance"}, eventTexts(events, runtime.EventBoardMessage))
}

func TestRunWorkPhase_InitialUnrepliedHumanCountBlocksCompletion(t *testing.T) {
	ctx := context.Background()
	board := &recordingBoardHooks{}

	var rejected, accepted runtime.ToolOutput
	sess := newScriptedSession("s-seeded", runtime.SessionConfig{}, func(tctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		var err error
		rejected, err = callHostTool(tctx, s.cfg, "tc-1", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)
		_, err = callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaPostMessage, map[string]any{"message": "recovered reply"})
		require.NoError(t, err)
		accepted, err = callHostTool(tctx, s.cfg, "tc-3", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)
		return runtime.TurnSummary{FinalContent: "done"}, nil
	})
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:                     opener,
		Prompt:                     "recovered epoch",
		BoardHooks:                 board,
		InitialUnrepliedHumanCount: 2,
		CheckpointEveryRounds:      5,
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Contains(t, rejected.TextResultForLLM, "unanswered human board message(s) pending")
	assert.Contains(t, accepted.TextResultForLLM, `"accepted":true`)
	assert.Equal(t, []string{"recovered reply"}, board.Messages())
}

func TestSofaPostMessage_RejectsBlankMessage(t *testing.T) {
	ctx := context.Background()
	board := &recordingBoardHooks{}
	sess := newScriptedSession("s-blank", runtime.SessionConfig{}, func(tctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		blank, err := callHostTool(tctx, s.cfg, "tc-1", session.ToolSofaPostMessage, map[string]any{"message": "   \n\t "})
		require.NoError(t, err)
		require.Equal(t, runtime.HostToolResultSuccess, blank.ResultType)
		require.Contains(t, blank.TextResultForLLM, `"accepted":false`)
		_, err = callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)
		return runtime.TurnSummary{FinalContent: "done"}, nil
	})
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	_, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:                opener,
		Prompt:                "work",
		BoardHooks:            board,
		CheckpointEveryRounds: 5,
	})
	require.NoError(t, err)
	assert.Empty(t, board.Messages())
}

func TestSofaPostMessage_HookFailureKeepsHardGateActive(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{
		interjections: [][]session.HumanInterjection{
			{{ID: "ij-fail", Message: "please summarise the migration", WaitForConfirmation: false}},
		},
	}
	board := &recordingBoardHooks{err: errors.New("board store unavailable")}
	collector := &eventCollector{}

	var failed, stillRejected, posted, accepted runtime.ToolOutput
	sess := newScriptedSession("s-board-fail", runtime.SessionConfig{}, func(tctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		var err error
		failed, err = callHostTool(tctx, s.cfg, "tc-1", session.ToolSofaPostMessage, map[string]any{"message": "attempted reply"})
		require.NoError(t, err)
		stillRejected, err = callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaCompleteWork, map[string]any{"summary": "all done"})
		require.NoError(t, err)

		board.setErr(nil)
		posted, err = callHostTool(tctx, s.cfg, "tc-3", session.ToolSofaPostMessage, map[string]any{"message": "migration summarised"})
		require.NoError(t, err)
		accepted, err = callHostTool(tctx, s.cfg, "tc-4", session.ToolSofaCompleteWork, map[string]any{"summary": "all done"})
		require.NoError(t, err)
		return runtime.TurnSummary{FinalContent: "done"}, nil
	})
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:                opener,
		Prompt:                "implement migration",
		Hooks:                 hooks,
		BoardHooks:            board,
		CheckpointEveryRounds: 5,
		OnEvent:               collector.collect,
	})
	require.NoError(t, err)

	assert.Equal(t, runtime.HostToolResultFailure, failed.ResultType, "a failed board hook must surface as a host tool failure")
	assert.Equal(t, session.ToolSofaPostMessage+": board store unavailable", failed.HandlerError)
	assert.Contains(t, failed.TextResultForLLM, "board reply failed")

	// The failure must not clear the unreplied counter: completion stays hard-gated.
	assert.Contains(t, stillRejected.TextResultForLLM, "unanswered human board message(s) pending")
	assert.Contains(t, stillRejected.TextResultForLLM, session.ToolSofaPostMessage)

	// Only the retried reply is persisted, and the failure emits no board message event.
	assert.Equal(t, []string{"migration summarised"}, board.Messages())
	events := collector.snapshot()
	assert.Equal(t, []string{"migration summarised"}, eventTexts(events, runtime.EventBoardMessage), "a failed reply must not emit a board message event")
	assert.Equal(t, []string{"please summarise the migration"}, eventTexts(events, runtime.EventHumanInterjection))

	assert.Contains(t, posted.TextResultForLLM, `"accepted":true`)
	assert.Contains(t, accepted.TextResultForLLM, `"accepted":true`)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
}

// blockingBoardHooks blocks every PostBoardMessage call until the release channel closes, so a
// competing runtime drain can deliver a newer interjection while a reply is still in flight.
type blockingBoardHooks struct {
	entered chan struct{}
	release chan struct{}

	mu       sync.Mutex
	messages []string
}

func newBlockingBoardHooks() *blockingBoardHooks {
	return &blockingBoardHooks{
		entered: make(chan struct{}, 8),
		release: make(chan struct{}),
	}
}

func (h *blockingBoardHooks) PostBoardMessage(_ context.Context, message string) error {
	h.entered <- struct{}{}
	<-h.release
	h.mu.Lock()
	defer h.mu.Unlock()
	h.messages = append(h.messages, message)
	return nil
}

func (h *blockingBoardHooks) Messages() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.messages...)
}

func callHostToolRaw(ctx context.Context, cfg runtime.SessionConfig, callID, name string, raw []byte) (runtime.ToolOutput, error) {
	h, ok := cfg.ToolHandlers[name]
	if !ok {
		return runtime.ToolOutput{}, errors.New("missing host tool " + name)
	}
	return h(ctx, runtime.ToolInvocation{ToolCallID: callID, ToolName: name, ArgumentsJSON: raw})
}

// TestSofaPostMessage_ReplyInFlightKeepsNewerInterjectionPending pins the acknowledgement boundary:
// a reply may only acknowledge the messages that were pending when it started, never one delivered
// while its persistence call was in flight.
func TestSofaPostMessage_ReplyInFlightKeepsNewerInterjectionPending(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{
		interjections: [][]session.HumanInterjection{
			nil,
			nil,
			{{ID: "ij-race", Message: "RACE_INTERJECTION_TEXT", WaitForConfirmation: false}},
		},
	}
	board := newBlockingBoardHooks()
	collector := &eventCollector{}

	var inFlight, afterReply, secondReply, accepted runtime.ToolOutput
	var replyOut runtime.ToolOutput
	var replyErr error
	sess := newScriptedSession("s-board-in-flight", runtime.SessionConfig{}, func(tctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			replyOut, replyErr = callHostTool(tctx, s.cfg, "tc-1", session.ToolSofaPostMessage, map[string]any{"message": "reply to the first message"})
		}()
		<-board.entered

		var err error
		inFlight, err = callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)

		close(board.release)
		wg.Wait()
		require.NoError(t, replyErr)

		afterReply, err = callHostTool(tctx, s.cfg, "tc-3", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)

		secondReply, err = callHostTool(tctx, s.cfg, "tc-4", session.ToolSofaPostMessage, map[string]any{"message": "reply to the race message"})
		require.NoError(t, err)
		accepted, err = callHostTool(tctx, s.cfg, "tc-5", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)
		return runtime.TurnSummary{FinalContent: "done"}, nil
	})
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:                opener,
		Prompt:                "work",
		Hooks:                 hooks,
		BoardHooks:            board,
		CheckpointEveryRounds: 5,
		OnEvent:               collector.collect,
	})
	require.NoError(t, err)

	assert.Contains(t, inFlight.TextResultForLLM, "unanswered human board message(s) pending",
		"an interjection drained while a reply is in flight must not be acknowledged by that reply")
	assert.Equal(t, runtime.HostToolResultSuccess, replyOut.ResultType)
	assert.Contains(t, afterReply.TextResultForLLM, "unanswered human board message(s) pending",
		"completion must stay rejected until the newer interjection is answered")
	assert.Contains(t, secondReply.TextResultForLLM, `"accepted":true`)
	assert.Contains(t, accepted.TextResultForLLM, `"accepted":true`)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, []string{"reply to the first message", "reply to the race message"}, board.Messages())

	events := collector.snapshot()
	assert.Equal(t, []string{"RACE_INTERJECTION_TEXT"}, eventTexts(events, runtime.EventHumanInterjection))
	assert.Equal(t, []string{"reply to the first message", "reply to the race message"}, eventTexts(events, runtime.EventBoardMessage))
}

// TestFormatInterleavedTimeline_LegacyCheckpointsPrecedeSequencedItems pins the legacy ordering
// branch: checkpoints without a TimelineSeq render first, ordered by checkpoint Seq, no matter how
// they are supplied, and the restored watermark stays glued to its checkpoint.
func TestFormatInterleavedTimeline_LegacyCheckpointsPrecedeSequencedItems(t *testing.T) {
	checkpoints := []session.TimelineCheckpoint{
		{
			Seq:         2,
			TimelineSeq: 0,
			Epoch:       1,
			FinalSHA:    "sha-legacy-two",
			Diary:       session.DiaryInput{Completed: []string{"LEGACY_CP_TWO_COMPLETED"}},
		},
		{
			Seq:         1,
			TimelineSeq: 0,
			Epoch:       1,
			FinalSHA:    "sha-legacy-one",
			Diary:       session.DiaryInput{Completed: []string{"LEGACY_CP_ONE_COMPLETED"}},
		},
	}
	entries := []session.ConversationEntry{
		{ID: "seq-1", TimelineSeq: 1, Kind: session.ConversationKindHumanMessage, Text: "SEQ_ONE_HUMAN_TEXT"},
		{ID: "seq-2", TimelineSeq: 2, Kind: session.ConversationKindAgentReply, Text: "SEQ_TWO_AGENT_TEXT"},
	}

	got := session.FormatInterleavedTimeline(checkpoints, entries, 1)
	require.NotEmpty(t, got)

	ordered := []string{
		"LEGACY_CP_ONE_COMPLETED",
		restoredWatermarkPrefix,
		"LEGACY_CP_TWO_COMPLETED",
		"SEQ_ONE_HUMAN_TEXT",
		"SEQ_TWO_AGENT_TEXT",
	}
	last := -1
	for _, marker := range ordered {
		idx := strings.Index(got, marker)
		require.NotEqual(t, -1, idx, "timeline must contain %q\n%s", marker, got)
		assert.Greater(t, idx, last, "timeline marker %q must appear after the previous marker\n%s", marker, got)
		last = idx
	}

	exactWatermark := "--- [Restored Workspace HEAD: Checkpoint #1 (sha-legacy-one) — uncommitted file edits after this point were rolled back on recovery, but all board messages below are authoritative and remain in effect] ---"
	assert.Contains(t, got, exactWatermark, "the recovery watermark must be byte-exact")
	assert.Contains(t, got, exactWatermark+"\n\n### Checkpoint #2 (epoch 1, sha sha-legacy-two)",
		"the watermark must sit immediately after the restored checkpoint block")
}

// TestBoardGate_RuntimeDrainsEmitOneEventPerMessage pins that interjections delivered during the
// turn (built-in PreToolUse and host-tool wrappers), not just pre-turn, feed the hard gate and emit
// exactly one event each.
func TestBoardGate_RuntimeDrainsEmitOneEventPerMessage(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{
		interjections: [][]session.HumanInterjection{
			nil,
			{{ID: "ij-view", Message: "IJ_VIEW_TEXT", WaitForConfirmation: false}},
			{{ID: "ij-host", Message: "IJ_HOST_TEXT", WaitForConfirmation: false}},
		},
	}
	board := &recordingBoardHooks{}
	collector := &eventCollector{}

	var viewOut runtime.PreToolUseOutput
	var rejected, posted, accepted runtime.ToolOutput
	sess := newScriptedSession("s-board-drains", runtime.SessionConfig{}, func(tctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		var err error
		viewOut, err = callBuiltInTool(tctx, s.cfg, "tc-1", "view", map[string]any{"path": "docs/architecture-contract.md"}, true)
		require.NoError(t, err)
		rejected, err = callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)
		posted, err = callHostTool(tctx, s.cfg, "tc-3", session.ToolSofaPostMessage, map[string]any{"message": "answered both messages"})
		require.NoError(t, err)
		accepted, err = callHostTool(tctx, s.cfg, "tc-4", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)
		return runtime.TurnSummary{FinalContent: "done"}, nil
	})
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:                opener,
		Prompt:                "work",
		Hooks:                 hooks,
		BoardHooks:            board,
		CheckpointEveryRounds: 5,
		OnEvent:               collector.collect,
	})
	require.NoError(t, err)

	assert.True(t, viewOut.Allow, "read-only tools stay available")
	assert.Contains(t, rejected.TextResultForLLM, "unanswered human board message(s) pending")
	assert.Contains(t, posted.TextResultForLLM, `"accepted":true`)
	assert.Contains(t, accepted.TextResultForLLM, `"accepted":true`)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)

	events := collector.snapshot()
	assert.Equal(t, []string{"IJ_VIEW_TEXT", "IJ_HOST_TEXT"}, eventTexts(events, runtime.EventHumanInterjection),
		"each in-turn interjection must emit exactly one event")
	assert.Equal(t, []string{"answered both messages"}, eventTexts(events, runtime.EventBoardMessage))
}

// TestBoardGate_AcceptedHumanHandoffClearsPendingCount pins that an accepted human handoff resolves
// the pending board obligation from a non-zero count instead of leaking it into the next epoch.
func TestBoardGate_AcceptedHumanHandoffClearsPendingCount(t *testing.T) {
	t.Run("pause_for_human", func(t *testing.T) {
		ctx := context.Background()
		board := &recordingBoardHooks{}
		var rejected, paused runtime.ToolOutput
		sess := newScriptedSession("s-board-pause", runtime.SessionConfig{}, func(tctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			var err error
			rejected, err = callHostTool(tctx, s.cfg, "tc-1", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
			require.NoError(t, err)
			paused, err = callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaPauseForHuman, map[string]any{"reason": "awaiting human confirmation"})
			require.NoError(t, err)
			return runtime.TurnSummary{FinalContent: "waiting"}, nil
		})
		opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
			sess.cfg = cfg
			return sess, nil
		}}

		res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
			Opener:                     opener,
			Prompt:                     "work",
			BoardHooks:                 board,
			InitialUnrepliedHumanCount: 1,
			CheckpointEveryRounds:      5,
		})
		require.NoError(t, err)
		assert.Contains(t, rejected.TextResultForLLM, "unanswered human board message(s) pending")
		assert.Contains(t, paused.TextResultForLLM, `"accepted":true`)
		assert.Equal(t, session.OutcomeWaitingHuman, res.Outcome.Status)
		assert.Empty(t, board.Messages())
	})

	t.Run("request_decision", func(t *testing.T) {
		ctx := context.Background()
		board := &recordingBoardHooks{}
		var rejected, decided runtime.ToolOutput
		sess := newScriptedSession("s-board-decision", runtime.SessionConfig{}, func(tctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			var err error
			rejected, err = callHostTool(tctx, s.cfg, "tc-1", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
			require.NoError(t, err)
			decided, err = callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaRequestDecision, map[string]any{
				"question": "Which rollout window?",
				"context":  "The release calendar has two free windows and the rollout guard needs one.",
			})
			require.NoError(t, err)
			return runtime.TurnSummary{FinalContent: "waiting"}, nil
		})
		opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
			sess.cfg = cfg
			return sess, nil
		}}

		res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
			Opener:                     opener,
			Prompt:                     "work",
			BoardHooks:                 board,
			InitialUnrepliedHumanCount: 1,
			CheckpointEveryRounds:      5,
		})
		require.NoError(t, err)
		assert.Contains(t, rejected.TextResultForLLM, "unanswered human board message(s) pending")
		assert.Contains(t, decided.TextResultForLLM, `"accepted":true`)
		assert.Equal(t, session.OutcomeWaitingHuman, res.Outcome.Status)
		require.NotNil(t, res.Outcome.DecisionRequest)
		assert.Equal(t, "Which rollout window?", res.Outcome.DecisionRequest.Question)
		assert.Empty(t, board.Messages())
	})
}

// TestSofaPostMessage_InvalidArgumentsPreservePendingCount pins that rejected replies never reset
// the hard gate or emit a board event.
func TestSofaPostMessage_InvalidArgumentsPreservePendingCount(t *testing.T) {
	ctx := context.Background()
	board := &recordingBoardHooks{}
	collector := &eventCollector{}

	var generated, missing, blank, unknown, rejected, posted, accepted runtime.ToolOutput
	sess := newScriptedSession("s-board-invalid", runtime.SessionConfig{}, func(tctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		var err error
		generated, err = callHostToolRaw(tctx, s.cfg, "tc-1", session.ToolSofaPostMessage, []byte(`{"message": `))
		require.NoError(t, err)
		missing, err = callHostTool(tctx, s.cfg, "tc-2", session.ToolSofaPostMessage, map[string]any{})
		require.NoError(t, err)
		blank, err = callHostTool(tctx, s.cfg, "tc-3", session.ToolSofaPostMessage, map[string]any{"message": "  \n\t "})
		require.NoError(t, err)
		unknown, err = callHostTool(tctx, s.cfg, "tc-4", session.ToolSofaPostMessage, map[string]any{"message": "ignored", "unexpected": 1})
		require.NoError(t, err)
		rejected, err = callHostTool(tctx, s.cfg, "tc-5", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)
		posted, err = callHostTool(tctx, s.cfg, "tc-6", session.ToolSofaPostMessage, map[string]any{"message": "final reply"})
		require.NoError(t, err)
		accepted, err = callHostTool(tctx, s.cfg, "tc-7", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)
		return runtime.TurnSummary{FinalContent: "done"}, nil
	})
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:                     opener,
		Prompt:                     "work",
		BoardHooks:                 board,
		InitialUnrepliedHumanCount: 1,
		CheckpointEveryRounds:      5,
		OnEvent:                    collector.collect,
	})
	require.NoError(t, err)

	for name, out := range map[string]runtime.ToolOutput{
		"malformed json": generated,
		"missing field":  missing,
		"blank message":  blank,
		"unknown field":  unknown,
	} {
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`, "%s must be rejected", name)
	}
	assert.Contains(t, rejected.TextResultForLLM, "unanswered human board message(s) pending",
		"rejected arguments must not clear the pending board gate")
	assert.Contains(t, posted.TextResultForLLM, `"accepted":true`)
	assert.Contains(t, accepted.TextResultForLLM, `"accepted":true`)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, []string{"final reply"}, board.Messages())

	events := collector.snapshot()
	assert.Equal(t, []string{"final reply"}, eventTexts(events, runtime.EventBoardMessage))
}
