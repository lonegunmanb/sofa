package session

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFormatRecentDiarySummaryEmptyInput(t *testing.T) {
	assert.Empty(t, FormatRecentDiarySummary(nil))
	assert.Empty(t, FormatRecentDiarySummary([]CheckpointDiary{}))
	assert.Empty(t, FormatRecentDiarySummary([]CheckpointDiary{{Seq: 1}, {Seq: 2, Completed: []string{"   "}}}))
}

func TestFormatRecentDiarySummarySelectsLatestTwoChronologically(t *testing.T) {
	entries := []CheckpointDiary{
		{Seq: 1, Completed: []string{"COMPLETED_ONE"}, NextSteps: []string{"NEXT_ONE"}},
		{Seq: 2, Completed: []string{"COMPLETED_TWO"}, NextSteps: []string{"NEXT_TWO"}},
		{Seq: 3, Completed: []string{"COMPLETED_THREE"}, NextSteps: []string{"NEXT_THREE"}},
		{Seq: 4, Completed: []string{"COMPLETED_FOUR"}, NextSteps: []string{"NEXT_FOUR"}},
	}

	out := FormatRecentDiarySummary(entries)
	assert.Contains(t, out, "## Recent Checkpoint Diaries")
	assert.Contains(t, out, "Checkpoint #3")
	assert.Contains(t, out, "Checkpoint #4")
	assert.Contains(t, out, "COMPLETED_THREE")
	assert.Contains(t, out, "NEXT_THREE")
	assert.Contains(t, out, "COMPLETED_FOUR")
	assert.Contains(t, out, "NEXT_FOUR")
	assert.NotContains(t, out, "COMPLETED_ONE")
	assert.NotContains(t, out, "COMPLETED_TWO")
	assert.Less(t, strings.Index(out, "Checkpoint #3"), strings.Index(out, "Checkpoint #4"),
		"selected diaries must render oldest-to-newest")

	custom := FormatRecentDiarySummaryWithLimit(entries, 1, DefaultRecentDiaryMaxBytes)
	assert.Contains(t, custom, "COMPLETED_FOUR")
	assert.NotContains(t, custom, "COMPLETED_THREE")
}

func TestFormatRecentDiarySummaryRendersOptionalSectionsAndNormalizesWhitespace(t *testing.T) {
	entries := []CheckpointDiary{{
		Seq:       7,
		Completed: []string{"  did   the\nwork  "},
		NextSteps: []string{"continue"},
		Decisions: []string{"use bounded window"},
		Blockers:  []string{"needs review"},
		Notes:     []string{"hypothesis: fast", "test: green"},
	}}

	out := FormatRecentDiarySummary(entries)
	assert.Contains(t, out, "did the work")
	assert.NotContains(t, out, "did   the")
	assert.Contains(t, out, "- Completed:")
	assert.Contains(t, out, "- Next Steps:")
	assert.Contains(t, out, "- Decisions:")
	assert.Contains(t, out, "- Blockers:")
	assert.Contains(t, out, "- Notes:")
	assert.Contains(t, out, "use bounded window")
	assert.Contains(t, out, "needs review")
	assert.Contains(t, out, "hypothesis: fast")

	minimal := FormatRecentDiarySummary([]CheckpointDiary{{Seq: 8, Completed: []string{"only done"}, NextSteps: []string{"only next"}}})
	assert.NotContains(t, minimal, "Decisions:")
	assert.NotContains(t, minimal, "Blockers:")
	assert.NotContains(t, minimal, "Notes:")
}

