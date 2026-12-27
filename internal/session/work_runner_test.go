package session_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkRunnerAdversarial(t *testing.T) {
	// Probe 1: controller_tools interleaves checkpoint and pause gates with terminal tools and Close.
	// Probe 2: controller_tools fills the shell quota before invoking the controller tools.
	// Probe 3: missing_resume and watermark_handoff inspect the replacement harness configs and prompts.
	// Probe 4: failed_turn_result checks that a rejected checkpoint never survives a later turn error.
	// Probe 5: protocol_extensions drives JSON host calls and reads a real previous artifact from disk.
	t.Run("controller_tools", testWorkRunnerControllerTools)
	t.Run("missing_resume", testWorkRunnerMissingResume)
	t.Run("watermark_handoff", testWorkRunnerWatermarkHandoff)
	t.Run("failed_turn_result", testWorkRunnerFailedTurn)
	t.Run("protocol_extensions", testWorkRunnerExtensions)
	t.Run("baseline_warning", testWorkRunnerBaselineWarning)
}

func workRunnerOpener(sessions ...*scriptedSession) *scriptedOpener {
	return &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, n int) (runtime.Session, error) {
		if n >= len(sessions) {
			return nil, fmt.Errorf("unexpected Work open %d", n+1)
		}
		sessions[n].cfg = cfg
		return sessions[n], nil
	}}
}

func workRunnerCall(t *testing.T, ctx context.Context, s *scriptedSession, id, tool string, args any) runtime.ToolOutput {
	t.Helper()
	out, err := callHostTool(ctx, s.cfg, id, tool, args)
	assert.NoError(t, err)
	return out
}

func workRunnerComplete(t *testing.T) scriptedTurnAction {
	t.Helper()
	return func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		out := workRunnerCall(t, ctx, s, "complete", session.ToolSofaCompleteWork, map[string]any{"summary": "work delivered"})
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
		return runtime.TurnSummary{}, nil
	}
}

func workRunnerUseQuota(t *testing.T, ctx context.Context, s *scriptedSession) {
	t.Helper()
	pre, err := callBuiltInTool(ctx, s.cfg, "last-slot", "bash", map[string]any{"command": "echo prepare"}, true)
	assert.NoError(t, err)
	assert.True(t, pre.Allow, pre.DenyReason)
}

func testWorkRunnerControllerTools(t *testing.T) {
	for _, tool := range []string{session.ToolSofaPause, session.ToolSofaRequestDecision} {
		t.Run(tool, func(t *testing.T) {
			hooks := &mockHooks{}
			var pauseRequested atomic.Bool
			s := newScriptedSession("control", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
				workRunnerUseQuota(t, ctx, s)
				pre, err := callBuiltInTool(ctx, s.cfg, "checkpoint-block", "write_file", map[string]any{"path": "draft.go"}, true)
				assert.NoError(t, err)
				assert.False(t, pre.Allow)
				assert.Contains(t, pre.DenyReason, session.ToolSofaCheckpoint)
				pauseRequested.Store(true)
				denied := workRunnerCall(t, ctx, s, "early-complete", session.ToolSofaCompleteWork, map[string]any{"summary": "premature"})
				assert.Contains(t, denied.TextResultForLLM, "pause requested")
				out := workRunnerCall(t, ctx, s, "controller", tool, workRunnerControlArgs(tool))
				assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
				return runtime.TurnSummary{}, nil
			})
			res, err := session.RunWorkPhase(t.Context(), session.WorkSessionConfig{
				Opener: workRunnerOpener(s), Hooks: hooks, SessionRole: "worker",
				CheckpointToolCalls: 1, ToolCallQuota: map[string]int{"bash": 1},
				PauseRequested: pauseRequested.Load, MaxTurns: 1,
			})
			require.NoError(t, err)
			assert.Equal(t, map[string]int{"bash": 0}, res.QuotaRemaining)
			if tool == session.ToolSofaPause {
				assert.Equal(t, session.OutcomePaused, res.Outcome.Status)
				require.Len(t, res.Diaries, 1)
				assert.Equal(t, []string{"work"}, res.Diaries[0].Completed)
				assert.Equal(t, res.Diaries, hooks.ckptCalls)
			} else {
				assert.Equal(t, session.OutcomeWaitingHuman, res.Outcome.Status)
				require.NotNil(t, res.Outcome.DecisionRequest)
				assert.Equal(t, "Use the existing format?", res.Outcome.DecisionRequest.Question)
				assert.Equal(t, []string{"Keep it", "Change it"}, res.Outcome.DecisionRequest.Options)
				assert.Empty(t, hooks.ckptCalls)
			}
			assert.Equal(t, int32(1), s.closeCount.Load())
		})
	}
}

