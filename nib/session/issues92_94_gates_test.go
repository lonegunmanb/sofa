package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	turngatedomain "github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scriptedDigestProbe struct {
	mu     sync.Mutex
	digest string
}

func (p *scriptedDigestProbe) Snapshot(context.Context, WorkspaceProbeRequest) (WorkspaceSnapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return WorkspaceSnapshot{Digest: p.digest}, nil
}

func (p *scriptedDigestProbe) Set(digest string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.digest = digest
}

type scriptedInterjectionHooks struct {
	NoopControlHooks
	items []HumanInterjection
}

func (h *scriptedInterjectionHooks) DrainInterjections(context.Context) ([]HumanInterjection, error) {
	items := h.items
	h.items = nil
	return items, nil
}

type failingInterjectionHooks struct {
	NoopControlHooks
	err error
}

func (h failingInterjectionHooks) DrainInterjections(context.Context) ([]HumanInterjection, error) {
	return nil, h.err
}

func assertNoPreemptSignal(t *testing.T, gates *GateController) {
	t.Helper()
	select {
	case reason := <-gates.PreemptCh():
		t.Fatalf("unexpected preemption signal: %v", reason)
	default:
	}
}

func TestGateControllerEventFallbackNeverStealsInFlightReservation(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          &scriptedDigestProbe{digest: "snap-1"},
		ReadOnlyCallCap:         10,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "call-a",
		ToolName:       "bash",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "cat a.go",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow)

	out, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "event-other",
		ToolCallID: "other",
		ToolName:   "shell",
		Succeeded:  true,
	})
	require.NoError(t, err)
	assert.Empty(t, out.AdditionalContext)
	assert.Equal(t, 1, gates.ActiveToolCalls(), "event fallback must not alias-release a sibling reservation")
	assert.Equal(t, 10, gates.readBucket.Tokens())
	assert.Equal(t, 0, gates.readBucket.CallsSinceLastMutation())

	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID: "item-a",
		ToolName:   "shell",
		Succeeded:  true,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, gates.ActiveToolCalls(), "non-fallback alias reconciliation must remain intact")
	assert.Equal(t, 9, gates.readBucket.Tokens())
	assert.Equal(t, 1, gates.readBucket.CallsSinceLastMutation())
}

func TestWatermarkHandoff_PostCheckpointDenialsUseReadyMessageForReadAndWrite(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{SessionRole: "worker"})
	gates.BeginTurn()
	gates.mu.Lock()
	gates.handoffDraining = true
	gates.governor.SetHandoffDraining(true)
	gates.governor.handoffCheckpointReady = true
	gates.mu.Unlock()

	for _, tc := range []struct {
		name     string
		category runtime.ToolCategory
		preview  string
	}{
		{name: "read", category: runtime.ToolCategoryRead, preview: "cat main.go"},
		{name: "write", category: runtime.ToolCategoryWrite, preview: "edit_file main.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := invokeGatePreTool(ctx, gates, "post-checkpoint-"+tc.name, tc.name, tc.category, tc.preview)
			require.NoError(t, err)
			require.False(t, out.Allow)
			assert.Equal(t, handoffCheckpointReadyDenyReason, out.DenyReason)
		})
	}

	hostRead := gates.WrapHostTool("read_file", HostToolReadOnly, "", func(
		context.Context,
		runtime.ToolInvocation,
	) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess}, nil
	})
	out, err := hostRead(ctx, runtime.ToolInvocation{ToolCallID: "post-checkpoint-host-read", ToolName: "read_file"})
	require.NoError(t, err)
	assert.NotEqual(t, runtime.HostToolResultSuccess, out.ResultType)
	assert.Contains(t, out.TextResultForLLM, handoffCheckpointReadyDenyReason)
}

func TestHostToolCompletionGate_InFlightRejectionIncludesToolDiagnostic(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{SessionRole: "worker"})
	gates.turnGate.addPreToolSlot(context.Background(), runtime.PreToolUseInput{
		ToolCallID: "call-shell",
		ToolName:   "shell",
		Category:   runtime.ToolCategoryExec,
	}, false, false, false)
	gates.activeHostTools = 1
	gates.mu.Lock()
	out := gates.hostToolCompletionGateLocked(HostToolCompleteWork, true, "")
	gates.mu.Unlock()

	require.NotNil(t, out)
	assert.Contains(t, out.TextResultForLLM, "[active_host=1, non_host=shell]")
}