func TestFormatRecentDiarySummaryEnforcesUTF8ByteBudget(t *testing.T) {
	hugeMultibyte := strings.Repeat("实现代码", 2000)
	entries := []CheckpointDiary{
		{Seq: 1, Completed: []string{"OLD_MARKER"}, NextSteps: []string{"OLD_NEXT"}},
		{Seq: 2, Completed: []string{hugeMultibyte}, NextSteps: []string{"NEWEST_NEXT_STEP"}},
	}

	out := FormatRecentDiarySummary(entries)
	assert.LessOrEqual(t, len(out), DefaultRecentDiaryMaxBytes)
	assert.True(t, utf8.ValidString(out), "truncated diary summary must remain valid UTF-8")
	assert.Contains(t, out, "NEWEST_NEXT_STEP", "newest next_steps must survive truncation")
	assert.Contains(t, out, "Checkpoint #2")

	custom := FormatRecentDiarySummaryWithLimit(entries, 2, 256)
	assert.LessOrEqual(t, len(custom), 256)
	assert.True(t, utf8.ValidString(custom))

	tiny := FormatRecentDiarySummaryWithLimit(entries, 2, 11)
	assert.LessOrEqual(t, len(tiny), 11)
	assert.True(t, utf8.ValidString(tiny))

	assert.Empty(t, FormatRecentDiarySummaryWithLimit(entries, 0, DefaultRecentDiaryMaxBytes))
	assert.Empty(t, FormatRecentDiarySummaryWithLimit(entries, 2, 0))
	assert.Equal(t, out, FormatRecentDiarySummaryWithLimit(entries, DefaultRecentDiaryMaxEntries, DefaultRecentDiaryMaxBytes))
}

func TestFormatHandoffDiarySummary_Preserves12KiBCoordinates(t *testing.T) {
	items := make([]string, 0, 100)
	for i := 0; i < 100; i++ {
		items = append(items, fmt.Sprintf(
			"nib/session/fact_ledger.go:%04d:func (l *ExecutionFactLedger) coordinate_%03d(argsJSON []byte, commandPreview string) error",
			i+100, i,
		))
	}
	lastCoordinate := items[len(items)-1]
	require.Greater(t, len(strings.Join(items, " ")), 12*1024)
	entries := []CheckpointDiary{{Seq: 9, NextSteps: items}}

	regular := FormatRecentDiarySummary(entries)
	assert.LessOrEqual(t, len(regular), DefaultRecentDiaryMaxBytes)
	assert.Contains(t, regular, "[truncated]")
	assert.NotContains(t, regular, lastCoordinate)

	handoff := FormatHandoffDiarySummary(entries)
	assert.Greater(t, len(handoff), 12*1024)
	assert.LessOrEqual(t, len(handoff), DefaultHandoffDiaryMaxBytes)
	assert.True(t, utf8.ValidString(handoff))
	assert.Contains(t, handoff, "## Recent Checkpoint Diaries")
	assert.Contains(t, handoff, items[0])
	assert.Contains(t, handoff, lastCoordinate)
	assert.NotContains(t, handoff, "[truncated]")
}

func TestCheckpointDiaryConversionsMapExistingDiaryFields(t *testing.T) {
	input := DiaryInput{
		Completed:     []string{"done"},
		Hypotheses:    []string{"hyp"},
		Decisions:     []string{"dec"},
		TestEvidence:  []string{"test"},
		OpenQuestions: []string{"question"},
		NextSteps:     []string{"next"},
	}

	got := CheckpointDiaryFromInput(9, input)
	assert.Equal(t, uint64(9), got.Seq)
	assert.Equal(t, []string{"done"}, got.Completed)
	assert.Equal(t, []string{"next"}, got.NextSteps)
	assert.Equal(t, []string{"dec"}, got.Decisions)
	assert.Equal(t, []string{"question"}, got.Blockers)
	assert.Contains(t, got.Notes, "hyp")
	assert.Contains(t, got.Notes, "test")

	fromTimeline := CheckpointDiaryFromTimeline(TimelineCheckpoint{Seq: 3, Diary: input})
	assert.Equal(t, uint64(3), fromTimeline.Seq)
	assert.Equal(t, got.Completed, fromTimeline.Completed)

	fromRecord := CheckpointDiaryFromRecord(nibcheckpoint.CheckpointEnvelope{Seq: 4, Diary: input})
	assert.Equal(t, uint64(4), fromRecord.Seq)
	assert.Equal(t, got.NextSteps, fromRecord.NextSteps)
}