func workRunnerControlArgs(tool string) map[string]any {
	if tool == session.ToolSofaPause {
		return pauseDiaryArgs()
	}
	return map[string]any{
		"question": "Use the existing format?", "context": "There are two downstream consumers.",
		"category": "architecture", "options": []string{"Keep it", "Change it"},
	}
}

func testWorkRunnerMissingResume(t *testing.T) {
	s := newScriptedSession("replacement", runtime.SessionConfig{}, workRunnerComplete(t))
	opener := workRunnerOpener(s)
	open := opener.openFn
	opener.openFn = func(ctx context.Context, cfg runtime.SessionConfig, n int) (runtime.Session, error) {
		if n == 0 {
			return nil, &runtime.HarnessError{Category: runtime.ErrorCategorySessionNotFound, Message: "gone"}
		}
		return open(ctx, cfg, n-1)
	}
	res, err := session.RunWorkPhase(t.Context(), session.WorkSessionConfig{
		Opener: opener, SessionRole: "worker", Prompt: "continue Work",
		BaseSession:  runtime.SessionConfig{ResumeSessionID: "missing", SystemPrompt: "WORK_SYSTEM_MARKER"},
		DiarySummary: "STALE_FALLBACK_MARKER", MaxTurns: 1,
		InitialRecentDiaries: []session.TimelineCheckpoint{
			{Seq: 1, Diary: session.DiaryInput{Completed: []string{"EVICTED_DIARY_MARKER"}}},
			{Seq: 2, Diary: session.DiaryInput{Completed: []string{"PENULTIMATE_DIARY_MARKER"}}},
			{Seq: 3, Diary: session.DiaryInput{NextSteps: []string{"LATEST_DIARY_MARKER"}}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "replacement", res.SessionID)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	require.Len(t, opener.opened, 2)
	assert.Equal(t, "missing", opener.opened[0].ResumeSessionID)
	assert.Empty(t, opener.opened[1].ResumeSessionID)
	sys := opener.opened[1].SystemPrompt
	assert.Contains(t, sys, "WORK_SYSTEM_MARKER")
	assert.Contains(t, sys, "PENULTIMATE_DIARY_MARKER")
	assert.Contains(t, sys, "LATEST_DIARY_MARKER")
	assert.NotContains(t, sys, "EVICTED_DIARY_MARKER")
	assert.NotContains(t, sys, "STALE_FALLBACK_MARKER")
	assert.Equal(t, []string{"continue Work"}, s.prompts)
}

func testWorkRunnerFailedTurn(t *testing.T) {
	hooks := &mockHooks{ckptErrs: []error{errors.New("checkpoint storage unavailable")}}
	saved := session.DiaryInput{Completed: []string{"saved work"}, NextSteps: []string{"verify changes"}}
	fault := &runtime.HarnessError{Category: runtime.ErrorCategoryUnsupportedCapability, Message: "later turn failure"}
	s := newScriptedSession("failed-work", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		workRunnerUseQuota(t, ctx, s)
		rejected := workRunnerCall(t, ctx, s, "ckpt-rejected", session.ToolSofaCheckpoint, pauseDiaryArgs())
		assert.Equal(t, runtime.HostToolResultFailure, rejected.ResultType)
		assert.Contains(t, rejected.TextResultForLLM, "checkpoint storage unavailable")
		accepted := workRunnerCall(t, ctx, s, "ckpt-saved", session.ToolSofaCheckpoint, saved)
		assert.Contains(t, accepted.TextResultForLLM, `"accepted":true`)
		return runtime.TurnSummary{FinalContent: "checkpoint finished"}, nil
	}, func(_ context.Context, _ *scriptedSession, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		assert.Contains(t, prompt, session.ToolSofaCompleteWork)
		assert.Contains(t, prompt, "verify changes")
		return runtime.TurnSummary{}, fault
	})
	res, err := session.RunWorkPhase(t.Context(), session.WorkSessionConfig{
		Opener: workRunnerOpener(s), Hooks: hooks, SessionRole: "worker",
		ToolCallQuota: map[string]int{"bash": 1}, MaxTurns: 2,
	})
	require.ErrorIs(t, err, fault)
	assert.Equal(t, "failed-work", res.SessionID)
	assert.Equal(t, map[string]int{"bash": 0}, res.QuotaRemaining)
	assert.Zero(t, res.Outcome)
	require.Len(t, hooks.ckptCalls, 2)
	assert.Equal(t, []session.DiaryInput{saved}, res.Diaries)
	assert.Equal(t, int32(1), s.closeCount.Load())
}

type workRunnerProbe func(context.Context, nibsession.WorkspaceProbeRequest) (nibsession.WorkspaceSnapshot, error)

func (f workRunnerProbe) Snapshot(ctx context.Context, req nibsession.WorkspaceProbeRequest) (nibsession.WorkspaceSnapshot, error) {
	return f(ctx, req)
}

func testWorkRunnerBaselineWarning(t *testing.T) {
	collector := &eventCollector{}
	var calls atomic.Int32
	s := newScriptedSession("baseline-session", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, prompt string, emit func(runtime.Event)) (runtime.TurnSummary, error) {
		assert.Equal(t, int32(1), calls.Load(), "baseline probe must run before the first turn")
		warnings := eventTexts(collector.snapshot(), runtime.EventSessionWarning)
		if assert.Len(t, warnings, 1) {
			assert.Contains(t, warnings[0], "initial fingerprint unavailable")
		}
		return workRunnerComplete(t)(ctx, s, prompt, emit)
	})
	res, err := session.RunWorkPhase(t.Context(), session.WorkSessionConfig{
		Opener: workRunnerOpener(s), OnEvent: collector.collect, SessionRole: "worker", MaxTurns: 1,
		WorkspaceProbe: workRunnerProbe(func(context.Context, nibsession.WorkspaceProbeRequest) (nibsession.WorkspaceSnapshot, error) {
			calls.Add(1)
			return nibsession.WorkspaceSnapshot{}, errors.New("initial fingerprint unavailable")
		}),
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
}

func testWorkRunnerWatermarkHandoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	hooks := &mockHooks{}
	var detailRequests atomic.Int32
	probe := workRunnerProbe(func(_ context.Context, req nibsession.WorkspaceProbeRequest) (nibsession.WorkspaceSnapshot, error) {
		if req.IncludeHandoffDetails {
			detailRequests.Add(1)
			return nibsession.WorkspaceSnapshot{Digest: "fingerprint", DiffStat: "runner.go | 3 +++", RecentCommits: "work-marker commit"}, nil
		}
		return nibsession.WorkspaceSnapshot{Digest: "fingerprint"}, nil
	})
	first := newScriptedSession("watermark-old", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, _ string, emit func(runtime.Event)) (runtime.TurnSummary, error) {
		workRunnerCheckCompaction(t, ctx, s, emit)
		emit(runtime.Event{Kind: runtime.EventContextPressure, ContextPressure: &runtime.ContextPressure{
			Known: true, CurrentContextTokens: 80000, EffectiveAutoCompactLimit: 100000, FillRatio: .8,
		}})
		out := workRunnerCall(t, ctx, s, "handoff-checkpoint", session.ToolSofaCheckpoint, map[string]any{
			"completed": []string{"captured handoff marker"}, "next_steps": []string{"verify fresh turn"},
		})
		if !assert.Contains(t, out.TextResultForLLM, `"accepted":true`) {
			return runtime.TurnSummary{}, errors.New("handoff checkpoint rejected")
		}
		select {
		case <-s.abortedCh:
			return runtime.TurnSummary{}, &runtime.HarnessError{Category: runtime.ErrorCategoryTransient, HTTPStatusCode: 499, Message: "controlled abort"}
		case <-ctx.Done():
			return runtime.TurnSummary{}, ctx.Err()
		}
	})
	second := newScriptedSession("watermark-new", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, prompt string, emit func(runtime.Event)) (runtime.TurnSummary, error) {
		assert.Equal(t, int32(1), first.closeCount.Load(), "old harness closed before fresh turn")
		workRunnerCheckCompaction(t, ctx, s, emit)
		return workRunnerComplete(t)(ctx, s, prompt, emit)
	})
	opener := workRunnerOpener(first, second)
	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener: workRunnerContextOpener{opener}, Prompt: "Original Work target", Hooks: hooks, SessionRole: "worker",
		WorkspaceProbe: probe, MaxTurns: 3,
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, second.ID(), res.SessionID)
	assert.Equal(t, int32(1), first.abortCount.Load())
	assert.Equal(t, int32(1), second.closeCount.Load())
	assert.Equal(t, int32(1), detailRequests.Load())
	require.Len(t, opener.opened, 2)
	assert.Empty(t, opener.opened[1].ResumeSessionID)
	require.Len(t, second.prompts, 1)
	for _, marker := range []string{"Original Work target", "verify fresh turn", "runner.go | 3 +++", "work-marker commit"} {
		assert.Contains(t, second.prompts[0], marker)
	}
}