func TestGateToolFamilyIncludesShellAliases(t *testing.T) {
	for _, name := range []string{"bash", "shell", "powershell", "pwsh", "sh", "cmd", " PowerShell "} {
		assert.Equal(t, "shell", gateToolFamily(name), name)
	}
}

func TestGateControllerAdvisoryPreservedWithoutPostToolContext(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		ReadOnlyCallCap:         11,
		SupportsPostToolContext: false,
		DenyFeedbackMode:        runtime.DenyFeedbackInline,
	})
	gates.mu.Lock()
	gates.queuePendingAdvisoryLocked("[HARNESS BUDGET] preserve me")
	gates.mu.Unlock()

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "allowed-no-context",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "sed -n 1,3p a.go",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow)
	assert.NotContains(t, pre.AdditionalContext, "preserve me")
	gates.mu.Lock()
	assert.Contains(t, gates.pendingAdvisoryContext, "preserve me")
	gates.mu.Unlock()

	handler := func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "ok"}, nil
	}
	hostTool := gates.WrapHostTool(DefaultProtocolToolNames().Checkpoint, HostToolCheckpoint, "", handler)
	first, err := hostTool(ctx, runtime.ToolInvocation{ToolCallID: "host-1", ToolName: DefaultProtocolToolNames().Checkpoint})
	require.NoError(t, err)
	assert.Contains(t, first.TextResultForLLM, "preserve me")
	second, err := hostTool(ctx, runtime.ToolInvocation{ToolCallID: "host-2", ToolName: DefaultProtocolToolNames().Checkpoint})
	require.NoError(t, err)
	assert.NotContains(t, second.TextResultForLLM, "preserve me", "advisory must be delivered once")
	gates.mu.Lock()
	assert.Empty(t, gates.pendingAdvisoryContext)
	gates.mu.Unlock()
}

func TestGateControllerAdvisoryPreservedOnDuplicateAllowWithoutPostToolContext(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		SupportsPostToolContext: false,
		DenyFeedbackMode:        runtime.DenyFeedbackInline,
	})
	first, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "same-id",
		ToolName:   "shell",
		Category:   runtime.ToolCategoryExec,
	})
	require.NoError(t, err)
	require.True(t, first.Allow)
	gates.mu.Lock()
	gates.queuePendingAdvisoryLocked("[HARNESS BUDGET] duplicate preserve")
	gates.mu.Unlock()

	repeated, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "same-id",
		ToolName:   "shell",
		Category:   runtime.ToolCategoryExec,
	})
	require.NoError(t, err)
	require.True(t, repeated.Allow)
	assert.NotContains(t, repeated.AdditionalContext, "duplicate preserve")
	gates.mu.Lock()
	assert.Contains(t, gates.pendingAdvisoryContext, "duplicate preserve")
	gates.mu.Unlock()
}

func TestGateControllerDenyFoldsAdditionalContextAfterBlindDenyRecording(t *testing.T) {
	ctx := context.Background()
	item := HumanInterjection{Message: "please pause and call sofa_checkpoint"}
	hooks := &scriptedInterjectionHooks{items: []HumanInterjection{item}}
	gates := newTestGateController(GateControllerConfig{
		Hooks:            hooks,
		DenyFeedbackMode: runtime.DenyFeedbackBlind,
	})
	gates.mu.Lock()
	gates.mustPauseForHuman = true
	gates.mu.Unlock()

	out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "deny-fold",
		ToolName:   "write_file",
		Category:   runtime.ToolCategoryWrite,
	})
	require.NoError(t, err)
	require.False(t, out.Allow)
	assert.Contains(t, out.AdditionalContext, "please pause and call sofa_checkpoint")
	assert.NotContains(t, out.AdditionalContext, "human confirmation required")
	assert.Contains(t, out.DenyReason, "human confirmation required")
	assert.Contains(t, out.DenyReason, "please pause and call sofa_checkpoint")

	reasons := gates.DrainBlindDenyReasons()
	require.Len(t, reasons, 1)
	assert.Contains(t, reasons[0], "human confirmation required")
	assert.NotContains(t, reasons[0], "please pause and call sofa_checkpoint",
		"blind-deny recording must stay clean before additional-context folding")
}

