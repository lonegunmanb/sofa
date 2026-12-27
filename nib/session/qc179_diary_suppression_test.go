package session

import (
	"context"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	qc179CheckpointDiaryMarker = "QC179_SUPPRESSED_CHECKPOINT_DIARY"
	qc179FallbackDiaryMarker   = "QC179_SUPPRESSED_FALLBACK_DIARY"
)

func qc179SuppressedWorkConfig(opener runtime.Opener) GenericPhaseConfig {
	return GenericPhaseConfig{
		Opener:       opener,
		BaseSession:  runtime.SessionConfig{ResumeSessionID: "expired-session", SystemPrompt: "BASE_SYSTEM_PROMPT"},
		Prompt:       "continue work",
		DiarySummary: qc179FallbackDiaryMarker,
		SessionRole:  "worker",
		Hooks:        &issue82Hooks{},
		Policy:       SessionPolicy{SuppressDiarySummary: true},
		InitialRecentDiaries: []TimelineCheckpoint{{
			Seq:   1,
			Diary: DiaryInput{Completed: []string{qc179CheckpointDiaryMarker}, NextSteps: []string{"continue"}},
		}},
	}
}

func TestSuppressDiarySummaryOnSessionNotFoundFallback(t *testing.T) {
	var turnPrompt string
	fresh := newIssue82Session("fresh-after-expired", func(ctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error) {
		turnPrompt = prompt
		return issue82CompleteWork(t, ctx, s)
	})
	opener := &recentDiaryFallbackOpener{sessions: []*issue82Session{fresh}}

	res, err := runGenericWorkPhase(context.Background(), qc179SuppressedWorkConfig(opener))
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	require.Len(t, opener.configs, 2)
	freshCfg := opener.configs[1]
	assert.Empty(t, freshCfg.ResumeSessionID)
	assert.NotContains(t, freshCfg.SystemPrompt, qc179CheckpointDiaryMarker)
	assert.NotContains(t, freshCfg.SystemPrompt, qc179FallbackDiaryMarker)
	assert.NotContains(t, freshCfg.SystemPrompt, "## Recent Checkpoint Diaries")
	assert.NotContains(t, turnPrompt, qc179CheckpointDiaryMarker)
	assert.NotContains(t, turnPrompt, qc179FallbackDiaryMarker)
}

func TestSuppressDiarySummaryOnCorruptedHistoryRecovery(t *testing.T) {
	poisoned := newIssue82Session("poisoned-suppressed", func(ctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
		out := issue82CallHost(t, ctx, s.cfg, "tc-suppressed-ckpt", DefaultProtocolToolNames().Checkpoint, map[string]any{
			"completed":  []string{qc179CheckpointDiaryMarker},
			"next_steps": []string{"continue after recovery"},
		})
		require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
		return runtime.TurnSummary{}, issue82HarnessError(400, runtime.ErrorCategoryInternal,
			"Expected thinking or redacted_thinking block before the assistant message")
	})
	var turnPrompt string
	replacement := newIssue82Session("fresh-after-corruption", func(ctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error) {
		turnPrompt = prompt
		return issue82CompleteWork(t, ctx, s)
	})
	opener := &issue82Opener{sessions: []*issue82Session{poisoned, replacement}}
	cfg := qc179SuppressedWorkConfig(opener)
	cfg.BaseSession = runtime.SessionConfig{
		SessionID:       "stale-session-id",
		ResumeSessionID: "resumed-history",
		SystemPrompt:    "BASE_SYSTEM_PROMPT",
	}

	res, err := runGenericWorkPhase(context.Background(), cfg)
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, "fresh-after-corruption", res.SessionID)
	require.Len(t, opener.opened, 2)
	freshCfg := opener.opened[1]
	assert.Empty(t, freshCfg.SessionID)
	assert.Empty(t, freshCfg.ResumeSessionID)
	assert.Contains(t, freshCfg.SystemPrompt, sessionRecoveryHandoffNote)
	assert.NotContains(t, freshCfg.SystemPrompt, qc179CheckpointDiaryMarker)
	assert.NotContains(t, freshCfg.SystemPrompt, qc179FallbackDiaryMarker)
	assert.NotContains(t, freshCfg.SystemPrompt, "## Recent Checkpoint Diaries")
	assert.NotContains(t, turnPrompt, qc179CheckpointDiaryMarker)
	assert.NotContains(t, turnPrompt, qc179FallbackDiaryMarker)
}

