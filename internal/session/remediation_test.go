package session_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newPendingWorkGates returns a GateController already locked by Gate 2 plus its real Work protocol
// handlers, wired to the given hook double.
func newPendingWorkGates(t *testing.T, hooks *mockHooks) (*session.GateController, map[string]runtime.ToolHandler) {
	t.Helper()
	opts := session.WorkProtocolOptions{
		WritablePaths: []string{"internal/**"},
	}
	gates := newTestGateController(session.GateControllerConfig{
		Hooks:               hooks,
		CheckpointToolCalls: 1,
		CheckpointInterval:  time.Hour,
		WritablePaths:       opts.WritablePaths,
	})
	_, handlers := session.WorkProtocolTools(gates, opts)

	ctx := context.Background()
	seed, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{HookCallID: "seed", ToolCallID: "seed", ToolName: "bash"})
	require.NoError(t, err)
	require.True(t, seed.Allow)
	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
		HookCallID: "seed", ToolCallID: "seed", ToolName: "bash", Succeeded: true,
	}))
	require.True(t, gates.CheckpointPending())
	return gates, handlers
}

func checkpointArgs() map[string]any {
	return map[string]any{
		"completed":  []string{"did work"},
		"next_steps": []string{"continue"},
	}
}

func TestGate2RemediationGraceUnlocksNonCheckpointTools(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{unauthQueue: [][]string{{"README.md"}}}
	gates, handlers := newPendingWorkGates(t, hooks)

	out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers},
		"c1", session.ToolSofaCheckpoint, checkpointArgs())
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, "README.md")
	assert.Contains(t, out.TextResultForLLM, "remediation grace budget")
	assert.Contains(t, out.TextResultForLLM, session.ToolSofaGitignore)
	assert.True(t, gates.CheckpointPending(), "a rejected checkpoint must keep Gate 2 armed")

	// The first grace call is allowed and reports the remaining budget.
	allowed, preErr := gates.PreToolUse(ctx, runtime.PreToolUseInput{HookCallID: "b1", ToolCallID: "b1", ToolName: "bash"})
	require.NoError(t, preErr)
	require.True(t, allowed.Allow, "a remediable rejection must unlock the tools needed to fix the workspace")
	assert.Contains(t, allowed.AdditionalContext, "remediation grace")

	// Completion stays blocked: a handoff must never ride the remediation budget.
	blocked, blockErr := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers},
		"c2", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
	require.NoError(t, blockErr)
	assert.NotContains(t, blocked.TextResultForLLM, `"accepted":true`)
	assert.Contains(t, blocked.TextResultForLLM, session.ToolSofaCheckpoint)
}

func TestGate2RemediationGraceBudgetIsConsumedAndThenRelocks(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{unauthQueue: [][]string{{"README.md"}}}
	gates, handlers := newPendingWorkGates(t, hooks)

	_, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers},
		"c1", session.ToolSofaCheckpoint, checkpointArgs())
	require.NoError(t, err)

	for i := 0; i < session.RemediationGraceCalls; i++ {
		out, preErr := callBuiltInTool(ctx, runtime.SessionConfig{PreToolUseHook: gates.PreToolUse, PostToolUseHook: gates.PostToolUse},
			fmt.Sprintf("grace-%d", i), "bash", map[string]any{"command": "rm -rf build"}, true)
		require.NoError(t, preErr)
		require.Truef(t, out.Allow, "grace call %d of %d must be allowed", i+1, session.RemediationGraceCalls)
	}

	out, preErr := callBuiltInTool(ctx, runtime.SessionConfig{PreToolUseHook: gates.PreToolUse, PostToolUseHook: gates.PostToolUse},
		"grace-exhausted", "bash", map[string]any{"command": "ls"}, true)
	require.NoError(t, preErr)
	assert.False(t, out.Allow, "Gate 2 must re-lock once the grace budget is consumed")
	assert.Contains(t, out.DenyReason, session.ToolSofaCheckpoint)
}