type workRunnerContextOpener struct{ *scriptedOpener }

func (o workRunnerContextOpener) Capabilities(ctx context.Context) (runtime.Capabilities, error) {
	caps, err := o.scriptedOpener.Capabilities(ctx)
	caps.SupportsPostToolContext = true
	caps.DenyFeedbackMode = runtime.DenyFeedbackInline
	return caps, err
}

func workRunnerCheckCompaction(t *testing.T, ctx context.Context, s *scriptedSession, emit func(runtime.Event)) {
	t.Helper()
	emit(runtime.Event{Kind: runtime.EventCompactionCompleted})
	first, err := callBuiltInTool(ctx, s.cfg, "post-compact-read", "read_file", map[string]any{"path": "runner.go"}, true)
	assert.NoError(t, err)
	assert.True(t, first.Allow, first.DenyReason)
	assert.Contains(t, first.AdditionalContext, "## Physical Execution Fact Snapshot")
	second, err := callBuiltInTool(ctx, s.cfg, "post-advisory-read", "read_file", map[string]any{"path": "README.md"}, true)
	assert.NoError(t, err)
	assert.True(t, second.Allow, second.DenyReason)
	assert.NotContains(t, second.AdditionalContext, "## Physical Execution Fact Snapshot")
}

func testWorkRunnerExtensions(t *testing.T) {
	ws := newChmodWorkspace(t)
	artifacts := t.TempDir()
	const contents = `{"verdict":"verified"}`
	require.NoError(t, os.WriteFile(filepath.Join(artifacts, "résumé.json"), []byte(contents), 0o600))
	setter, ignore := &fakeExecutableModeSetter{}, &fakeGitignoreHost{}
	s := newScriptedSession("extensions", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, prompt string, emit func(runtime.Event)) (runtime.TurnSummary, error) {
		for _, name := range []string{session.ToolSofaGitChmod, session.ToolSofaGitignore, session.ToolSofaPreviousArtifact,
			session.ToolSofaPreviousChangedFiles, session.ToolSofaPreviousFile, session.ToolSofaPreviousDiff} {
			assert.True(t, hasHostTool(s.cfg.HostTools, name), "missing registered spec for %s", name)
			assert.Contains(t, s.cfg.ToolHandlers, name)
		}
		chmod := workRunnerCall(t, ctx, s, "index-mode", session.ToolSofaGitChmod, map[string]any{"paths": []string{"scripts/run.sh"}})
		assert.Contains(t, chmod.TextResultForLLM, `"mode":"100755"`)
		ignored := workRunnerCall(t, ctx, s, "ignore-add", session.ToolSofaGitignore, map[string]any{
			"action": "add", "patterns": []string{"dist/"},
		})
		assert.Contains(t, ignored.TextResultForLLM, `"accepted":true`)
		artifact := workRunnerCall(t, ctx, s, "previous-artifact", session.ToolSofaPreviousArtifact, map[string]any{"path": "résumé.json"})
		assert.Equal(t, runtime.HostToolResultSuccess, artifact.ResultType)
		assert.Equal(t, contents, artifact.TextResultForLLM)
		return workRunnerComplete(t)(ctx, s, prompt, emit)
	})
	res, err := session.RunWorkPhase(t.Context(), session.WorkSessionConfig{
		Opener: workRunnerOpener(s), SessionRole: "worker", MaxTurns: 1,
		HostWorkspaceDir: ws.root, HostOS: func() string { return "windows" }, GitExecutableMode: setter,
		GitignoreHost: ignore, GitignoreWorkspaceDir: ws.root,
		PreviousEpoch: &session.PreviousEpochReference{
			Seq: 7, WorkspaceDir: ws.root, ArtifactsDir: artifacts, HasArtifacts: true,
			SourceBaseSHA: strings.Repeat("a", 40), SourceFinalSHA: strings.Repeat("b", 40),
		},
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, []execModeCall{{workspaceDir: ws.root, paths: []string{"scripts/run.sh"}, executable: true}}, setter.calls)
	assert.Equal(t, ws.root, ignore.updateDir)
	assert.Equal(t, "add", ignore.updateAction)
	assert.Equal(t, []string{"dist/"}, ignore.updatePats)
}