func TestGateControllerDenyFoldDeduplicatesExistingContext(t *testing.T) {
	ctx := context.Background()
	item := HumanInterjection{Message: "same human question"}
	interjectionCtx := FormatInterjectionsContext([]HumanInterjection{item}, DefaultProtocolToolNames().PauseForHuman)
	gates := newTestGateController(GateControllerConfig{
		Hooks:            &scriptedInterjectionHooks{items: []HumanInterjection{item}},
		DenyFeedbackMode: runtime.DenyFeedbackInline,
	})
	gates.mu.Lock()
	gates.mustPauseForHuman = true
	gates.queuePendingAdvisoryLocked(interjectionCtx)
	gates.mu.Unlock()

	out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "deny-dedup",
		ToolName:   "write_file",
		Category:   runtime.ToolCategoryWrite,
	})
	require.NoError(t, err)
	require.False(t, out.Allow)
	assert.Equal(t, interjectionCtx, out.AdditionalContext)
	assert.Equal(t, 1, strings.Count(out.DenyReason, interjectionCtx),
		"folding must not duplicate context already attached to the deny reason")
}

func TestGateControllerInlineDenyDeliversPendingAdvisoryWithoutPostToolContext(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		Hooks:                   failingInterjectionHooks{err: errors.New("drain offline")},
		SupportsPostToolContext: false,
		DenyFeedbackMode:        runtime.DenyFeedbackInline,
	})
	gates.mu.Lock()
	gates.queuePendingAdvisoryLocked("[HARNESS BUDGET] inline deny delivery")
	gates.mu.Unlock()
	out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "drain-deny",
		ToolName:   "write_file",
		Category:   runtime.ToolCategoryWrite,
	})
	require.NoError(t, err)
	require.False(t, out.Allow)
	assert.Contains(t, out.DenyReason, "inline deny delivery")
	gates.mu.Lock()
	assert.Empty(t, gates.pendingAdvisoryContext)
	gates.mu.Unlock()
}

func TestGateControllerFailingVerifierExitCodeRefillsOnce(t *testing.T) {
	cases := []struct {
		name       string
		exitCode   int32
		wantRefill bool
	}{
		{name: "exit 1 refills", exitCode: 1, wantRefill: true},
		{name: "exit 127 does not refill", exitCode: 127, wantRefill: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			gates := newTestGateController(GateControllerConfig{
				WorkspaceProbe:          &scriptedDigestProbe{digest: "snap"},
				ReadOnlyCallCap:         1,
				SupportsPostToolContext: true,
			})
			gates.SeedWorkspaceBaseline(ctx)
			_, _ = runReadToolViaGates(t, gates, "drain", "cat a.go")
			require.Equal(t, 0, gates.readBucket.Tokens())

			pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
				ToolCallID:     "verify",
				ToolName:       "shell",
				Category:       runtime.ToolCategoryExec,
				CommandPreview: "go test ./...",
			})
			require.NoError(t, err)
			require.True(t, pre.Allow, pre.DenyReason)
			require.Equal(t, 1, gates.readBucket.ProbationUsed(), "first-verifier escape hatch ordering stays intact")

			_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
				ToolCallID:     "verify",
				ToolName:       "shell",
				Succeeded:      false,
				HasExitCode:    true,
				ExitCode:       tc.exitCode,
				CommandPreview: "go test ./...",
			})
			require.NoError(t, err)
			if tc.wantRefill {
				assert.Equal(t, gates.readBucket.Cap(), gates.readBucket.Tokens())
				assert.Equal(t, 0, gates.readBucket.ProbationUsed())
				assert.Equal(t, "snap", gates.readBucket.VerifierUsedAtDigest())
				return
			}
			assert.Equal(t, 0, gates.readBucket.Tokens())
			assert.Equal(t, 1, gates.readBucket.ProbationUsed())
			assert.Empty(t, gates.readBucket.VerifierUsedAtDigest())
		})
	}
}

func TestGateControllerEventFirstFailingVerifierKeepsQualifiedRefill(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          &scriptedDigestProbe{digest: "snap"},
		ReadOnlyCallCap:         1,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)
	_, _ = runReadToolViaGates(t, gates, "drain", "cat a.go")
	require.Equal(t, 0, gates.readBucket.Tokens())

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "verify-event",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "go test ./...",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)

	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID:  "event-verify-event",
		ToolCallID:  "verify-event",
		ToolName:    "shell",
		Succeeded:   false,
		HasExitCode: true,
		ExitCode:    1,
	})
	require.NoError(t, err)
	assert.Equal(t, gates.readBucket.Cap(), gates.readBucket.Tokens())
	assert.Equal(t, "snap", gates.readBucket.VerifierUsedAtDigest())

	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID:     "verify-event",
		ToolName:       "shell",
		Succeeded:      false,
		HasExitCode:    true,
		ExitCode:       1,
		CommandPreview: "go test ./...",
	})
	require.NoError(t, err)
	assert.Equal(t, gates.readBucket.Cap(), gates.readBucket.Tokens(),
		"a definitive qualified failing verifier must not reverse the refill")
	assert.Equal(t, "snap", gates.readBucket.VerifierUsedAtDigest())
}