func TestGate2RemediationEscalatesAfterFourConsecutiveFailures(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{unauthQueue: [][]string{
		{"a.txt"}, {"b.txt"}, {"c.txt"}, {"d.txt"},
	}}
	gates, handlers := newPendingWorkGates(t, hooks)

	for i := 1; i <= 3; i++ {
		out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers},
			fmt.Sprintf("c%d", i), session.ToolSofaCheckpoint, checkpointArgs())
		require.NoError(t, err)
		assert.Containsf(t, out.TextResultForLLM, "remediation grace budget",
			"remediable failure %d must still grant a grace budget", i)
	}

	out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers},
		"c4", session.ToolSofaCheckpoint, checkpointArgs())
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, session.ToolSofaRequestDecision,
		"the 4th consecutive remediable failure must instruct the Agent to escalate")
	assert.NotContains(t, out.TextResultForLLM, "remediation grace budget")

	// No grace calls remain, and the denial points at the escalation tool rather than a retry loop.
	denied, preErr := gates.PreToolUse(ctx, runtime.PreToolUseInput{HookCallID: "b1", ToolCallID: "b1", ToolName: "bash"})
	require.NoError(t, preErr)
	require.False(t, denied.Allow)
	assert.Contains(t, denied.DenyReason, session.ToolSofaRequestDecision)
}

func TestGate2RemediationNonRemediableFailureNeverGrantsGrace(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{ckptErrs: []error{errors.New("git push rejected: non-fast-forward")}}
	gates, handlers := newPendingWorkGates(t, hooks)

	out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers},
		"c1", session.ToolSofaCheckpoint, checkpointArgs())
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, "git push rejected")
	assert.Contains(t, out.TextResultForLLM, session.ToolSofaRequestDecision)

	denied, preErr := gates.PreToolUse(ctx, runtime.PreToolUseInput{HookCallID: "b1", ToolCallID: "b1", ToolName: "bash"})
	require.NoError(t, preErr)
	assert.False(t, denied.Allow, "a non-remediable failure must not unlock any grace calls")
	assert.Contains(t, denied.DenyReason, session.ToolSofaRequestDecision)
}

func TestGate2RemediationTypedWorkspaceLimitErrorGrantsGrace(t *testing.T) {
	ctx := context.Background()
	limitErr := &git.WorkspaceLimitError{
		ChangedFiles:   1,
		FileLimit:      git.MaxStagedFiles,
		MaxFileBytes:   git.MaxStagedFileBytes,
		OversizedCount: 1,
		OversizedFiles: []git.OversizedWorkspaceFile{{Path: "build/huge.bin", Size: git.MaxStagedFileBytes + 1}},
	}
	hooks := &mockHooks{ckptErrs: []error{fmt.Errorf("workspace validation error: %w", limitErr)}}
	gates, handlers := newPendingWorkGates(t, hooks)

	out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers},
		"c1", session.ToolSofaCheckpoint, checkpointArgs())
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, "build/huge.bin")
	assert.Contains(t, out.TextResultForLLM, "remediation grace budget")

	allowed, preErr := gates.PreToolUse(ctx, runtime.PreToolUseInput{HookCallID: "b1", ToolCallID: "b1", ToolName: "bash"})
	require.NoError(t, preErr)
	assert.True(t, allowed.Allow)
}

func TestGate2RemediationCountersResetAfterSuccessfulCheckpoint(t *testing.T) {
	ctx := context.Background()
	hooks := &mockHooks{unauthQueue: [][]string{{"a.txt"}, {"b.txt"}}}
	gates, handlers := newPendingWorkGates(t, hooks)

	for i := 1; i <= 2; i++ {
		_, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers},
			fmt.Sprintf("c%d", i), session.ToolSofaCheckpoint, checkpointArgs())
		require.NoError(t, err)
	}

	out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers},
		"c3", session.ToolSofaCheckpoint, checkpointArgs())
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
	assert.False(t, gates.CheckpointPending())

	// A fresh failure after a success must restart the consecutive counter at 1 and re-arm grace.
	next := gates.RecordRemediableWorkspaceFailure(true)
	assert.Equal(t, 1, next.ConsecutiveFailures)
	assert.False(t, next.Escalate)
}