func TestAppendRecentDiarySummaryIfMissingDeduplicatesCoveredEntries(t *testing.T) {
	entries := []CheckpointDiary{
		{Seq: 1, Completed: []string{"ALREADY_THERE"}, NextSteps: []string{"ALREADY_NEXT"}},
		{Seq: 2, Completed: []string{"MISSING_ENTRY"}, NextSteps: []string{"MISSING_NEXT"}},
	}

	prompt := "Existing timeline with ALREADY_THERE and ALREADY_NEXT"
	got := AppendRecentDiarySummaryIfMissing(prompt, entries)
	assert.Equal(t, 1, strings.Count(got, "ALREADY_THERE"), "covered diary entries must not be duplicated")
	assert.Equal(t, 1, strings.Count(got, "ALREADY_NEXT"))
	assert.Contains(t, got, "MISSING_ENTRY")
	assert.Contains(t, got, "MISSING_NEXT")
	assert.Contains(t, got, "Checkpoint #2")

	covered := AppendRecentDiarySummaryIfMissing(prompt, entries[:1])
	assert.Equal(t, prompt, covered)
	assert.Equal(t, prompt, AppendRecentDiarySummaryIfMissing(prompt, nil))
}

func TestGateControllerTracksLatestTwoWorkDiariesAndExemptsReadOnlyRoles(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{
		SessionRole: "worker",
		InitialRecentDiaries: []TimelineCheckpoint{
			{Seq: 1, Diary: DiaryInput{Completed: []string{"SEED_OLD"}}},
			{Seq: 2, Diary: DiaryInput{Completed: []string{"SEED_ONE"}}},
			{Seq: 3, Diary: DiaryInput{Completed: []string{"SEED_TWO"}}},
		},
	})
	seeded := gates.RecentDiarySummary()
	assert.Contains(t, seeded, "SEED_ONE")
	assert.Contains(t, seeded, "SEED_TWO")
	assert.NotContains(t, seeded, "SEED_OLD")

	gates.completeCheckpoint(DiaryInput{
		Completed: []string{"FRESH_CHECKPOINT"},
		NextSteps: []string{"FRESH_NEXT"},
	}, CheckpointResult{})
	latest := gates.RecentDiarySummary()
	assert.Contains(t, latest, "SEED_TWO")
	assert.Contains(t, latest, "FRESH_CHECKPOINT")
	assert.Contains(t, latest, "FRESH_NEXT")
	assert.NotContains(t, latest, "SEED_ONE")
	assert.Contains(t, latest, "Checkpoint #4", "submitted diaries must continue the restored sequence")

	for _, role := range []string{"qc", " QC ", "expert1", "EXPERT2"} {
		t.Run(role, func(t *testing.T) {
			readOnly := newTestGateController(GateControllerConfig{
				SessionRole:            role,
				ReadOnlyCheckpointRole: true,
				InitialRecentDiaries: []TimelineCheckpoint{
					{Seq: 1, Diary: DiaryInput{Completed: []string{"ROLE_SEEDED_SECRET"}}},
				},
			})
			assert.Empty(t, readOnly.RecentDiarySummary())
			assert.Empty(t, readOnly.RecentDiaries())
			readOnly.completeCheckpoint(DiaryInput{
				Completed: []string{"ROLE_SUBMITTED_SECRET"},
				NextSteps: []string{"ROLE_NEXT"},
			}, CheckpointResult{})
			assert.Empty(t, readOnly.RecentDiarySummary())
		})
	}

	switched := newTestGateController(GateControllerConfig{
		InitialRecentDiaries: []TimelineCheckpoint{{Seq: 1, Diary: DiaryInput{Completed: []string{"SWITCH_SECRET"}}}},
	})
	require.NotEmpty(t, switched.RecentDiarySummary())
	switched.SetReadOnlyCheckpointRole(true)
	assert.Empty(t, switched.RecentDiarySummary())
}