func TestGateControllerEventFirstUnqualifiedFailureThenQualifiedDefinitiveRefills(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          &scriptedDigestProbe{digest: "snap"},
		ReadOnlyCallCap:         1,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)
	_, _ = runReadToolViaGates(t, gates, "drain", "cat a.go")
	require.Equal(t, 0, gates.readBucket.Tokens())

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "verify-event-unqualified",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "go test ./...",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	require.Equal(t, 1, gates.readBucket.ProbationUsed(), "first-verifier escape hatch ordering stays intact")

	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID:  "event-verify-event-unqualified",
		ToolCallID:  "verify-event-unqualified",
		ToolName:    "shell",
		Succeeded:   false,
		HasExitCode: true,
		ExitCode:    126,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, gates.readBucket.Tokens())
	assert.Empty(t, gates.readBucket.VerifierUsedAtDigest())

	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID:     "verify-event-unqualified",
		ToolName:       "shell",
		Succeeded:      false,
		HasExitCode:    true,
		ExitCode:       1,
		CommandPreview: "go test ./...",
	})
	require.NoError(t, err)
	assert.Equal(t, gates.readBucket.Cap(), gates.readBucket.Tokens(),
		"a qualified definitive failing verifier must still award the pending refill")
	assert.Equal(t, "snap", gates.readBucket.VerifierUsedAtDigest())
	assert.Equal(t, 0, gates.readBucket.ProbationUsed())
}

func TestGateControllerScratchpadExemptionSkipsBudgetAndHandoff(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          &scriptedDigestProbe{digest: "snap-1"},
		ReadOnlyCallCap:         10,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)
	gates.BeginTurn()
	gates.mu.Lock()
	gates.handoffDraining = true
	gates.governor.handoffDraining = true
	gates.governor.handoffGraceRemaining = 2
	gates.mu.Unlock()

	for i := 0; i < scratchpadExemptionCap; i++ {
		tool := scratchpadTestTools[i%len(scratchpadTestTools)]
		callID := fmt.Sprintf("scratch-%d", i)
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: callID,
			ToolName:   tool,
			Category:   runtime.ToolCategoryUnspecified,
		})
		require.NoError(t, err)
		require.True(t, pre.Allow, pre.DenyReason)
		post, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			ToolCallID: callID,
			ToolName:   tool,
			Succeeded:  true,
		})
		require.NoError(t, err)
		assert.Empty(t, post.AdditionalContext)
	}
	assert.Equal(t, 10, gates.readBucket.Tokens())
	assert.Equal(t, 0, gates.readBucket.CallsSinceLastMutation())
	assert.Equal(t, 0, gates.readBucket.ProbationUsed())
	assert.Equal(t, 2, gates.governor.HandoffGraceRemaining())
	assert.False(t, gates.ForcedLedgerHandoff())
	assertNoPreemptSignal(t, gates)

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "scratch-over-cap",
		ToolName:   "todowrite",
		Category:   runtime.ToolCategoryUnspecified,
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID: "scratch-over-cap",
		ToolName:   "todowrite",
		Succeeded:  true,
	})
	require.NoError(t, err)
	assert.Equal(t, 9, gates.readBucket.Tokens(), "calls past the cap degrade to normal accounting")
	assert.Equal(t, 1, gates.readBucket.CallsSinceLastMutation())
	assert.Equal(t, 1, gates.governor.HandoffGraceRemaining())
}