func TestRemediationOutcomeGuidanceMessages(t *testing.T) {
	t.Parallel()
	assert.Contains(t, session.RemediationOutcome{Escalate: true}.GuidanceWithToolNames(session.SofaProtocolToolNames()), session.ToolSofaRequestDecision)
	grace := session.RemediationOutcome{Remediable: true, ConsecutiveFailures: 1, GraceCallsGranted: 10}
	assert.Contains(t, grace.GuidanceWithToolNames(session.SofaProtocolToolNames()), "10 non-checkpoint tool calls")
	assert.Contains(t, grace.GuidanceWithToolNames(session.SofaProtocolToolNames()), session.ToolSofaCompleteWork)
	plain := session.RemediationOutcome{Remediable: true, ConsecutiveFailures: 1}
	assert.NotContains(t, plain.GuidanceWithToolNames(session.SofaProtocolToolNames()), session.ToolSofaRequestDecision)
}

// guardHooks returns a hosted workspace-validation error, mirroring what the worker control hooks do
// when the pre-stage guard rejects the workspace.
type guardHooks struct {
	validateErr error
	unauth      []string
}

func (guardHooks) DrainInterjections(context.Context) ([]session.HumanInterjection, error) {
	return nil, nil
}

func (guardHooks) OnCheckpointRequested(context.Context, session.DiaryInput) error { return nil }

func (h guardHooks) ValidateWorkspaceForHandoff(context.Context) ([]string, error) {
	return h.unauth, h.validateErr
}

func TestGate2RemediationHandoffValidationErrorGrantsGrace(t *testing.T) {
	ctx := context.Background()
	limitErr := &git.WorkspaceLimitError{
		ChangedFiles:   git.MaxStagedFiles + 1,
		FileLimit:      git.MaxStagedFiles,
		MaxFileBytes:   git.MaxStagedFileBytes,
		TopDirectories: []git.WorkspaceDirCount{{Dir: "node_modules", Files: 4000}},
		SamplePaths:    []string{"node_modules/a.js"},
	}
	gates := newTestGateController(session.GateControllerConfig{
		Hooks:               guardHooks{validateErr: limitErr},
		CheckpointToolCalls: 1,
		CheckpointInterval:  time.Hour,
		WritablePaths:       []string{"internal/**"},
	})
	_, handlers := session.WorkProtocolTools(gates, session.WorkProtocolOptions{WritablePaths: []string{"internal/**"}})

	seed, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{HookCallID: "seed", ToolCallID: "seed", ToolName: "bash"})
	require.NoError(t, err)
	require.True(t, seed.Allow)
	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{
		HookCallID: "seed", ToolCallID: "seed", ToolName: "bash", Succeeded: true,
	}))

	out, err := callHostTool(ctx, runtime.SessionConfig{ToolHandlers: handlers},
		"c1", session.ToolSofaCheckpoint, checkpointArgs())
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, "node_modules")
	assert.Contains(t, out.TextResultForLLM, "remediation grace budget")

	// sofa_gitignore is a business host tool, so it also spends the remediation budget.
	gatesWithGitignore := gates
	allowed, preErr := gatesWithGitignore.PreToolUse(ctx, runtime.PreToolUseInput{HookCallID: "b1", ToolCallID: "b1", ToolName: session.ToolSofaGitignore})
	require.NoError(t, preErr)
	assert.True(t, allowed.Allow, "sofa_gitignore must be callable inside the remediation grace budget")
}