func TestCheckpointWatchdogGuidanceIncludesBoundedRecentDiaries(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{
		SessionRole:                     "worker",
		NoChangeCheckpointSoftThreshold: 2,
		NoChangeCheckpointHardThreshold: 3,
	})

	below := gates.completeCheckpoint(DiaryInput{
		Completed: []string{"WATCHDOG_ONE"},
		NextSteps: []string{"WATCHDOG_NEXT_ONE"},
	}, CheckpointResult{NoChanges: true})
	assert.Empty(t, below.Warning)
	assert.Empty(t, below.Guidance)

	soft := gates.completeCheckpoint(DiaryInput{
		Completed: []string{"WATCHDOG_TWO"},
		NextSteps: []string{"WATCHDOG_NEXT_TWO"},
	}, CheckpointResult{NoChanges: true})
	require.NotEmpty(t, soft.Warning)
	require.NotEmpty(t, soft.Guidance)
	assert.Contains(t, soft.Guidance, noChangeSoftGuidance())
	assert.Contains(t, soft.Guidance, "WATCHDOG_ONE")
	assert.Contains(t, soft.Guidance, "WATCHDOG_TWO")
	assert.Contains(t, soft.Guidance, "WATCHDOG_NEXT_TWO")
	assert.LessOrEqual(t, len(soft.Guidance), len(noChangeSoftGuidance())+2+DefaultRecentDiaryMaxBytes)

	hard := gates.completeCheckpoint(DiaryInput{
		Completed: []string{"WATCHDOG_THREE"},
		NextSteps: []string{"WATCHDOG_NEXT_THREE"},
	}, CheckpointResult{NoChanges: true})
	require.NotEmpty(t, hard.Warning)
	assert.Contains(t, hard.Guidance, gates.noChangeHardGuidance())
	assert.Contains(t, hard.Guidance, "WATCHDOG_TWO")
	assert.Contains(t, hard.Guidance, "WATCHDOG_THREE")
	assert.NotContains(t, hard.Guidance, "WATCHDOG_ONE")

	readOnly := newTestGateController(GateControllerConfig{
		SessionRole:                     "expert1",
		ReadOnlyCheckpointRole:          true,
		NoChangeCheckpointSoftThreshold: 1,
		NoChangeCheckpointHardThreshold: 1,
	})
	report := readOnly.completeCheckpoint(DiaryInput{
		Completed: []string{"EXEMPT_SECRET"},
		NextSteps: []string{"EXEMPT_NEXT"},
	}, CheckpointResult{NoChanges: true})
	assert.Zero(t, report.Count)
	assert.Empty(t, report.Warning)
	assert.Empty(t, report.Guidance)
}