func TestGateControllerScratchpadZeroTokenDoesNotSpendProbation(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          &scriptedDigestProbe{digest: "snap-1"},
		ReadOnlyCallCap:         1,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)
	_, _ = runReadToolViaGates(t, gates, "drain", "cat a.go")
	require.Equal(t, 0, gates.readBucket.Tokens())
	callsBefore := gates.readBucket.CallsSinceLastMutation()

	for i := 0; i < scratchpadExemptionCap; i++ {
		callID := fmt.Sprintf("scratch-zero-%d", i)
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: callID,
			ToolName:   "report_intent",
			Category:   runtime.ToolCategoryUnspecified,
		})
		require.NoError(t, err)
		require.True(t, pre.Allow, pre.DenyReason)
		_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			ToolCallID: callID,
			ToolName:   "report_intent",
			Succeeded:  true,
		})
		require.NoError(t, err)
		assert.Equal(t, 0, gates.readBucket.Tokens())
		assert.Equal(t, callsBefore, gates.readBucket.CallsSinceLastMutation())
		assert.Equal(t, 0, gates.readBucket.ProbationUsed())
	}

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "scratch-over-cap-zero",
		ToolName:   "report_intent",
		Category:   runtime.ToolCategoryUnspecified,
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	assert.Equal(t, 1, gates.readBucket.ProbationUsed(), "calls past the cap use normal probation")
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID: "scratch-over-cap-zero",
		ToolName:   "report_intent",
		Succeeded:  true,
	})
	require.NoError(t, err)
	assert.Equal(t, callsBefore+1, gates.readBucket.CallsSinceLastMutation())
}

func TestGateControllerScratchpadResetsOnDigestChange(t *testing.T) {
	ctx := context.Background()
	probe := &scriptedDigestProbe{digest: "snap-1"}
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          probe,
		ReadOnlyCallCap:         10,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)
	for i := 0; i < scratchpadExemptionCap+1; i++ {
		callID := fmt.Sprintf("reset-%d", i)
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: callID,
			ToolName:   "update_steps",
			Category:   runtime.ToolCategoryUnspecified,
		})
		require.NoError(t, err)
		require.True(t, pre.Allow, pre.DenyReason)
		_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			ToolCallID: callID,
			ToolName:   "update_steps",
			Succeeded:  true,
		})
		require.NoError(t, err)
	}
	assert.Equal(t, 9, gates.readBucket.Tokens())

	probe.Set("snap-2")
	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "digest-change-read",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "cat changed.go",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID: "digest-change-read",
		ToolName:   "shell",
		Succeeded:  true,
	})
	require.NoError(t, err)
	require.Equal(t, 10, gates.readBucket.Tokens())

	pre, err = gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "post-reset-scratch",
		ToolName:   "update_steps",
		Category:   runtime.ToolCategoryUnspecified,
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID: "post-reset-scratch",
		ToolName:   "update_steps",
		Succeeded:  true,
	})
	require.NoError(t, err)
	assert.Equal(t, 10, gates.readBucket.Tokens(), "digest change reset the scratchpad cap")
}

func TestGateControllerScratchpadAtZeroGraceDoesNotForceHandoff(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          &scriptedDigestProbe{digest: "snap-1"},
		ReadOnlyCallCap:         10,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)
	gates.BeginTurn()
	gates.mu.Lock()
	gates.handoffDraining = true
	gates.governor.handoffDraining = true
	gates.governor.handoffGraceRemaining = 0
	gates.mu.Unlock()

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "scratch-zero-grace",
		ToolName:   "task_boundary",
		Category:   runtime.ToolCategoryUnspecified,
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID: "scratch-zero-grace",
		ToolName:   "task_boundary",
		Succeeded:  true,
	})
	require.NoError(t, err)
	assert.False(t, gates.ForcedLedgerHandoff())
	assertNoPreemptSignal(t, gates)
}