func TestSuppressDiarySummaryOnPassiveCompactionAdvisory(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{
		SessionRole: "worker",
		Policy:      SessionPolicy{SuppressDiarySummary: true},
		InitialRecentDiaries: []TimelineCheckpoint{{
			Seq:   1,
			Diary: DiaryInput{Completed: []string{qc179CheckpointDiaryMarker}},
		}},
	})
	gen := gates.SessionGeneration()
	require.True(t, gates.ObserveSessionEvent(gen, runtime.Event{Kind: runtime.EventCompactionCompleted}))
	gates.EnqueueCompactionRecoverySnapshot()
	out, err := gates.PreToolUse(context.Background(), runtime.PreToolUseInput{
		ToolCallID: "qc179-compaction-advisory",
		ToolName:   "write_file",
		Category:   runtime.ToolCategoryWrite,
	})
	require.NoError(t, err)
	require.True(t, out.Allow, out.DenyReason)
	assert.NotContains(t, out.AdditionalContext, qc179CheckpointDiaryMarker)
	assert.NotContains(t, out.AdditionalContext, qc179FallbackDiaryMarker)
	assert.NotContains(t, out.AdditionalContext, "## Recent Checkpoint Diaries")
}

func TestSuppressDiarySummaryOnContextHandoffCompaction(t *testing.T) {
	hooks := &handoffTestHooks{checkpointResult: CheckpointResult{NoChanges: true}}
	probe := &handoffWorkspaceProbe{snapshot: WorkspaceSnapshot{Digest: "qc179-handoff"}}
	sess1 := newHandoffTestSession("qc179-handoff-1", func(
		ctx context.Context,
		s *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		onEvent func(runtime.Event),
	) (runtime.TurnSummary, error) {
		onEvent(handoffPressureEvent(164000, 200000, 0.82))
		out, err := handoffInvokeHost(ctx, cfg, "qc179-ckpt", DefaultProtocolToolNames().Checkpoint, map[string]any{
			"completed":  []string{qc179CheckpointDiaryMarker},
			"next_steps": []string{"continue in fresh session"},
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("checkpoint failed: %s", out.TextResultForLLM)
		}
		return s.waitAborted(ctx)
	})
	sess2 := newHandoffTestSession("qc179-handoff-2", func(
		ctx context.Context,
		_ *handoffTestSession,
		cfg runtime.SessionConfig,
		_ string,
		_ func(runtime.Event),
	) (runtime.TurnSummary, error) {
		out, err := handoffInvokeHost(ctx, cfg, "qc179-complete", DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "handoff complete",
		})
		if err != nil {
			return runtime.TurnSummary{}, err
		}
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, handoffTestFailure("complete work failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{TurnID: "qc179-handoff-turn-2", FinalContent: "done"}, nil
	})
	opener := &handoffTestOpener{
		caps:     withV2TestCapabilities(runtime.Capabilities{HarnessName: "qc179-handoff", SupportsPostToolContext: true}),
		sessions: []*handoffTestSession{sess1, sess2},
	}
	res, err := runGenericWorkPhase(context.Background(), GenericPhaseConfig{
		Opener:               opener,
		BaseSession:          runtime.SessionConfig{SystemPrompt: "BASE_SYSTEM_PROMPT"},
		Prompt:               "Original task goal",
		DiarySummary:         qc179FallbackDiaryMarker,
		WorkspaceProbe:       probe,
		Hooks:                hooks,
		SessionRole:          "worker",
		Policy:               SessionPolicy{SuppressDiarySummary: true},
		InitialRecentDiaries: []TimelineCheckpoint{{Seq: 1, Diary: DiaryInput{Completed: []string{qc179CheckpointDiaryMarker}}}},
		SessionCloseTimeout:  time.Second,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	require.Equal(t, 2, opener.openCount())
	configs := opener.openConfigs()
	assert.NotContains(t, configs[1].SystemPrompt, qc179CheckpointDiaryMarker)
	assert.NotContains(t, configs[1].SystemPrompt, qc179FallbackDiaryMarker)
	handoffPrompt := sess2.promptAt(0)
	assert.NotContains(t, handoffPrompt, qc179CheckpointDiaryMarker)
	assert.NotContains(t, handoffPrompt, qc179FallbackDiaryMarker)
	assert.NotContains(t, handoffPrompt, "## Recent Checkpoint Diaries")
}