func TestWorkSessionContinuationReinjectsLatestTwoDiaries(t *testing.T) {
	ctx := context.Background()
	hooks := &issue82Hooks{}
	var secondPrompt string
	sess := newIssue82Session("work-continuation")
	sess.turns = []issue82Turn{
		func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
			for i := 1; i <= 3; i++ {
				out := issue82CallHost(t, tctx, s.cfg, fmt.Sprintf("tc-ckpt-%d", i), DefaultProtocolToolNames().Checkpoint, map[string]any{
					"completed":  []string{fmt.Sprintf("CONT_COMPLETED_%d", i)},
					"next_steps": []string{fmt.Sprintf("CONT_NEXT_%d", i)},
				})
				require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
			}
			return runtime.TurnSummary{FinalContent: "checkpointed progress"}, nil
		},
		func(tctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error) {
			secondPrompt = prompt
			return issue82CompleteWork(t, tctx, s)
		},
	}
	opener := &issue82Opener{sessions: []*issue82Session{sess}}

	res, err := runGenericWorkPhase(ctx, GenericPhaseConfig{
		Opener:                opener,
		Prompt:                "start work",
		Hooks:                 hooks,
		SessionRole:           "worker",
		CheckpointEveryRounds: 100,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	require.NotEmpty(t, secondPrompt)
	assert.Contains(t, secondPrompt, "## Recent Checkpoint Diaries")
	assert.Contains(t, secondPrompt, "CONT_COMPLETED_2")
	assert.Contains(t, secondPrompt, "CONT_NEXT_2")
	assert.Contains(t, secondPrompt, "CONT_COMPLETED_3")
	assert.Contains(t, secondPrompt, "CONT_NEXT_3")
	assert.NotContains(t, secondPrompt, "CONT_COMPLETED_1")
}

func TestWorkCorruptedHistoryRecoveryReinjectsBoundedLatestTwoDiaries(t *testing.T) {
	ctx := context.Background()
	huge := strings.Repeat("恢复上下文", 1500)
	poisoned := newIssue82Session("poisoned-diary")
	poisoned.turns = []issue82Turn{
		func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
			diaries := []map[string]any{
				{"completed": []string{"RECOVERY_OLD"}, "next_steps": []string{"RECOVERY_OLD_NEXT"}},
				{"completed": []string{"RECOVERY_ONE"}, "next_steps": []string{"RECOVERY_ONE_NEXT"}},
				{"completed": []string{"RECOVERY_TWO"}, "next_steps": []string{"RECOVERY_LATEST_NEXT"}},
			}
			diaries[2]["completed"] = []string{huge}
			for i, payload := range diaries {
				out := issue82CallHost(t, tctx, s.cfg, fmt.Sprintf("tc-rec-ckpt-%d", i), DefaultProtocolToolNames().Checkpoint, payload)
				require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
			}
			return runtime.TurnSummary{}, issue82HarnessError(400, runtime.ErrorCategoryInternal,
				"Expected thinking or redacted_thinking block before the assistant message")
		},
	}
	replacement := newIssue82Session("fresh-diary", func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
		return issue82CompleteWork(t, tctx, s)
	})
	opener := &issue82Opener{sessions: []*issue82Session{poisoned, replacement}}

	_, err := runGenericWorkPhase(ctx, GenericPhaseConfig{
		Opener:       opener,
		BaseSession:  runtime.SessionConfig{SessionID: "stale", ResumeSessionID: "resumed-history", SystemPrompt: "BASE_SYSTEM_PROMPT"},
		Prompt:       "finish the task",
		DiarySummary: "STALE_FALLBACK_DIARY",
		Hooks:        &issue82Hooks{},
		SessionRole:  "worker",
	})
	require.NoError(t, err)
	require.Len(t, opener.opened, 2)
	freshCfg := opener.opened[1]
	assert.Contains(t, freshCfg.SystemPrompt, "## Recent Checkpoint Diaries")
	assert.Contains(t, freshCfg.SystemPrompt, "RECOVERY_ONE")
	assert.Contains(t, freshCfg.SystemPrompt, "RECOVERY_ONE_NEXT")
	assert.Contains(t, freshCfg.SystemPrompt, "RECOVERY_LATEST_NEXT")
	assert.NotContains(t, freshCfg.SystemPrompt, "RECOVERY_OLD")
	assert.NotContains(t, freshCfg.SystemPrompt, "STALE_FALLBACK_DIARY")
	assert.Contains(t, freshCfg.SystemPrompt, sessionRecoveryHandoffNote)
	diaryStart := strings.Index(freshCfg.SystemPrompt, "## Recent Checkpoint Diaries")
	handoffStart := strings.Index(freshCfg.SystemPrompt, "## Corrupted Session Handoff")
	require.GreaterOrEqual(t, diaryStart, 0)
	require.Greater(t, handoffStart, diaryStart)
	section := strings.TrimSpace(freshCfg.SystemPrompt[diaryStart:handoffStart])
	assert.LessOrEqual(t, len(section), DefaultRecentDiaryMaxBytes)
	assert.True(t, utf8.ValidString(section))
}

type recentDiaryFallbackOpener struct {
	mu       sync.Mutex
	configs  []runtime.SessionConfig
	sessions []*issue82Session
}

func (o *recentDiaryFallbackOpener) Capabilities(context.Context) (runtime.Capabilities, error) {
	return withV2TestCapabilities(runtime.Capabilities{HarnessName: "recent-diary-fallback"}), nil
}