func TestGateControllerScratchpadDoesNotBypassHardGates(t *testing.T) {
	ctx := context.Background()
	t.Run("gate 2 checkpoint", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{SupportsPostToolContext: true})
		gates.mu.Lock()
		gates.checkpointPending = true
		gates.mu.Unlock()
		out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: "scratch-checkpoint",
			ToolName:   "todowrite",
			Category:   runtime.ToolCategoryUnspecified,
		})
		require.NoError(t, err)
		assert.False(t, out.Allow)
		assert.Contains(t, out.DenyReason, "checkpoint")
	})
	t.Run("gate 2b pause", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{
			PauseRequested: func() bool { return true },
		})
		out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: "scratch-pause",
			ToolName:   "todowrite",
			Category:   runtime.ToolCategoryUnspecified,
		})
		require.NoError(t, err)
		assert.False(t, out.Allow)
		assert.Contains(t, out.DenyReason, "pause")
	})
	t.Run("gate 3 round complete", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{})
		gates.mu.Lock()
		gates.roundComplete = true
		gates.mu.Unlock()
		out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: "scratch-round",
			ToolName:   "todowrite",
			Category:   runtime.ToolCategoryUnspecified,
		})
		require.NoError(t, err)
		assert.False(t, out.Allow)
		assert.Contains(t, out.DenyReason, "round already complete")
	})
	t.Run("locked phase", func(t *testing.T) {
		gates := newTestGateController(GateControllerConfig{
			Policy: testLockedPhasePolicy("locked phase active: workspace tools are locked", "test_review_tool"),
		})
		gates.SetLockedPhaseActive(true)
		out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: "scratch-locked-phase",
			ToolName:   "todowrite",
			Category:   runtime.ToolCategoryUnspecified,
		})
		require.NoError(t, err)
		assert.False(t, out.Allow)
		assert.Contains(t, out.DenyReason, "locked phase active")
	})
}

func TestGateControllerGate1ReadAndScratchpadAllowance(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{SupportsPostToolContext: true})
	gates.mu.Lock()
	gates.mustPauseForHuman = true
	gates.mu.Unlock()

	cases := []struct {
		name      string
		tool      string
		category  runtime.ToolCategory
		action    string
		wantAllow bool
	}{
		{name: "read category", tool: "custom_read", category: runtime.ToolCategoryRead, action: "cat a.go", wantAllow: true},
		{name: "unspecified read-only builtin", tool: "view_file", category: runtime.ToolCategoryUnspecified, action: "{\"path\":\"a.go\"}", wantAllow: true},
		{name: "scratchpad under cap", tool: "todowrite", category: runtime.ToolCategoryUnspecified, action: "", wantAllow: true},
		{name: "scratchpad write category under cap", tool: "taskupdate", category: runtime.ToolCategoryWrite, action: "", wantAllow: true},
		{name: "write denied", tool: "edit", category: runtime.ToolCategoryWrite, action: "", wantAllow: false},
		{name: "network tool denied", tool: "web_fetch", category: runtime.ToolCategoryUnspecified, action: "", wantAllow: false},
		{name: "exec category denied", tool: "read", category: runtime.ToolCategoryExec, action: "cat a.go", wantAllow: false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
				ToolCallID:     fmt.Sprintf("gate1-%d", i),
				ToolName:       tc.tool,
				Category:       tc.category,
				CommandPreview: tc.action,
				ArgumentsJSON:  []byte(tc.action),
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantAllow, out.Allow, out.DenyReason)
		})
	}
}

func TestGateControllerStopShellToolAtZeroTokensStillCountsCall(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          &scriptedDigestProbe{digest: "snap-1"},
		ReadOnlyCallCap:         1,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)
	_, _ = runReadToolViaGates(t, gates, "drain", "cat a.go")
	require.Equal(t, 0, gates.readBucket.Tokens())
	callsBefore := gates.readBucket.CallsSinceLastMutation()

	for i, tool := range []string{"stop_bash", "stop_powershell"} {
		callID := fmt.Sprintf("stop-%d", i)
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: callID,
			ToolName:   tool,
			Category:   runtime.ToolCategoryExec,
		})
		require.NoError(t, err)
		require.True(t, pre.Allow, pre.DenyReason)
		assert.Equal(t, 0, gates.readBucket.ProbationUsed())
		_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			ToolCallID: callID,
			ToolName:   tool,
			Succeeded:  true,
		})
		require.NoError(t, err)
	}
	assert.Equal(t, 0, gates.readBucket.Tokens())
	assert.Equal(t, 0, gates.readBucket.ProbationUsed())
	assert.Equal(t, callsBefore+2, gates.readBucket.CallsSinceLastMutation())
	assertNoPreemptSignal(t, gates)
}

func TestGateControllerScratchpadAndStopToolsRespectReadOnlyBoundary(t *testing.T) {
	for _, tool := range scratchpadTestTools {
		assert.False(t, IsReadOnlyBuiltInTool(tool), tool)
	}
	assert.False(t, IsReadOnlyBuiltInTool("stop_bash"))
	assert.False(t, IsReadOnlyBuiltInTool("stop_powershell"))
	_ = time.Second
}