func (o *recentDiaryFallbackOpener) Open(_ context.Context, cfg runtime.SessionConfig) (runtime.Session, error) {
	o.mu.Lock()
	o.configs = append(o.configs, cfg)
	attempt := len(o.configs) - 1
	o.mu.Unlock()
	if attempt == 0 {
		return nil, &runtime.HarnessError{Category: runtime.ErrorCategorySessionNotFound, Message: "session not found"}
	}
	sess := o.sessions[0]
	sess.cfg = cfg
	return sess, nil
}

func TestWorkSessionNotFoundFallbackInjectsRecentDiarySummary(t *testing.T) {
	ctx := context.Background()
	var prompt string
	sess := newIssue82Session("replacement-after-not-found", func(tctx context.Context, s *issue82Session, p string) (runtime.TurnSummary, error) {
		prompt = p
		return issue82CompleteWork(t, tctx, s)
	})
	opener := &recentDiaryFallbackOpener{sessions: []*issue82Session{sess}}

	res, err := runGenericWorkPhase(ctx, GenericPhaseConfig{
		Opener:       opener,
		BaseSession:  runtime.SessionConfig{ResumeSessionID: "missing-session", SystemPrompt: "BASE_SYSTEM_PROMPT"},
		Prompt:       "continue work",
		DiarySummary: "STALE_FALLBACK_DIARY",
		Hooks:        &issue82Hooks{},
		SessionRole:  "worker",
		InitialRecentDiaries: []TimelineCheckpoint{
			{Seq: 1, Diary: DiaryInput{Completed: []string{"NOT_FOUND_OLD"}, NextSteps: []string{"NOT_FOUND_OLD_NEXT"}}},
			{Seq: 2, Diary: DiaryInput{Completed: []string{"NOT_FOUND_ONE"}, NextSteps: []string{"NOT_FOUND_ONE_NEXT"}}},
			{Seq: 3, Diary: DiaryInput{Completed: []string{"NOT_FOUND_TWO"}, NextSteps: []string{"NOT_FOUND_TWO_NEXT"}}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	require.Len(t, opener.configs, 2)
	fallbackCfg := opener.configs[1]
	assert.Empty(t, fallbackCfg.ResumeSessionID)
	assert.Contains(t, fallbackCfg.SystemPrompt, "NOT_FOUND_ONE")
	assert.Contains(t, fallbackCfg.SystemPrompt, "NOT_FOUND_TWO")
	assert.Contains(t, fallbackCfg.SystemPrompt, "NOT_FOUND_TWO_NEXT")
	assert.NotContains(t, fallbackCfg.SystemPrompt, "NOT_FOUND_OLD")
	assert.NotContains(t, fallbackCfg.SystemPrompt, "STALE_FALLBACK_DIARY")
	assert.NotContains(t, prompt, "NOT_FOUND_TWO", "the summary already in SystemPrompt must not be duplicated in the turn prompt")
}

func TestStallAndTransportContinuationIncludeRecentDiarySummary(t *testing.T) {
	t.Run("stall", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{
			SessionRole: "worker",
			InitialRecentDiaries: []TimelineCheckpoint{{
				Seq: 1,
				Diary: DiaryInput{
					Completed: []string{"STALL_COMPLETED"},
					NextSteps: []string{"STALL_NEXT"},
				},
			}},
		})
		exec := newCancelTestExecutor(t, 1)
		sess := &cancelFakeSession{
			turn1: blockedTurn,
			turn2: turnTwoSucceeds("recovered"),
		}
		summary, _, err := runTurnWithTestGuard(t, context.Background(), exec, sess, "start", WatchdogTurnOptions{
			Gates:            gates,
			StallTimeout:     30 * time.Millisecond,
			CheckInterval:    5 * time.Millisecond,
			AbortGracePeriod: 20 * time.Millisecond,
		})
		require.NoError(t, err)
		assert.Equal(t, "recovered", summary.FinalContent)
		resumedPrompt := sess.PromptAt(1)
		assert.Contains(t, resumedPrompt, defaultContinuationPrompt)
		assert.Contains(t, resumedPrompt, "## Recent Checkpoint Diaries")
		assert.Contains(t, resumedPrompt, "STALL_COMPLETED")
		assert.Contains(t, resumedPrompt, "STALL_NEXT")
	})

	t.Run("transport reopen", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{
			SessionRole: "worker",
			InitialRecentDiaries: []TimelineCheckpoint{{
				Seq: 1,
				Diary: DiaryInput{
					Completed: []string{"TRANSPORT_COMPLETED"},
					NextSteps: []string{"TRANSPORT_NEXT"},
				},
			}},
		})
		exec, _ := newTransportRetryExecutor(t, 2, 2)
		first := &transportTestSession{
			id:         "sess-1",
			turnErrors: []error{status.Error(codes.Unavailable, "error reading from server: EOF")},
		}
		resumed := &transportTestSession{id: "sess-2"}
		_, err := exec.RunTurnWithRetryAndWatchdog(context.Background(), first, "start", WatchdogTurnOptions{
			Gates: gates,
			Reopen: func(_ context.Context, _ string) (runtime.Session, error) {
				return resumed, nil
			},
		})
		require.NoError(t, err)
		_, _, _, prompts := resumed.snapshot()
		require.Len(t, prompts, 1)
		assert.Contains(t, prompts[0], defaultContinuationPrompt)
		assert.Contains(t, prompts[0], "TRANSPORT_COMPLETED")
		assert.Contains(t, prompts[0], "TRANSPORT_NEXT")
	})
}