func slice238Manifest() []runtime.BuiltinToolSpec {
	return []runtime.BuiltinToolSpec{
		{Name: "read_probe", Category: runtime.ToolCategoryRead},
		{Name: "write_probe", Category: runtime.ToolCategoryWrite},
		{Name: "shell_probe", Category: runtime.ToolCategoryExec, ExpectsStreamStart: true},
		{Name: "meta_probe", Category: runtime.ToolCategoryMeta},
	}
}

func newSlice238Gate(cfg GateControllerConfig) *GateController {
	if cfg.BuiltinTools == nil {
		cfg.BuiltinTools = slice238Manifest()
	}
	if cfg.ProtocolVersion == 0 {
		cfg.ProtocolVersion = 2
	}
	if cfg.FlushHook == nil {
		cfg.FlushHook = func(context.Context) error { return nil }
	}
	return newTestGateController(cfg)
}

func TestSlice238ReadOnlyExecModes(t *testing.T) {
	cases := []struct {
		name    string
		mode    turngatedomain.ReadOnlyExecMode
		allowed bool
	}{
		{name: "allow", mode: turngatedomain.ReadOnlyExecAllow, allowed: true},
		{name: "deny", mode: turngatedomain.ReadOnlyExecDeny, allowed: false},
		{name: "pure_read_only", mode: turngatedomain.ReadOnlyExecPureReadOnly, allowed: false},
		{name: "default_deny", mode: "", allowed: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gates := newSlice238Gate(GateControllerConfig{
				SessionRole:            "qc",
				Policy:                 testReadOnlyPolicy("qc"),
				ReadOnlyCheckpointRole: true,
				ReadOnlyExecMode:       tc.mode,
			})
			ctx := context.Background()
			pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
				ToolCallID: "exec-1",
				ToolName:   "shell_probe",
				Category:   runtime.ToolCategoryExec,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.allowed, pre.Allow, pre.DenyReason)
			if !tc.allowed {
				assert.Contains(t, pre.DenyReason, "read-only")
				return
			}
			_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
				ToolCallID: "exec-1",
				ToolName:   "shell_probe",
				Succeeded:  true,
			})
			require.NoError(t, err)
		})
	}
}

func TestSlice238V2UnregisteredToolDeniedInReadOnly(t *testing.T) {
	ctx := context.Background()
	gates := newSlice238Gate(GateControllerConfig{
		SessionRole:            "qc",
		Policy:                 testReadOnlyPolicy("qc"),
		ReadOnlyCheckpointRole: true,
		ReadOnlyExecMode:       turngatedomain.ReadOnlyExecAllow,
	})
	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "unknown-1",
		ToolName:   "mystery_probe",
		Category:   runtime.ToolCategoryRead,
	})
	require.NoError(t, err)
	assert.False(t, pre.Allow)
	assert.Contains(t, pre.DenyReason, "unregistered")

	pre, err = gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "write-1",
		ToolName:   "write_probe",
		Category:   runtime.ToolCategoryRead,
	})
	require.NoError(t, err)
	assert.False(t, pre.Allow)
	assert.Contains(t, pre.DenyReason, "write tools are denied")

	pre, err = gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "read-1",
		ToolName:   "read_probe",
		Category:   runtime.ToolCategoryRead,
	})
	require.NoError(t, err)
	assert.True(t, pre.Allow, pre.DenyReason)
}

func TestSlice238DualObserverEscalationFlip(t *testing.T) {
	ctx := context.Background()
	quota, err := NewQuotaTracker(map[string]int{"read_probe": 3})
	require.NoError(t, err)
	gates := newSlice238Gate(GateControllerConfig{
		SessionRole:            "qc",
		Policy:                 testReadOnlyPolicy("qc"),
		ReadOnlyCheckpointRole: true,
		Quota:                  quota,
	})
	first, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:    "dual-1",
		ToolName:      "read_probe",
		Category:      runtime.ToolCategoryRead,
		ArgumentsJSON: []byte(`{}`),
		Channel:       runtime.ObservationChannelHook,
		SubagentID:    "sub-1",
	})
	require.NoError(t, err)
	require.True(t, first.Allow, first.DenyReason)
	remaining, limited := quota.Remaining("read_probe")
	require.True(t, limited)
	assert.Equal(t, 2, remaining)
	second, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:    "dual-1",
		ToolName:      "read_probe",
		Category:      runtime.ToolCategoryWrite,
		ArgumentsJSON: []byte(`{}`),
		Channel:       runtime.ObservationChannelPermission,
	})
	require.NoError(t, err)
	assert.False(t, second.Allow)
	assert.Contains(t, second.DenyReason, "write tools are denied")
	remaining, limited = quota.Remaining("read_probe")
	require.True(t, limited)
	assert.Equal(t, 3, remaining)
	assert.Equal(t, 0, gates.turnGate.activeCount())
}

func TestSlice238NonBarrierHostToolNotBlocked(t *testing.T) {
	ctx := context.Background()
	gates := newSlice238Gate(GateControllerConfig{})
	readCount := 0
	const readToolName = "test_read_only_host_tool"
	listIssues := registerNonBarrierReadOnlyTestTool(gates, readToolName, func() { readCount++ })
	_, completeWork := NewCompleteTool(DefaultProtocolToolNames().Complete, "", gates, nil)
	require.NotNil(t, listIssues)
	require.NotNil(t, completeWork)

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "read-in-flight",
		ToolName:   "read_probe",
		Category:   runtime.ToolCategoryRead,
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)

	out, err := listIssues(ctx, runtime.ToolInvocation{
		ToolCallID:    "host-list",
		ToolName:      readToolName,
		ArgumentsJSON: []byte(`{}`),
	})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
	assert.Equal(t, 1, readCount)

	blocked, err := completeWork(ctx, runtime.ToolInvocation{
		ToolCallID:    "host-done",
		ToolName:      DefaultProtocolToolNames().Complete,
		ArgumentsJSON: []byte(`{"summary":"done"}`),
	})
	require.NoError(t, err)
	assert.Contains(t, blocked.TextResultForLLM, "still in flight")
	assert.Contains(t, blocked.TextResultForLLM, `"accepted":false`)

	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID: "read-in-flight",
		ToolName:   "read_probe",
		Succeeded:  true,
	})
	require.NoError(t, err)
	out, err = completeWork(ctx, runtime.ToolInvocation{
		ToolCallID:    "host-done-2",
		ToolName:      DefaultProtocolToolNames().Complete,
		ArgumentsJSON: []byte(`{"summary":"done"}`),
	})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
}

func TestSlice238NonBarrierHostToolKeepsFrontGates(t *testing.T) {
	ctx := context.Background()
	gates := newSlice238Gate(GateControllerConfig{})
	const readToolName = "test_read_only_host_tool"
	listIssues := registerNonBarrierReadOnlyTestTool(gates, readToolName, nil)
	require.NotNil(t, listIssues)

	gates.mu.Lock()
	gates.checkpointPending = true
	gates.mu.Unlock()
	out, err := listIssues(ctx, runtime.ToolInvocation{
		ToolCallID:    "list-checkpoint",
		ToolName:      readToolName,
		ArgumentsJSON: []byte(`{}`),
	})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultFailure, out.ResultType)
	assert.Contains(t, out.TextResultForLLM, "checkpoint")

	paused := false
	pausedGates := newSlice238Gate(GateControllerConfig{
		PauseRequested: func() bool { return paused },
	})
	pausedList := registerNonBarrierReadOnlyTestTool(pausedGates, readToolName, nil)
	paused = true
	out, err = pausedList(ctx, runtime.ToolInvocation{
		ToolCallID:    "list-paused",
		ToolName:      readToolName,
		ArgumentsJSON: []byte(`{}`),
	})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultFailure, out.ResultType)
	assert.Contains(t, out.TextResultForLLM, "pause")
}

func registerNonBarrierReadOnlyTestTool(gates *GateController, name string, onCall func()) runtime.ToolHandler {
	gates.RegisterHostToolSpec(runtime.HostToolSpec{Name: name, RequiresNonHostDrain: false})
	return gates.WrapReadOnlyHostTool(name, func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if onCall != nil {
			onCall()
		}
		return modelAcceptedJSON(map[string]any{"ok": true}), nil
	})
}

func TestFormatInterjectionsContextUsesConfiguredPauseTool(t *testing.T) {
	items := []HumanInterjection{{Message: "confirm before proceeding", WaitForConfirmation: true}}
	if got := FormatInterjectionsContext(items, ""); !strings.Contains(got, "call "+DefaultProtocolToolNames().PauseForHuman) {
		t.Fatalf("empty pause tool must fall back to default: %q", got)
	}
	if got := FormatInterjectionsContext(items, "phase_human"); !strings.Contains(got, "call phase_human") {
		t.Fatalf("custom pause tool must be rendered: %q", got)
	}
}