func TestReadOnlyRolesNeverReceiveRecentDiarySummaries(t *testing.T) {
	for _, role := range []string{"qc", "expert1", "expert2", " EXPERT1 "} {
		t.Run(role, func(t *testing.T) {
			gates := newTestGateController(GateControllerConfig{
				SessionRole:            role,
				ReadOnlyCheckpointRole: true,
				InitialRecentDiaries: []TimelineCheckpoint{{
					Seq: 1,
					Diary: DiaryInput{
						Completed: []string{"READONLY_SECRET_COMPLETED"},
						NextSteps: []string{"READONLY_SECRET_NEXT"},
					},
				}},
			})
			recovery := newSessionRecovery(nil, runtime.SessionConfig{}, func() string { return "READONLY_FALLBACK_SECRET" }, nil, gates, false, nil, nil)
			recovery.sessionRole = role
			prompt := recovery.recoveryPrompt()
			assert.NotContains(t, prompt, "READONLY_SECRET_COMPLETED")
			assert.NotContains(t, prompt, "READONLY_SECRET_NEXT")
			assert.NotContains(t, prompt, "READONLY_FALLBACK_SECRET")

			sess := newIssue82Session("readonly-" + strings.TrimSpace(role))
			sess.turns = []issue82Turn{
				func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
					out := issue82CallHost(t, tctx, s.cfg, "tc-ro-ckpt", DefaultProtocolToolNames().Checkpoint, map[string]any{
						"completed":  []string{"READONLY_SUBMITTED_COMPLETED"},
						"next_steps": []string{"READONLY_SUBMITTED_NEXT"},
					})
					require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
					return runtime.TurnSummary{FinalContent: "readonly checkpointed"}, nil
				},
				func(tctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error) {
					assert.NotContains(t, prompt, "READONLY_SECRET_COMPLETED")
					assert.NotContains(t, prompt, "READONLY_SUBMITTED_COMPLETED")
					assert.NotContains(t, prompt, "## Recent Checkpoint Diaries")
					return issue82CompleteWork(t, tctx, s)
				},
			}
			opener := &issue82Opener{sessions: []*issue82Session{sess}}
			_, err := runGenericWorkPhase(context.Background(), GenericPhaseConfig{
				Opener:                 opener,
				Prompt:                 "start",
				DiarySummary:           "READONLY_FALLBACK_SECRET",
				Hooks:                  &issue82Hooks{},
				SessionRole:            role,
				ReadOnlyCheckpointRole: true,
				InitialRecentDiaries: []TimelineCheckpoint{{
					Seq: 1,
					Diary: DiaryInput{
						Completed: []string{"READONLY_SECRET_COMPLETED"},
						NextSteps: []string{"READONLY_SECRET_NEXT"},
					},
				}},
			})
			require.NoError(t, err)
		})
	}
}
