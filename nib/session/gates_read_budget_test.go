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

type stubWorkspaceProbe struct {
	mu           sync.Mutex
	digest       string
	changedFiles []string
	err          error
	calls        int
}

func (p *stubWorkspaceProbe) Snapshot(context.Context, WorkspaceProbeRequest) (WorkspaceSnapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.err != nil {
		return WorkspaceSnapshot{}, p.err
	}
	return WorkspaceSnapshot{Digest: p.digest, ChangedFiles: append([]string(nil), p.changedFiles...)}, nil
}

func (p *stubWorkspaceProbe) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *stubWorkspaceProbe) setDigest(digest string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.digest = digest
}

func (p *stubWorkspaceProbe) setSnapshot(digest string, changedFiles ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.digest = digest
	p.changedFiles = append([]string(nil), changedFiles...)
}

// blockingWorkspaceProbe captures one digest and holds its Snapshot call until
// release is closed, simulating a slow probe completing after a newer one.
type blockingWorkspaceProbe struct {
	mu        sync.Mutex
	digest    string
	blockNext bool
	captured  chan string
	release   chan struct{}
}

func (p *blockingWorkspaceProbe) Snapshot(context.Context, WorkspaceProbeRequest) (WorkspaceSnapshot, error) {
	p.mu.Lock()
	digest := p.digest
	block := p.blockNext
	if block {
		p.blockNext = false
	}
	p.mu.Unlock()
	if block {
		p.captured <- digest
		<-p.release
	}
	return WorkspaceSnapshot{Digest: digest}, nil
}

func (p *blockingWorkspaceProbe) setDigest(digest string) {
	p.mu.Lock()
	p.digest = digest
	p.mu.Unlock()
}

func (p *blockingWorkspaceProbe) blockNextSnapshot() {
	p.mu.Lock()
	p.blockNext = true
	p.mu.Unlock()
}

func runReadToolViaGates(
	t *testing.T,
	gates *GateController,
	callID, command string,
) (runtime.PreToolUseOutput, runtime.PostToolUseOutput) {
	t.Helper()
	ctx := context.Background()
	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     callID,
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: command,
	})
	require.NoError(t, err)
	if !pre.Allow {
		return pre, runtime.PostToolUseOutput{}
	}
	post, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID:     callID,
		ToolName:       "shell",
		Succeeded:      true,
		CommandPreview: command,
	})
	require.NoError(t, err)
	return pre, post
}

func runWriteToolViaGates(t *testing.T, gates *GateController, probe *stubWorkspaceProbe, callID, nextDigest string) {
	t.Helper()
	ctx := context.Background()
	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: callID,
		ToolName:   "write_file",
		Category:   runtime.ToolCategoryWrite,
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, "write must be allowed: %s", pre.DenyReason)
	if nextDigest != "" {
		probe.setDigest(nextDigest)
	}
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID: callID,
		ToolName:   "write_file",
		Succeeded:  true,
	})
	require.NoError(t, err)
}

func runDistinctReads(t *testing.T, gates *GateController, count int) {
	t.Helper()
	for i := 1; i <= count; i++ {
		pre, _ := runReadToolViaGates(
			t,
			gates,
			fmt.Sprintf("distinct-read-%d", i),
			fmt.Sprintf("cat file%d.go", i),
		)
		require.True(t, pre.Allow, pre.DenyReason)
	}
}

func TestGateController_PostCommitStall93ShellCallsBlockedAndWarned(t *testing.T) {
	ctx := context.Background()
	probe := &stubWorkspaceProbe{digest: "sha1"}
	hooks := &watchdogResultHooks{results: []CheckpointResult{{NoChanges: false, CommitSHA: "sha2"}}}
	gates := newTestGateController(GateControllerConfig{
		Hooks:                   hooks,
		WorkspaceProbe:          probe,
		ReadOnlyCallCap:         DefaultReadOnlyCallCap,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)
	require.Equal(t, "sha1", gates.readBucket.CurrentDigest())
	require.Equal(t, "sha1", gates.readDedup.Digest())
	runWriteToolViaGates(t, gates, probe, "write-progress", "sha2")

	_, checkpoint := NewCheckpointTool(DefaultProtocolToolNames().Checkpoint, "", gates, nil)
	require.NotNil(t, checkpoint)
	payload := invokeWatchdogCheckpoint(t, checkpoint, "ckpt-progress")
	assert.Equal(t, 0, watchdogCount(t, payload))
	assertNoWatchdogWarning(t, payload)

	for i := 1; i <= 35; i++ {
		command := fmt.Sprintf("sed -n %d,10p internal/pkg%d.go", i, i)
		pre, post := runReadToolViaGates(t, gates, fmt.Sprintf("read-%d", i), command)
		require.True(t, pre.Allow, "read %d must be allowed: %s", i, pre.DenyReason)
		if i >= 25 && i <= 34 {
			assert.Contains(t, post.AdditionalContext, "[HARNESS BUDGET]",
				"soft budget advisory must start at call 25 (remaining %d)", DefaultReadOnlyCallCap-i)
		} else {
			assert.NotContains(t, post.AdditionalContext, "[HARNESS BUDGET]")
		}
	}

	blocked, _ := runReadToolViaGates(t, gates, "read-36", "sed -n 36,10p internal/pkg36.go")
	require.False(t, blocked.Allow)
	assert.Contains(t, blocked.DenyReason, "BLOCKED")
	assert.Contains(t, blocked.DenyReason, "Read-only exploration quota exhausted")

	verifierPre, verifierPost := runReadToolViaGates(t, gates, "verifier-1", "go test ./nib/session")
	require.True(t, verifierPre.Allow, "verifier command must use a probation pass at zero tokens")
	assert.NotContains(t, verifierPost.AdditionalContext, "[HARNESS BUDGET]")

	for i := 1; i <= 15; i++ {
		command := fmt.Sprintf("head -n %d internal/after%d.go", i, i)
		pre, post := runReadToolViaGates(t, gates, fmt.Sprintf("after-read-%d", i), command)
		require.True(t, pre.Allow, "post-refill read %d must be allowed: %s", i, pre.DenyReason)
		switch {
		case i == 9:
			assert.NotContains(t, post.AdditionalContext, "post-commit stall")
		case i >= 10:
			assert.Contains(t, post.AdditionalContext, "post-commit stall")
			assert.NotContains(t, post.AdditionalContext, DefaultProtocolToolNames().RequestDecision)
		}
	}

	for i := 1; i <= 10; i++ {
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: fmt.Sprintf("noop-write-%d", i),
			ToolName:   "write_file",
			Category:   runtime.ToolCategoryWrite,
		})
		require.NoError(t, err)
		require.True(t, pre.Allow)
		post, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			ToolCallID: fmt.Sprintf("noop-write-%d", i),
			ToolName:   "write_file",
			Succeeded:  true,
		})
		require.NoError(t, err)
		if i == 10 {
			assert.Contains(t, post.AdditionalContext, "post-commit stall")
			assert.Contains(t, post.AdditionalContext, DefaultProtocolToolNames().RequestDecision)
		}
	}
}

func TestGateController_PendingAdvisorySingleShotAcrossConcurrentPreToolUse(t *testing.T) {
	ctx := context.Background()
	probe := &stubWorkspaceProbe{digest: "snap-1"}
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          probe,
		SupportsPostToolContext: false,
	})
	gates.SeedWorkspaceBaseline(ctx)

	for i := 1; i <= 24; i++ {
		pre, post := runReadToolViaGates(t, gates, fmt.Sprintf("warm-%d", i),
			fmt.Sprintf("sed -n %d,5p warm%d.go", i, i))
		require.True(t, pre.Allow)
		assert.Empty(t, post.AdditionalContext, "non-context harness must not receive synchronous advisories")
	}
	pre25, post25 := runReadToolViaGates(t, gates, "warm-25", "sed -n 25,5p warm25.go")
	require.True(t, pre25.Allow)
	assert.Empty(t, post25.AdditionalContext)
	require.Contains(t, gates.pendingAdvisoryContext, "[HARNESS BUDGET]")

	type result struct {
		out runtime.PreToolUseOutput
		err error
	}
	results := make(chan result, 4)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
				ToolCallID:     fmt.Sprintf("concurrent-%d", index),
				ToolName:       "shell",
				Category:       runtime.ToolCategoryExec,
				CommandPreview: fmt.Sprintf("sed -n %d,5p concurrent%d.go", index, index),
			})
			results <- result{out: out, err: err}
		}(i)
	}
	wg.Wait()
	close(results)

	carried := 0
	for res := range results {
		require.NoError(t, res.err)
		require.True(t, res.out.Allow)
		if strings.Contains(res.out.AdditionalContext, "[HARNESS BUDGET]") {
			carried++
		}
	}
	assert.Equal(t, 0, carried,
		"a non-context harness must preserve advisories for host-tool or deny delivery")
	assert.Contains(t, gates.pendingAdvisoryContext, "[HARNESS BUDGET]",
		"allowed PreToolUse calls must not swallow the pending advisory")

	gates2 := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          &stubWorkspaceProbe{digest: "snap-2"},
		ReadOnlyCallCap:         11,
		SupportsPostToolContext: false,
	})
	gates2.SeedWorkspaceBaseline(ctx)
	_, _ = runReadToolViaGates(t, gates2, "queue-warning", "sed -n 1,5p queued.go")
	require.Contains(t, gates2.pendingAdvisoryContext, "[HARNESS BUDGET]")
	gates2.mu.Lock()
	gates2.mustPauseForHuman = true
	gates2.mu.Unlock()
	denied, err := gates2.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "denied-write",
		ToolName:   "write_file",
		Category:   runtime.ToolCategoryWrite,
	})
	require.NoError(t, err)
	require.False(t, denied.Allow)
	assert.Contains(t, denied.DenyReason, "human confirmation required")
	assert.Contains(t, denied.DenyReason, "[HARNESS BUDGET]")
	assert.Empty(t, gates2.pendingAdvisoryContext)
}

func TestGateController_HostReadOnlyToolConsumesReadBucket(t *testing.T) {
	ctx := context.Background()
	probe := &stubWorkspaceProbe{digest: "host-snap"}
	gates := newTestGateController(GateControllerConfig{WorkspaceProbe: probe})
	gates.SeedWorkspaceBaseline(ctx)

	handler := func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "read-ok " + string(call.ArgumentsJSON)}, nil
	}
	readTool := gates.WrapHostTool("sofa_prev_epoch_read_file", HostToolReadOnly, "", handler)
	invoke := func(callID, args string) runtime.ToolOutput {
		t.Helper()
		out, err := readTool(ctx, runtime.ToolInvocation{
			ToolCallID:    callID,
			ToolName:      "sofa_prev_epoch_read_file",
			ArgumentsJSON: []byte(args),
		})
		require.NoError(t, err)
		return out
	}

	first := invoke("host-read-1", `{"path":"a.go"}`)
	require.Equal(t, runtime.HostToolResultSuccess, first.ResultType, first.TextResultForLLM)
	second := invoke("host-read-2", `{"path":"a.go"}`)
	require.Equal(t, runtime.HostToolResultSuccess, second.ResultType, second.TextResultForLLM)
	assert.Contains(t, second.TextResultForLLM, "[HARNESS NOTICE]")
	third := invoke("host-read-3", `{"path":"a.go"}`)
	require.Equal(t, runtime.HostToolResultFailure, third.ResultType)
	assert.Contains(t, third.TextResultForLLM, "BLOCKED: Duplicate read")

	for i := 1; i <= 33; i++ {
		out := invoke(fmt.Sprintf("host-distinct-%d", i), fmt.Sprintf(`{"path":"file-%d.go"}`, i))
		require.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
	}
	require.Equal(t, 0, gates.readBucket.Tokens())
	require.Equal(t, 35, gates.readBucket.CallsSinceLastMutation())

	overCap := invoke("host-over-cap", `{"path":"over-cap.go"}`)
	require.Equal(t, runtime.HostToolResultFailure, overCap.ResultType)
	assert.Contains(t, overCap.TextResultForLLM, "Read-only exploration quota exhausted")

	checkpoint := gates.WrapHostTool(DefaultProtocolToolNames().Checkpoint, HostToolCheckpoint, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "checkpoint-ok"}, nil
	})
	cpOut, err := checkpoint(ctx, runtime.ToolInvocation{ToolCallID: "cp-zero", ToolName: DefaultProtocolToolNames().Checkpoint})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultSuccess, cpOut.ResultType)
	assert.Contains(t, cpOut.TextResultForLLM, "checkpoint-ok")

	decision := gates.WrapHostTool(DefaultProtocolToolNames().RequestDecision, HostToolHandoff, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "decision-ok"}, nil
	})
	decOut, err := decision(ctx, runtime.ToolInvocation{ToolCallID: "decision-zero", ToolName: DefaultProtocolToolNames().RequestDecision})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultSuccess, decOut.ResultType)
	assert.Contains(t, decOut.TextResultForLLM, "decision-ok")
}

func TestGateController_WorkspaceProbeErrorDegradesToWarning(t *testing.T) {
	ctx := context.Background()
	probe := &stubWorkspaceProbe{err: fmt.Errorf("probe temporarily unavailable")}
	var events []runtime.Event
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          probe,
		SupportsPostToolContext: true,
		OnEvent: func(ev runtime.Event) {
			events = append(events, ev)
		},
	})
	gates.SeedWorkspaceBaseline(ctx)
	pre, post := runReadToolViaGates(t, gates, "probe-err-read", "sed -n 1,5p probe.go")
	require.True(t, pre.Allow)
	require.NotEmpty(t, events)
	assert.Equal(t, runtime.EventSessionWarning, events[0].Kind)
	assert.Contains(t, events[0].Text, "workspace")
	assert.Contains(t, events[0].Text, "probe temporarily unavailable")
	assert.Empty(t, post.AdditionalContext)
	assert.Equal(t, 1, gates.readBucket.CallsSinceLastMutation())
}

func invokeConfigPreTool(t *testing.T, cfg runtime.SessionConfig, input runtime.PreToolUseInput) runtime.PreToolUseOutput {
	t.Helper()
	require.NotNil(t, cfg.PreToolUseHook)
	out, err := cfg.PreToolUseHook(context.Background(), input)
	require.NoError(t, err)
	return out
}

// runtimePrecedencePostHook mirrors GRPCSession.invokePostToolHook: PostToolUseContextHook wins
// when bound and the legacy hook is only the fallback.
func runtimePrecedencePostHook(
	t *testing.T,
	cfg runtime.SessionConfig,
	input runtime.PostToolUseInput,
) runtime.PostToolUseOutput {
	t.Helper()
	if cfg.PostToolUseContextHook != nil {
		out, err := cfg.PostToolUseContextHook(context.Background(), input)
		require.NoError(t, err)
		return out
	}
	require.NotNil(t, cfg.PostToolUseHook, "at least one post-tool hook must be bound")
	require.NoError(t, cfg.PostToolUseHook(context.Background(), input))
	return runtime.PostToolUseOutput{}
}

func TestWorkSessionAssembledConfigBindsPostToolUseContextHook(t *testing.T) {
	setup, err := prepareGenericPhase(genericWorkPhaseConfig(GenericPhaseConfig{
		BaseSession:     runtime.SessionConfig{},
		ReadOnlyCallCap: 2,
		SessionRole:     "worker",
	}), &sessionHolder{})
	require.NoError(t, err)
	require.NotNil(t, setup.sessionCfg.PostToolUseHook)
	require.NotNil(t, setup.sessionCfg.PostToolUseContextHook)

	for i, command := range []string{"sed -n 1,5p a.go", "sed -n 1,5p b.go"} {
		callID := fmt.Sprintf("cfg-read-%d", i+1)
		pre := invokeConfigPreTool(t, setup.sessionCfg, runtime.PreToolUseInput{
			ToolCallID:     callID,
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: command,
		})
		require.True(t, pre.Allow, "read %d must be allowed: %s", i+1, pre.DenyReason)
		runtimePrecedencePostHook(t, setup.sessionCfg, runtime.PostToolUseInput{
			ToolCallID:     callID,
			ToolName:       "shell",
			Succeeded:      true,
			CommandPreview: command,
		})
	}
	assert.Equal(t, 0, setup.gates.readBucket.Tokens())
	assert.Equal(t, 2, setup.gates.readBucket.CallsSinceLastMutation())

	denied := invokeConfigPreTool(t, setup.sessionCfg, runtime.PreToolUseInput{
		ToolCallID:     "cfg-read-3",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "sed -n 1,5p c.go",
	})
	assert.False(t, denied.Allow)
	assert.Contains(t, denied.DenyReason, "Read-only exploration quota exhausted")
}

func TestGateController_EventFallbackAndDefinitivePostSettleOnce(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          &stubWorkspaceProbe{digest: "snap"},
		ReadOnlyCallCap:         2,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "a",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "sed -n 1,5p a.go",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow)

	eventOut, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "event-a",
		ToolCallID: "a",
		ToolName:   "shell",
		Succeeded:  true,
	})
	require.NoError(t, err)
	assert.Contains(t, eventOut.AdditionalContext, "[HARNESS BUDGET]",
		"event fallback output carries the advisory even though the runtime may discard it")
	assert.Equal(t, 1, gates.readBucket.Tokens())
	assert.Equal(t, 1, gates.readBucket.CallsSinceLastMutation())

	definitiveOut, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID:     "hook-1",
		ToolCallID:     "a",
		ToolName:       "shell",
		Succeeded:      true,
		CommandPreview: "sed -n 1,5p a.go",
	})
	require.NoError(t, err)
	assert.Contains(t, definitiveOut.AdditionalContext, "[HARNESS BUDGET]",
		"definitive PostToolUseAck must carry the advisory discarded from the fallback")
	assert.Empty(t, gates.pendingAdvisoryContext)
	assert.Equal(t, 1, gates.readBucket.Tokens(), "definitive report must not charge again")
	assert.Equal(t, 1, gates.readBucket.CallsSinceLastMutation())
	readKey, pure := BuildCanonicalReadKey(runtime.ToolCategoryExec, "shell", nil, "sed -n 1,5p a.go")
	require.True(t, pure)
	gates.readDedup.mu.Lock()
	assert.Equal(t, 1, gates.readDedup.counts[readKey], "duplicate-read counting must settle once")
	gates.readDedup.mu.Unlock()

	next, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "b",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "sed -n 2,6p b.go",
	})
	require.NoError(t, err)
	require.True(t, next.Allow)
	assert.NotContains(t, next.AdditionalContext, "[HARNESS BUDGET]",
		"definitive delivery must consume the advisory exactly once")

	gates.mu.Lock()
	gates.mustPauseForHuman = true
	gates.mu.Unlock()
	denied, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "write-denied",
		ToolName:   "write_file",
		Category:   runtime.ToolCategoryWrite,
	})
	require.NoError(t, err)
	require.False(t, denied.Allow)
	assert.NotContains(t, denied.DenyReason, "[HARNESS BUDGET]")
}

func TestGateController_EventFallbackAdvisoryReachesNextPreToolDecision(t *testing.T) {
	ctx := context.Background()
	eventOnly := func(t *testing.T, callID string) (*GateController, runtime.PostToolUseOutput) {
		t.Helper()
		gates := newTestGateController(GateControllerConfig{
			WorkspaceProbe:          &stubWorkspaceProbe{digest: "snap"},
			ReadOnlyCallCap:         2,
			SupportsPostToolContext: true,
		})
		gates.SeedWorkspaceBaseline(ctx)
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     callID,
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "sed -n 1,5p a.go",
		})
		require.NoError(t, err)
		require.True(t, pre.Allow)
		post, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			HookCallID: "event-" + callID,
			ToolCallID: callID,
			ToolName:   "shell",
			Succeeded:  true,
		})
		require.NoError(t, err)
		require.Contains(t, post.AdditionalContext, "[HARNESS BUDGET]")
		return gates, post
	}

	t.Run("allow", func(t *testing.T) {
		gates, _ := eventOnly(t, "allow-event")
		first, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "allow-next",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "sed -n 2,6p b.go",
		})
		require.NoError(t, err)
		require.True(t, first.Allow)
		assert.Contains(t, first.AdditionalContext, "[HARNESS BUDGET]",
			"an event-only harness must still receive the advisory on the next allowed pre-tool decision")
		assert.Empty(t, gates.pendingAdvisoryContext)

		second, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "allow-after",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "sed -n 3,7p c.go",
		})
		require.NoError(t, err)
		require.True(t, second.Allow)
		assert.NotContains(t, second.AdditionalContext, "[HARNESS BUDGET]",
			"the deferred event advisory must be delivered once")
	})

	t.Run("deny", func(t *testing.T) {
		gates, _ := eventOnly(t, "deny-event")
		gates.mu.Lock()
		gates.mustPauseForHuman = true
		gates.mu.Unlock()
		first, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: "deny-next",
			ToolName:   "write_file",
			Category:   runtime.ToolCategoryWrite,
		})
		require.NoError(t, err)
		require.False(t, first.Allow)
		assert.Contains(t, first.DenyReason, "[HARNESS BUDGET]",
			"an event-only harness must receive the advisory in the next denial reason")
		assert.Empty(t, gates.pendingAdvisoryContext)

		second, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: "deny-after",
			ToolName:   "write_file",
			Category:   runtime.ToolCategoryWrite,
		})
		require.NoError(t, err)
		require.False(t, second.Allow)
		assert.NotContains(t, second.DenyReason, "[HARNESS BUDGET]",
			"the deferred event advisory must not repeat on later denials")
	})
}

func TestGateController_EventOnlyAdvisorySurvivesTurnCleanup(t *testing.T) {
	ctx := context.Background()
	newController := func() *GateController {
		gates := newTestGateController(GateControllerConfig{
			WorkspaceProbe:          &stubWorkspaceProbe{digest: "snap"},
			ReadOnlyCallCap:         2,
			SupportsPostToolContext: true,
		})
		gates.SeedWorkspaceBaseline(ctx)
		return gates
	}

	t.Run("event only", func(t *testing.T) {
		gates := newController()
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "a",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "cat a.go",
		})
		require.NoError(t, err)
		require.True(t, pre.Allow)
		eventOut, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			HookCallID: "event-a",
			ToolCallID: "a",
			ToolName:   "shell",
			Succeeded:  true,
		})
		require.NoError(t, err)
		require.Contains(t, eventOut.AdditionalContext, "[HARNESS BUDGET]")
		require.Len(t, gates.pendingPostCompletions, 1)

		gates.AbortTurnCleanup(false)
		gates.EndTurn()
		gates.BeginTurn()

		assert.Empty(t, gates.pendingPostCompletions)
		assert.Equal(t, 0, gates.turnGate.activeCount())
		next, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "b",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "cat b.go",
		})
		require.NoError(t, err)
		require.True(t, next.Allow)
		assert.Contains(t, next.AdditionalContext, "[HARNESS BUDGET]",
			"an undelivered event-only advisory must survive turn cleanup")
		assert.Empty(t, gates.pendingAdvisoryContext)

		after, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "c",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "cat c.go",
		})
		require.NoError(t, err)
		require.True(t, after.Allow)
		assert.NotContains(t, after.AdditionalContext, "[HARNESS BUDGET]",
			"the transferred advisory must be delivered exactly once")
	})

	t.Run("definitive delivery not duplicated", func(t *testing.T) {
		gates := newController()
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "a",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "cat a.go",
		})
		require.NoError(t, err)
		require.True(t, pre.Allow)
		_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			HookCallID: "event-a",
			ToolCallID: "a",
			ToolName:   "shell",
			Succeeded:  true,
		})
		require.NoError(t, err)
		definitive, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			HookCallID: "hook-1",
			ToolCallID: "a",
			ToolName:   "shell",
			Succeeded:  true,
		})
		require.NoError(t, err)
		require.Contains(t, definitive.AdditionalContext, "[HARNESS BUDGET]")

		gates.AbortTurnCleanup(false)
		gates.EndTurn()
		gates.BeginTurn()
		next, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "b",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "cat b.go",
		})
		require.NoError(t, err)
		require.True(t, next.Allow)
		assert.NotContains(t, next.AdditionalContext, "[HARNESS BUDGET]",
			"an advisory already delivered by the definitive ack must not be re-queued")
	})
}

func TestGateController_EventFirstFailedVerifierUpgradesStallWarning(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name            string
		reads           int
		supportsContext bool
		wantCalls       int
		wantStall       string
		wantSoftPrior   string
	}{
		{
			name:            "soft threshold synchronous",
			reads:           44,
			supportsContext: true,
			wantCalls:       45,
			wantStall:       "post-commit stall detected (45 consecutive",
		},
		{
			name:            "soft threshold buffered",
			reads:           44,
			supportsContext: false,
			wantCalls:       45,
			wantStall:       "post-commit stall detected (45 consecutive",
		},
		{
			name:            "hard threshold synchronous",
			reads:           59,
			supportsContext: true,
			wantCalls:       60,
			wantStall:       "post-commit stall loop detected (60 consecutive",
			wantSoftPrior:   "59 consecutive tool calls",
		},
		{
			name:            "hard threshold buffered",
			reads:           59,
			supportsContext: false,
			wantCalls:       60,
			wantStall:       "post-commit stall loop detected (60 consecutive",
			wantSoftPrior:   "59 consecutive tool calls",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gates := newTestGateController(GateControllerConfig{
				WorkspaceProbe:          &stubWorkspaceProbe{digest: "snap"},
				ReadOnlyCallCap:         100,
				SupportsPostToolContext: tc.supportsContext,
			})
			gates.SeedWorkspaceBaseline(ctx)
			runDistinctReads(t, gates, tc.reads)
			require.Equal(t, tc.reads, gates.readBucket.CallsSinceLastMutation())

			verifierPre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
				ToolCallID:     "v",
				ToolName:       "shell",
				Category:       runtime.ToolCategoryExec,
				CommandPreview: "go test ./...",
			})
			require.NoError(t, err)
			require.True(t, verifierPre.Allow, verifierPre.DenyReason)

			eventOut, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
				HookCallID: "event-v",
				ToolCallID: "v",
				ToolName:   "shell",
				Succeeded:  true,
			})
			require.NoError(t, err)
			if tc.wantSoftPrior != "" {
				if tc.supportsContext {
					require.Contains(t, eventOut.AdditionalContext, tc.wantSoftPrior)
				} else {
					require.Contains(t, gates.pendingAdvisoryContext, tc.wantSoftPrior)
				}
			}

			definitiveOut, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
				HookCallID:     "hook-1",
				ToolCallID:     "v",
				ToolName:       "shell",
				Succeeded:      false,
				CommandPreview: "go test ./...",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantCalls, gates.readBucket.CallsSinceLastMutation())

			delivered := definitiveOut.AdditionalContext
			if !tc.supportsContext {
				assert.Empty(t, delivered)
				gates.mu.Lock()
				gates.mustPauseForHuman = true
				gates.mu.Unlock()
				denied, nextErr := gates.PreToolUse(ctx, runtime.PreToolUseInput{
					ToolCallID: "after-failed-verifier",
					ToolName:   "write_file",
					Category:   runtime.ToolCategoryWrite,
				})
				require.NoError(t, nextErr)
				require.False(t, denied.Allow)
				delivered = denied.DenyReason
				gates.mu.Lock()
				assert.Empty(t, gates.pendingAdvisoryContext)
				gates.mu.Unlock()
			}

			assert.Contains(t, delivered, tc.wantStall)
			if tc.wantSoftPrior != "" {
				assert.NotContains(t, delivered, tc.wantSoftPrior,
					"the provisional 59-call warning must be replaced at the hard threshold")
				assert.Contains(t, delivered, DefaultProtocolToolNames().RequestDecision)
			}
		})
	}
}

func TestGateController_EventFirstVerifierFailureReversesProvisionalRefill(t *testing.T) {
	ctx := context.Background()
	probe := &stubWorkspaceProbe{digest: "snap"}
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          probe,
		ReadOnlyCallCap:         1,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)

	_, _ = runReadToolViaGates(t, gates, "drain", "cat a.go")
	require.Equal(t, 0, gates.readBucket.Tokens())
	require.Equal(t, 1, gates.readBucket.CallsSinceLastMutation())

	verifierPre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "v",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "go test ./...",
	})
	require.NoError(t, err)
	require.True(t, verifierPre.Allow, "verifier admission must use a probation pass: %s", verifierPre.DenyReason)
	require.Equal(t, 1, gates.readBucket.ProbationUsed())

	eventOut, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "event-v",
		ToolCallID: "v",
		ToolName:   "shell",
		Succeeded:  true,
	})
	require.NoError(t, err)
	assert.NotContains(t, eventOut.AdditionalContext, "[HARNESS BUDGET]")
	assert.Equal(t, 1, gates.readBucket.Tokens(), "event success provisionally awards the verifier refill")
	assert.Equal(t, 1, gates.readBucket.CallsSinceLastMutation())
	assert.Equal(t, 0, gates.readBucket.ProbationUsed())
	assert.Equal(t, "snap", gates.readBucket.VerifierUsedAtDigest())

	definitiveOut, err := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID:     "hook-1",
		ToolCallID:     "v",
		ToolName:       "shell",
		Succeeded:      false,
		CommandPreview: "go test ./...",
	})
	require.NoError(t, err)
	assert.NotContains(t, definitiveOut.AdditionalContext, "[HARNESS BUDGET]")
	assert.Equal(t, 0, gates.readBucket.Tokens(),
		"a definitive verifier failure must remove the provisional refill")
	assert.Equal(t, 2, gates.readBucket.CallsSinceLastMutation(),
		"the failed verifier must retain exactly one no-progress charge")
	assert.Equal(t, 1, gates.readBucket.ProbationUsed(),
		"a failed verifier must not restore the probation pass it consumed")
	assert.Empty(t, gates.readBucket.VerifierUsedAtDigest(),
		"a failed verifier must not consume the snapshot's successful-verifier credit")

	blocked, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "cat-b",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "cat b.go",
	})
	require.NoError(t, err)
	require.False(t, blocked.Allow, "the unchanged workspace must remain exhausted after definitive verifier failure")
	assert.Contains(t, blocked.DenyReason, "Read-only exploration quota exhausted")
}

func TestGateController_EventFirstVerifierFailurePreservesLaterProgress(t *testing.T) {
	ctx := context.Background()
	probe := &stubWorkspaceProbe{digest: "snap-1"}
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          probe,
		ReadOnlyCallCap:         1,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)
	_, _ = runReadToolViaGates(t, gates, "drain", "cat a.go")

	verifierPre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "v",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "go test ./...",
	})
	require.NoError(t, err)
	require.True(t, verifierPre.Allow)
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "event-v",
		ToolCallID: "v",
		ToolName:   "shell",
		Succeeded:  true,
	})
	require.NoError(t, err)

	runWriteToolViaGates(t, gates, probe, "write-progress", "snap-2")
	require.Equal(t, 1, gates.readBucket.Tokens())
	require.Equal(t, 0, gates.readBucket.CallsSinceLastMutation())

	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "hook-1",
		ToolCallID: "v",
		ToolName:   "shell",
		Succeeded:  false,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, gates.readBucket.Tokens(),
		"a late definitive failure must not undo later physical progress")
	assert.Equal(t, 0, gates.readBucket.CallsSinceLastMutation(),
		"a late definitive failure superseded by progress must not add a stalled-call charge")
	assert.Empty(t, gates.readBucket.VerifierUsedAtDigest())
}

func TestGateController_EventFirstDefinitiveFailureRollsBackQuotaOnce(t *testing.T) {
	ctx := context.Background()
	quota, err := NewQuotaTracker(map[string]int{"shell": 1})
	require.NoError(t, err)
	gates := newTestGateController(GateControllerConfig{
		Quota:                   quota,
		ReadOnlyCallCap:         2,
		SupportsPostToolContext: true,
	})

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "a",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "cat a.go",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow)
	remaining, _ := quota.Remaining("shell")
	require.Equal(t, 0, remaining)

	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "event-a",
		ToolCallID: "a",
		ToolName:   "shell",
		Succeeded:  true,
	})
	require.NoError(t, err)
	remaining, _ = quota.Remaining("shell")
	assert.Equal(t, 0, remaining)

	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "hook-1",
		ToolCallID: "a",
		ToolName:   "shell",
		Succeeded:  false,
	})
	require.NoError(t, err)
	remaining, _ = quota.Remaining("shell")
	assert.Equal(t, 1, remaining, "definitive failure must still roll back quota once")
	assert.Equal(t, 1, gates.readBucket.Tokens())
	assert.Equal(t, 1, gates.readBucket.CallsSinceLastMutation())
}

func TestGateController_AliasAndCanonicalReportsSettleOnce(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		ReadOnlyCallCap:         2,
		SupportsPostToolContext: true,
	})

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "hook-pre-a",
		ToolName:       "Bash",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "sed -n 1,3p a.go",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow)

	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID: "item-a",
		ToolName:   "shell",
		Succeeded:  true,
	})
	require.NoError(t, err)
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID: "hook-pre-a",
		ToolName:   "Bash",
		Succeeded:  true,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, gates.readBucket.Tokens())
	assert.Equal(t, 1, gates.readBucket.CallsSinceLastMutation())
}

func TestPolicyExemptPhaseDefaultsExemptReadCap(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		setup func(t *testing.T) *GateController
	}{
		{
			name: "read-only-role-policy",
			setup: func(t *testing.T) *GateController {
				t.Helper()
				setup, err := prepareGenericPhase(GenericPhaseConfig{
					SessionRole:          "reviewer",
					Policy:               testReadOnlyPolicy("reviewer"),
					ReadOnlyBudgetExempt: true,
				}, &sessionHolder{})
				require.NoError(t, err)
				require.NotNil(t, setup.sessionCfg.PostToolUseContextHook)
				return setup.gates
			},
		},
		{
			name: "read-budget-exempt-role-policy",
			setup: func(t *testing.T) *GateController {
				t.Helper()
				setup, err := prepareGenericPhase(GenericPhaseConfig{
					SessionRole:          "auditor",
					Policy:               SessionPolicy{ReadBudgetExemptRoles: []string{"auditor"}},
					ReadOnlyBudgetExempt: true,
				}, &sessionHolder{})
				require.NoError(t, err)
				require.NotNil(t, setup.sessionCfg.PostToolUseContextHook)
				return setup.gates
			},
		},
		{
			name: "read-only-permission-mode",
			setup: func(t *testing.T) *GateController {
				t.Helper()
				setup, err := prepareGenericPhase(GenericPhaseConfig{
					SessionRole:      "worker",
					ReadOnly:         true,
					ReadOnlyExecMode: turngatedomain.ReadOnlyExecAllow,
				}, &sessionHolder{})
				require.NoError(t, err)
				require.NotNil(t, setup.sessionCfg.PostToolUseContextHook)
				return setup.gates
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gates := tc.setup(t)
			handler := func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
				return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "ok"}, nil
			}
			tool := gates.WrapHostTool("sofa_prev_epoch_read_file", HostToolReadOnly, "", handler)
			invoke := func(callID, path string) runtime.ToolOutput {
				t.Helper()
				out, err := tool(ctx, runtime.ToolInvocation{
					ToolCallID:    callID,
					ToolName:      "sofa_prev_epoch_read_file",
					ArgumentsJSON: []byte(fmt.Sprintf(`{"path":%q}`, path)),
				})
				require.NoError(t, err)
				return out
			}
			for i := 1; i <= DefaultReadOnlyCallCap+1; i++ {
				out := invoke(fmt.Sprintf("distinct-%d", i), fmt.Sprintf("file-%d.go", i))
				require.Equal(t, runtime.HostToolResultSuccess, out.ResultType,
					"distinct read %d must be exempt: %s", i, out.TextResultForLLM)
			}
			first := invoke("dup-1", "repeat.go")
			require.Equal(t, runtime.HostToolResultSuccess, first.ResultType)
			second := invoke("dup-2", "repeat.go")
			require.Equal(t, runtime.HostToolResultSuccess, second.ResultType)
			third := invoke("dup-3", "repeat.go")
			require.Equal(t, runtime.HostToolResultFailure, third.ResultType)
			assert.Contains(t, third.TextResultForLLM, "Duplicate read")
		})
	}
}

func TestQCNegotiationAssembledHooksExemptReadCapButKeepDedup(t *testing.T) {
	cases := []struct {
		name string
		cfg  GenericPhaseConfig
	}{
		{
			name: "defaults",
			cfg: GenericPhaseConfig{
				SessionRole:      "qc-negotiation",
				ReadOnly:         true,
				ReadOnlyExecMode: turngatedomain.ReadOnlyExecAllow,
			},
		},
		{
			name: "explicit-read-only",
			cfg: GenericPhaseConfig{
				BaseSession:      runtime.SessionConfig{PermissionMode: readOnlyPermissionMode},
				SessionRole:      "qc-negotiation",
				ReadOnly:         true,
				ReadOnlyExecMode: turngatedomain.ReadOnlyExecAllow,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setup, err := prepareGenericPhase(tc.cfg, &sessionHolder{})
			require.NoError(t, err)
			setup.gates.BindSession(
				newCloseTestSession("qc-negotiation"),
				withV2TestCapabilities(runtime.Capabilities{HarnessName: "qc-negotiation"}),
				runtime.DefaultHostToolNamespace,
			)
			require.NotNil(t, setup.sessionCfg.PreToolUseHook)
			require.NotNil(t, setup.sessionCfg.PostToolUseContextHook)

			for i := 1; i <= DefaultReadOnlyCallCap+5; i++ {
				callID := fmt.Sprintf("distinct-%d", i)
				command := fmt.Sprintf("cat file%d.go", i)
				pre := invokeConfigPreTool(t, setup.sessionCfg, runtime.PreToolUseInput{
					ToolCallID:     callID,
					ToolName:       "shell",
					Category:       runtime.ToolCategoryExec,
					CommandPreview: command,
				})
				require.True(t, pre.Allow, "distinct read %d must be exempt: %s", i, pre.DenyReason)
				runtimePrecedencePostHook(t, setup.sessionCfg, runtime.PostToolUseInput{
					ToolCallID:     callID,
					ToolName:       "shell",
					Succeeded:      true,
					CommandPreview: command,
				})
			}

			for i := 1; i <= 3; i++ {
				pre := invokeConfigPreTool(t, setup.sessionCfg, runtime.PreToolUseInput{
					ToolCallID:     fmt.Sprintf("repeat-%d", i),
					ToolName:       "shell",
					Category:       runtime.ToolCategoryExec,
					CommandPreview: "cat repeat.go",
				})
				if i < 3 {
					require.True(t, pre.Allow, "duplicate read %d must be allowed: %s", i, pre.DenyReason)
					runtimePrecedencePostHook(t, setup.sessionCfg, runtime.PostToolUseInput{
						ToolCallID:     fmt.Sprintf("repeat-%d", i),
						ToolName:       "shell",
						Succeeded:      true,
						CommandPreview: "cat repeat.go",
					})
					continue
				}
				assert.False(t, pre.Allow)
				assert.Contains(t, pre.DenyReason, "Duplicate read")
			}
		})
	}
}

func TestPolicy280aLockedPhaseDenialAndHandoffAdvisoryUseInjectedConfig(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{
		LockedPhasePolicy: &LockedPhasePolicy{ToolLockDenialReason: "custom lock denial"},
		HandoffPolicy:     HandoffPolicy{DrainingAdvisory: "custom draining advisory"},
	})
	out, err := invokeGatePreTool(context.Background(), gates, "locked-custom", "shell", runtime.ToolCategoryExec, "echo hi")
	require.NoError(t, err)
	assert.False(t, out.Allow)
	assert.Equal(t, "custom lock denial", out.DenyReason)

	gates.mu.Lock()
	gates.queuePendingAdvisoryLocked("custom draining advisory")
	gates.queuePendingAdvisoryLocked(handoffDrainingAdvisory)
	gates.removePendingHandoffAdvisoryLocked()
	assert.NotContains(t, gates.pendingAdvisoryContext, "custom draining advisory")
	assert.NotContains(t, gates.pendingAdvisoryContext, handoffDrainingAdvisory)
	gates.mu.Unlock()
}

type failingDrainHooks struct {
	NoopControlHooks
	err error
}

func (h failingDrainHooks) DrainInterjections(context.Context) ([]HumanInterjection, error) {
	return nil, h.err
}

func TestGateController_PendingAdvisoryConsumedOnEarlyPreToolReturns(t *testing.T) {
	ctx := context.Background()
	const warning = "[HARNESS BUDGET] queued early-return advisory"

	drainErr := newTestGateController(GateControllerConfig{
		Hooks: failingDrainHooks{err: fmt.Errorf("drain offline")},
	})
	drainErr.mu.Lock()
	drainErr.queuePendingAdvisoryLocked(warning)
	drainErr.mu.Unlock()
	denied, err := drainErr.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "drain-err",
		ToolName:   "write_file",
		Category:   runtime.ToolCategoryWrite,
	})
	require.NoError(t, err)
	require.False(t, denied.Allow)
	assert.Contains(t, denied.DenyReason, "drain human interjections")
	assert.Contains(t, denied.DenyReason, warning)
	assert.Empty(t, drainErr.pendingAdvisoryContext)

	retry := newTestGateController(GateControllerConfig{SupportsPostToolContext: true})
	first, err := retry.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "same-id",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "sed -n 1,3p a.go",
	})
	require.NoError(t, err)
	require.True(t, first.Allow)
	retry.mu.Lock()
	retry.queuePendingAdvisoryLocked(warning)
	retry.mu.Unlock()
	repeated, err := retry.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "same-id",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "sed -n 1,3p a.go",
	})
	require.NoError(t, err)
	require.True(t, repeated.Allow)
	assert.Contains(t, repeated.AdditionalContext, warning)
	assert.Empty(t, retry.pendingAdvisoryContext)
}

func TestGateController_AnonymousReadDedup(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name                 string
		role                 string
		mode                 string
		policy               SessionPolicy
		readOnlyBudgetExempt bool
	}{
		{name: "writable"},
		{name: "read-only-role-exempt", role: "reviewer", policy: testReadOnlyPolicy("reviewer"), readOnlyBudgetExempt: true},
		{name: "read-only-permission-exempt", mode: "read_only"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gates := newTestGateController(GateControllerConfig{
				SessionRole:             tc.role,
				PermissionMode:          tc.mode,
				Policy:                  tc.policy,
				ReadOnlyBudgetExempt:    tc.readOnlyBudgetExempt,
				ReadOnlyCallCap:         10,
				SupportsPostToolContext: true,
			})
			readAnon := func() runtime.PreToolUseOutput {
				pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
					ToolName:       "shell",
					Category:       runtime.ToolCategoryExec,
					CommandPreview: "cat a",
				})
				require.NoError(t, err)
				if pre.Allow {
					_, postErr := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
						ToolName:       "shell",
						Succeeded:      true,
						CommandPreview: "cat a",
					})
					require.NoError(t, postErr)
				}
				return pre
			}
			require.True(t, readAnon().Allow)
			require.True(t, readAnon().Allow)
			third := readAnon()
			assert.False(t, third.Allow)
			assert.Contains(t, third.DenyReason, "Duplicate read")
		})
	}
}

func TestGateController_AnonymousPostDoesNotBorrowNamedMetadata(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		ReadOnlyCallCap:         5,
		SupportsPostToolContext: true,
	})
	preNamed, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "named-1",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "cat named",
	})
	require.NoError(t, err)
	require.True(t, preNamed.Allow)

	for i := 0; i < 2; i++ {
		pre, preErr := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "cat anon",
		})
		require.NoError(t, preErr)
		require.True(t, pre.Allow)
		_, postErr := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			ToolName:       "shell",
			Succeeded:      true,
			CommandPreview: "cat anon",
		})
		require.NoError(t, postErr)
	}
	third, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "cat anon",
	})
	require.NoError(t, err)
	assert.False(t, third.Allow)
	assert.Contains(t, third.DenyReason, "Duplicate read")
	_slotNamed1, okNamed1 := gates.turnGate.slotFor("tc:named-1")
	assert.True(t, okNamed1)
	assert.Equal(t, "shell", _slotNamed1.toolName)
	assert.True(t, okNamed1)
}

func TestGateController_TurnCleanupClearsReadMetadata(t *testing.T) {
	ctx := context.Background()
	quota, err := NewQuotaTracker(map[string]int{"shell": 1})
	require.NoError(t, err)
	gates := newTestGateController(GateControllerConfig{
		Quota:                   quota,
		SupportsPostToolContext: true,
	})
	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "a",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "cat a",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow)
	require.Equal(t, 1, gates.turnGate.activeCount())
	_, okSlotA := gates.turnGate.slotFor("tc:a")
	require.True(t, okSlotA)

	gates.AbortTurnCleanup(true)
	assert.Equal(t, 0, gates.turnGate.activeCount())
	assert.Empty(t, gates.turnGate.allSlots())
	assert.Empty(t, gates.settledReadCalls)
	assert.Equal(t, 0, gates.ActiveToolCalls())
	remaining, _ := quota.Remaining("shell")
	assert.Equal(t, 1, remaining)
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID:     "a",
		ToolName:       "shell",
		Succeeded:      true,
		CommandPreview: "cat a",
	})
	require.NoError(t, err)
	assert.Equal(t, DefaultReadOnlyCallCap, gates.readBucket.Tokens(),
		"late completion after abort must not settle")
	assert.Equal(t, 0, gates.readBucket.CallsSinceLastMutation())

	pre2, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "b",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "cat b",
	})
	require.NoError(t, err)
	require.True(t, pre2.Allow)
	gates.EndTurn()
	assert.Equal(t, 0, gates.turnGate.activeCount())
	assert.Equal(t, 0, gates.turnGate.activeCount())
}

func TestGateController_StaleProbeDoesNotResetBudget(t *testing.T) {
	ctx := context.Background()

	newBlockingController := func(t *testing.T) (*GateController, *blockingWorkspaceProbe) {
		t.Helper()
		probe := &blockingWorkspaceProbe{
			digest:   "before",
			captured: make(chan string, 1),
			release:  make(chan struct{}),
		}
		gates := newTestGateController(GateControllerConfig{
			WorkspaceProbe:          probe,
			ReadOnlyCallCap:         2,
			SupportsPostToolContext: true,
		})
		gates.SeedWorkspaceBaseline(ctx)
		return gates, probe
	}

	t.Run("non-host post", func(t *testing.T) {
		gates, probe := newBlockingController(t)
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "delayed-read",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "cat a.go",
		})
		require.NoError(t, err)
		require.True(t, pre.Allow)

		probe.blockNextSnapshot()
		delayed := make(chan error, 1)
		go func() {
			_, postErr := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
				ToolCallID:     "delayed-read",
				ToolName:       "shell",
				Succeeded:      true,
				CommandPreview: "cat a.go",
			})
			delayed <- postErr
		}()
		require.Equal(t, "before", <-probe.captured)

		preWrite, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: "write-progress",
			ToolName:   "write_file",
			Category:   runtime.ToolCategoryWrite,
		})
		require.NoError(t, err)
		require.True(t, preWrite.Allow)
		probe.setDigest("after")
		_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			ToolCallID: "write-progress",
			ToolName:   "write_file",
			Succeeded:  true,
		})
		require.NoError(t, err)
		require.Equal(t, "after", gates.readBucket.CurrentDigest())

		_, _ = runReadToolViaGates(t, gates, "after-read-1", "cat a.go")
		_, _ = runReadToolViaGates(t, gates, "after-read-2", "cat a.go")
		require.Equal(t, 0, gates.readBucket.Tokens())
		require.Equal(t, 2, gates.readBucket.CallsSinceLastMutation())

		close(probe.release)
		require.NoError(t, <-delayed)

		assert.Equal(t, "after", gates.readBucket.CurrentDigest(),
			"an older probe must not roll the bucket digest back")
		assert.Equal(t, "after", gates.readDedup.Digest(),
			"an older probe must not clear duplicate-read history")
		assert.Equal(t, 0, gates.readBucket.Tokens(),
			"an older probe must not refill the exhausted bucket")
		assert.GreaterOrEqual(t, gates.readBucket.CallsSinceLastMutation(), 2)

		third, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "after-read-3",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "cat a.go",
		})
		require.NoError(t, err)
		assert.False(t, third.Allow)
		assert.Contains(t, third.DenyReason, "Duplicate read")
	})

	t.Run("host post", func(t *testing.T) {
		gates, probe := newBlockingController(t)
		handler := func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
			return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "read-ok"}, nil
		}
		readTool := gates.WrapHostTool("sofa_prev_epoch_read_file", HostToolReadOnly, "", handler)
		invoke := func(callID string) runtime.ToolOutput {
			out, callErr := readTool(ctx, runtime.ToolInvocation{
				ToolCallID:    callID,
				ToolName:      "sofa_prev_epoch_read_file",
				ArgumentsJSON: []byte(`{"file_path":"a.txt"}`),
			})
			require.NoError(t, callErr)
			return out
		}

		probe.blockNextSnapshot()
		hostDelayed := make(chan error, 1)
		go func() {
			_, callErr := readTool(ctx, runtime.ToolInvocation{
				ToolCallID:    "host-delayed",
				ToolName:      "sofa_prev_epoch_read_file",
				ArgumentsJSON: []byte(`{"file_path":"a.txt"}`),
			})
			hostDelayed <- callErr
		}()
		require.Equal(t, "before", <-probe.captured)

		preWrite, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: "write-progress",
			ToolName:   "write_file",
			Category:   runtime.ToolCategoryWrite,
		})
		require.NoError(t, err)
		require.True(t, preWrite.Allow)
		probe.setDigest("after")
		_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			ToolCallID: "write-progress",
			ToolName:   "write_file",
			Succeeded:  true,
		})
		require.NoError(t, err)
		require.Equal(t, "after", gates.readBucket.CurrentDigest())

		first := invoke("host-after-1")
		require.Equal(t, runtime.HostToolResultSuccess, first.ResultType, first.TextResultForLLM)
		second := invoke("host-after-2")
		require.Equal(t, runtime.HostToolResultSuccess, second.ResultType, second.TextResultForLLM)
		require.Equal(t, 0, gates.readBucket.Tokens())
		require.Equal(t, 2, gates.readBucket.CallsSinceLastMutation())

		close(probe.release)
		require.NoError(t, <-hostDelayed)

		assert.Equal(t, "after", gates.readBucket.CurrentDigest())
		assert.Equal(t, "after", gates.readDedup.Digest())
		assert.Equal(t, 0, gates.readBucket.Tokens())
		assert.GreaterOrEqual(t, gates.readBucket.CallsSinceLastMutation(), 2)

		third := invoke("host-after-3")
		assert.Equal(t, runtime.HostToolResultFailure, third.ResultType)
		assert.Contains(t, third.TextResultForLLM, "Duplicate read")
	})
}

func TestGateController_StaleCompletionAccountingScopedToSnapshot(t *testing.T) {
	ctx := context.Background()
	newController := func(t *testing.T, callCap int) (*GateController, *blockingWorkspaceProbe) {
		t.Helper()
		probe := &blockingWorkspaceProbe{
			digest:   "before",
			captured: make(chan string, 1),
			release:  make(chan struct{}),
		}
		gates := newTestGateController(GateControllerConfig{
			WorkspaceProbe:          probe,
			ReadOnlyCallCap:         callCap,
			SupportsPostToolContext: true,
		})
		gates.SeedWorkspaceBaseline(ctx)
		return gates, probe
	}
	writeProgress := func(t *testing.T, gates *GateController, probe *blockingWorkspaceProbe) {
		t.Helper()
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID: "write-progress",
			ToolName:   "write_file",
			Category:   runtime.ToolCategoryWrite,
		})
		require.NoError(t, err)
		require.True(t, pre.Allow)
		probe.setDigest("after")
		_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			ToolCallID: "write-progress",
			ToolName:   "write_file",
			Succeeded:  true,
		})
		require.NoError(t, err)
		require.Equal(t, "after", gates.readBucket.CurrentDigest())
	}

	t.Run("delayed verifier cannot refill newer snapshot", func(t *testing.T) {
		gates, probe := newController(t, 2)
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "delayed-verifier",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "go test ./...",
		})
		require.NoError(t, err)
		require.True(t, pre.Allow)
		probe.blockNextSnapshot()
		done := make(chan error, 1)
		go func() {
			_, postErr := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
				ToolCallID:     "delayed-verifier",
				ToolName:       "shell",
				Succeeded:      true,
				CommandPreview: "go test ./...",
			})
			done <- postErr
		}()
		require.Equal(t, "before", <-probe.captured)

		writeProgress(t, gates, probe)
		for i, command := range []string{"cat a.go", "cat b.go"} {
			preRead, _ := runReadToolViaGates(t, gates, fmt.Sprintf("after-read-%d", i+1), command)
			require.True(t, preRead.Allow)
		}
		require.Equal(t, 0, gates.readBucket.Tokens())
		require.Equal(t, 2, gates.readBucket.CallsSinceLastMutation())

		close(probe.release)
		require.NoError(t, <-done)
		assert.Equal(t, 0, gates.readBucket.Tokens())
		assert.Equal(t, 2, gates.readBucket.CallsSinceLastMutation())
		assert.Empty(t, gates.readBucket.VerifierUsedAtDigest())
		assert.Equal(t, "after", gates.readBucket.CurrentDigest())

		denied, preErr := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "after-read-3",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "cat c.go",
		})
		require.NoError(t, preErr)
		assert.False(t, denied.Allow)
		assert.Contains(t, denied.DenyReason, "quota exhausted")
	})

	t.Run("non-host delayed read cannot consume newer dedup budget", func(t *testing.T) {
		gates, probe := newController(t, 2)
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "delayed-read",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "cat a.go",
		})
		require.NoError(t, err)
		require.True(t, pre.Allow)
		probe.blockNextSnapshot()
		done := make(chan error, 1)
		go func() {
			_, postErr := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
				ToolCallID:     "delayed-read",
				ToolName:       "shell",
				Succeeded:      true,
				CommandPreview: "cat a.go",
			})
			done <- postErr
		}()
		require.Equal(t, "before", <-probe.captured)

		writeProgress(t, gates, probe)
		first, _ := runReadToolViaGates(t, gates, "after-read-1", "cat a.go")
		require.True(t, first.Allow)
		close(probe.release)
		require.NoError(t, <-done)

		second, _ := runReadToolViaGates(t, gates, "after-read-2", "cat a.go")
		assert.True(t, second.Allow, "a stale read must not count as the second read on the new snapshot: %s", second.DenyReason)
		third, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "after-read-3",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "cat a.go",
		})
		require.NoError(t, err)
		assert.False(t, third.Allow)
		assert.Contains(t, third.DenyReason, "Duplicate read")
	})

	t.Run("host delayed read cannot consume newer dedup budget", func(t *testing.T) {
		gates, probe := newController(t, 2)
		handler := func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
			return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "read-ok"}, nil
		}
		readTool := gates.WrapHostTool("sofa_prev_epoch_read_file", HostToolReadOnly, "", handler)
		invoke := func(callID string) runtime.ToolOutput {
			out, callErr := readTool(ctx, runtime.ToolInvocation{
				ToolCallID:    callID,
				ToolName:      "sofa_prev_epoch_read_file",
				ArgumentsJSON: []byte(`{"file_path":"a.txt"}`),
			})
			require.NoError(t, callErr)
			return out
		}

		probe.blockNextSnapshot()
		delayed := make(chan error, 1)
		go func() {
			_, callErr := readTool(ctx, runtime.ToolInvocation{
				ToolCallID:    "host-delayed",
				ToolName:      "sofa_prev_epoch_read_file",
				ArgumentsJSON: []byte(`{"file_path":"a.txt"}`),
			})
			delayed <- callErr
		}()
		require.Equal(t, "before", <-probe.captured)

		writeProgress(t, gates, probe)
		first := invoke("host-after-1")
		require.Equal(t, runtime.HostToolResultSuccess, first.ResultType, first.TextResultForLLM)
		close(probe.release)
		require.NoError(t, <-delayed)

		second := invoke("host-after-2")
		assert.Equal(t, runtime.HostToolResultSuccess, second.ResultType,
			"a stale host read must not count as the second read on the new snapshot: %s", second.TextResultForLLM)
		third := invoke("host-after-3")
		assert.Equal(t, runtime.HostToolResultFailure, third.ResultType)
		assert.Contains(t, third.TextResultForLLM, "Duplicate read")
	})

	t.Run("concurrent completion on unchanged snapshot still accounts", func(t *testing.T) {
		gates, probe := newController(t, 4)
		pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "delayed-read",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "cat a.go",
		})
		require.NoError(t, err)
		require.True(t, pre.Allow)
		probe.blockNextSnapshot()
		done := make(chan error, 1)
		go func() {
			_, postErr := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
				ToolCallID:     "delayed-read",
				ToolName:       "shell",
				Succeeded:      true,
				CommandPreview: "cat a.go",
			})
			done <- postErr
		}()
		require.Equal(t, "before", <-probe.captured)

		preRead, _ := runReadToolViaGates(t, gates, "same-snapshot-read", "cat b.go")
		require.True(t, preRead.Allow)
		close(probe.release)
		require.NoError(t, <-done)
		assert.Equal(t, "before", gates.readBucket.CurrentDigest())
		assert.Equal(t, 2, gates.readBucket.Tokens())
		assert.Equal(t, 2, gates.readBucket.CallsSinceLastMutation())

		repeat, _ := runReadToolViaGates(t, gates, "repeat-1", "cat a.go")
		require.True(t, repeat.Allow)
		third, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     "repeat-2",
			ToolName:       "shell",
			Category:       runtime.ToolCategoryExec,
			CommandPreview: "cat a.go",
		})
		require.NoError(t, err)
		assert.False(t, third.Allow)
		assert.Contains(t, third.DenyReason, "Duplicate read")
	})
}

func TestGateController_QuotaDenialDoesNotSpendProbation(t *testing.T) {
	ctx := context.Background()
	quota, err := NewQuotaTracker(map[string]int{"mystery": 0, "business_x": 0})
	require.NoError(t, err)
	gates := newTestGateController(GateControllerConfig{
		Quota:                   quota,
		ReadOnlyCallCap:         1,
		SupportsPostToolContext: true,
	})

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "drain",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "cat a.go",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow)
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID:     "drain",
		ToolName:       "shell",
		Succeeded:      true,
		CommandPreview: "cat a.go",
	})
	require.NoError(t, err)
	require.Equal(t, 0, gates.readBucket.Tokens())
	require.Equal(t, 0, gates.readBucket.ProbationUsed())

	for i := 1; i <= 2; i++ {
		denied, preErr := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:     fmt.Sprintf("quota-%d", i),
			ToolName:       "mystery",
			Category:       runtime.ToolCategoryUnspecified,
			CommandPreview: "make thing",
		})
		require.NoError(t, preErr)
		require.False(t, denied.Allow)
		assert.Contains(t, denied.DenyReason, "quota exhausted")
		assert.Equal(t, 0, gates.readBucket.ProbationUsed(), "quota denial must not spend probation")
	}

	eligible, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "verify",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "go test ./...",
	})
	require.NoError(t, err)
	assert.True(t, eligible.Allow, "eligible verifier must use a preserved probation pass: %s", eligible.DenyReason)
	assert.Equal(t, 1, gates.readBucket.ProbationUsed())

	hostHandler := func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "ok"}, nil
	}
	hostTool := gates.WrapHostTool("mystery_host", HostToolBusiness, "business_x", hostHandler)
	for i := 1; i <= 2; i++ {
		out, invokeErr := hostTool(ctx, runtime.ToolInvocation{
			ToolCallID: fmt.Sprintf("host-quota-%d", i),
			ToolName:   "mystery_host",
		})
		require.NoError(t, invokeErr)
		require.Equal(t, runtime.HostToolResultFailure, out.ResultType)
		assert.Contains(t, out.TextResultForLLM, "quota exhausted")
		assert.Equal(t, 1, gates.readBucket.ProbationUsed(), "host quota denial must not spend probation")
	}
	unlimited := gates.WrapHostTool("free_host", HostToolBusiness, "", hostHandler)
	freeOut, err := unlimited(ctx, runtime.ToolInvocation{ToolCallID: "host-free", ToolName: "free_host"})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultSuccess, freeOut.ResultType, freeOut.TextResultForLLM)
	assert.Equal(t, 2, gates.readBucket.ProbationUsed())
}

type workTestOpener struct {
	sess *issue82Session
}

func (o *workTestOpener) Capabilities(context.Context) (runtime.Capabilities, error) {
	return withV2TestCapabilities(runtime.Capabilities{HarnessName: "work-test"}), nil
}

func (o *workTestOpener) Open(_ context.Context, cfg runtime.SessionConfig) (runtime.Session, error) {
	o.sess.cfg = cfg
	return o.sess, nil
}

func TestRunWorkPhaseBaselineProbeWarningReachesOnEvent(t *testing.T) {
	ctx := context.Background()
	probe := &stubWorkspaceProbe{err: errors.New("baseline probe unavailable")}
	sess := newIssue82Session("baseline-warning", func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
		return issue82CompleteWork(t, tctx, s)
	})
	var recorder closeEventRecorder
	res, err := runGenericWorkPhase(ctx, GenericPhaseConfig{
		Opener:         &workTestOpener{sess: sess},
		Prompt:         "finish work",
		WorkspaceProbe: probe,
		Hooks:          &issue82Hooks{},
		SessionRole:    "worker",
		OnEvent:        recorder.onEvent,
	})
	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	warnings := recorder.warnings()
	require.NotEmpty(t, warnings, "initial workspace probe failure must reach WorkSessionConfig.OnEvent")
	assert.Contains(t, warnings[0].Text, "workspace")
	assert.Contains(t, warnings[0].Text, "baseline probe unavailable")
}

func TestGateController_UnsettledGraceCompletionBlocksForcedHandoff(t *testing.T) {
	ctx := context.Background()
	probe := &blockingWorkspaceProbe{
		digest:   "snap",
		captured: make(chan string, 1),
		release:  make(chan struct{}),
	}
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          probe,
		ReadOnlyCallCap:         10,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)
	gates.BeginTurn()
	gen := gates.SessionGeneration()
	require.False(t, gates.ObserveSessionEvent(gen, handoffPressureEvent(164000, 200000, 0.82)))

	callIDs := make([]string, DefaultHandoffGraceToolCalls)
	previews := make([]string, DefaultHandoffGraceToolCalls)
	for i := 0; i < DefaultHandoffGraceToolCalls; i++ {
		callIDs[i] = fmt.Sprintf("grace-verify-%d", i)
		previews[i] = fmt.Sprintf("go test ./pkg%d", i)
		pre, err := invokeGatePreTool(ctx, gates, callIDs[i], "shell", runtime.ToolCategoryExec, previews[i])
		require.NoError(t, err)
		require.True(t, pre.Allow, "grace call %d denied: %s", i, pre.DenyReason)
	}
	for i := 0; i < DefaultHandoffGraceToolCalls-2; i++ {
		_, err := invokeGatePostToolContext(ctx, gates, callIDs[i], "shell", true, previews[i])
		require.NoError(t, err)
		requireNoPreemptSignal(t, gates)
	}

	probe.blockNextSnapshot()
	fifthDone := make(chan error, 1)
	go func() {
		_, err := invokeGatePostToolContext(ctx, gates, callIDs[4], "shell", true, previews[4])
		fifthDone <- err
	}()
	select {
	case <-probe.captured:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the fifth grace probe to block")
	}

	_, err := invokeGatePostToolContext(ctx, gates, callIDs[3], "shell", true, previews[3])
	require.NoError(t, err)
	requireNoPreemptSignal(t, gates)
	assert.Equal(t, 1, gates.ActiveToolCalls(), "the blocked fifth post callback must remain active")
	assert.Contains(t, gates.FactLedgerSnapshot(), "go test ./pkg3")
	assert.NotContains(t, gates.FactLedgerSnapshot(), "go test ./pkg4")

	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, gates.WaitForZeroActiveTools(waitCtx), context.DeadlineExceeded)

	close(probe.release)
	select {
	case err := <-fifthDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the fifth grace post callback")
	}
	assert.Equal(t, TurnPreemptContextHandoff, requirePreemptSignal(t, gates))
	assert.Contains(t, gates.FactLedgerSnapshot(), "go test ./pkg4")
	assert.Zero(t, gates.ActiveToolCalls())
}

func TestGateController_RereadLedgerInvalidationRequiresSuccessfulCompletion(t *testing.T) {
	t.Run("failed reread keeps modified warning", func(t *testing.T) {
		gates, probe, gen := newLedgerTestGates(t)
		runLedgerRead(t, gates, "read-initial", true)
		markLedgerFileModified(t, gates, probe)
		runLedgerRead(t, gates, "read-failed", false)

		advisory := collectCompactionFactAdvisory(t, gates, gen)
		unmodified, modified := splitSnapshotReadSections(t, advisory)
		assert.Contains(t, modified, "a.txt")
		assert.NotContains(t, unmodified, "- a.txt")
	})

	t.Run("aborted reread keeps modified warning", func(t *testing.T) {
		gates, probe, gen := newLedgerTestGates(t)
		runLedgerRead(t, gates, "read-initial", true)
		markLedgerFileModified(t, gates, probe)
		pre, err := gates.PreToolUse(context.Background(), ledgerReadInput("read-aborted"))
		require.NoError(t, err)
		require.True(t, pre.Allow, pre.DenyReason)
		gates.AbortTurnCleanup(true)

		advisory := collectCompactionFactAdvisory(t, gates, gen)
		unmodified, modified := splitSnapshotReadSections(t, advisory)
		assert.Contains(t, modified, "a.txt")
		assert.NotContains(t, unmodified, "- a.txt")
	})

	t.Run("successful reread clears modified warning", func(t *testing.T) {
		gates, probe, gen := newLedgerTestGates(t)
		runLedgerRead(t, gates, "read-initial", true)
		markLedgerFileModified(t, gates, probe)
		runLedgerRead(t, gates, "read-success", true)

		advisory := collectCompactionFactAdvisory(t, gates, gen)
		unmodified, modified := splitSnapshotReadSections(t, advisory)
		assert.Empty(t, modified)
		assert.Contains(t, unmodified, "- a.txt (lines 1-10)\n")
	})
}

func TestGateController_EventFallbackReadInvalidatedByLaterWrite(t *testing.T) {
	gates, probe, gen := newLedgerTestGates(t)
	ctx := context.Background()

	pre, err := gates.PreToolUse(ctx, ledgerReadInput("event-read"))
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "event-event-read",
		ToolCallID: "event-read",
		ToolName:   "Read",
		Succeeded:  true,
	})
	require.NoError(t, err)

	writePre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "edit-a",
		ToolName:       "edit_file",
		Category:       runtime.ToolCategoryWrite,
		ArgumentsJSON:  []byte(`{"file_path":"a.txt"}`),
		CommandPreview: "edit_file a.txt",
	})
	require.NoError(t, err)
	require.True(t, writePre.Allow, writePre.DenyReason)
	probe.setSnapshot("snap-2", "a.txt")
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID:     "edit-a",
		ToolName:       "edit_file",
		Succeeded:      true,
		CommandPreview: "edit_file a.txt",
	})
	require.NoError(t, err)

	gates.AbortTurnCleanup(false)
	advisory := collectCompactionFactAdvisory(t, gates, gen)
	unmodified, modified := splitSnapshotReadSections(t, advisory)
	assert.NotContains(t, unmodified, "a.txt",
		"an event-only read replayed after a later write must not be advertised as current")
	assert.Contains(t, modified, "a.txt",
		"a provisional read superseded by a later write must be invalidated")
}

func TestGateController_EventFirstVerifierFailureReconcilesLedgerAction(t *testing.T) {
	gates, _, _ := newLedgerTestGates(t)
	ctx := context.Background()

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "verifier",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "go test ./pkg",
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "event-verifier",
		ToolCallID: "verifier",
		ToolName:   "shell",
		Succeeded:  true,
	})
	require.NoError(t, err)
	require.Contains(t, gates.FactLedgerSnapshot(), "EXEC go test ./pkg succeeded")

	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID:  "hook-verifier",
		ToolCallID:  "verifier",
		ToolName:    "shell",
		Succeeded:   false,
		HasExitCode: true,
		ExitCode:    1,
	})
	require.NoError(t, err)
	gates.AbortTurnCleanup(false)

	snapshot := gates.FactLedgerSnapshot()
	assert.Contains(t, snapshot, "EXEC go test ./pkg exit=1 (failed)")
	assert.NotContains(t, snapshot, "EXEC go test ./pkg succeeded")
	assert.Equal(t, 1, strings.Count(snapshot, "- EXEC go test ./pkg"))
}

func newLedgerTestGates(t *testing.T) (*GateController, *stubWorkspaceProbe, uint64) {
	t.Helper()
	ctx := context.Background()
	probe := &stubWorkspaceProbe{digest: "snap-1"}
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          probe,
		ReadOnlyCallCap:         10,
		SupportsPostToolContext: true,
		DenyFeedbackMode:        runtime.DenyFeedbackInline,
	})
	gates.SeedWorkspaceBaseline(ctx)
	return gates, probe, gates.SessionGeneration()
}

func ledgerReadInput(callID string) runtime.PreToolUseInput {
	return runtime.PreToolUseInput{
		ToolCallID:    callID,
		ToolName:      "Read",
		Category:      runtime.ToolCategoryRead,
		ArgumentsJSON: []byte(`{"file_path":"a.txt","start_line":1,"end_line":10}`),
	}
}

func runLedgerRead(t *testing.T, gates *GateController, callID string, succeeded bool) {
	t.Helper()
	ctx := context.Background()
	pre, err := gates.PreToolUse(ctx, ledgerReadInput(callID))
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID: callID,
		ToolName:   "Read",
		Succeeded:  succeeded,
	})
	require.NoError(t, err)
}

func markLedgerFileModified(t *testing.T, gates *GateController, probe *stubWorkspaceProbe) {
	t.Helper()
	ctx := context.Background()
	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:    "edit-a",
		ToolName:      "edit_file",
		Category:      runtime.ToolCategoryWrite,
		ArgumentsJSON: []byte(`{"file_path":"a.txt"}`),
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	probe.setSnapshot("snap-2", "a.txt")
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		ToolCallID:     "edit-a",
		ToolName:       "edit_file",
		Succeeded:      true,
		CommandPreview: "edit_file a.txt",
	})
	require.NoError(t, err)
}

func collectCompactionFactAdvisory(t *testing.T, gates *GateController, gen uint64) string {
	t.Helper()
	require.True(t, gates.ObserveSessionEvent(gen, runtime.Event{Kind: runtime.EventCompactionCompleted}))
	gates.EnqueueCompactionRecoverySnapshot()
	out, err := gates.PreToolUse(context.Background(), runtime.PreToolUseInput{
		ToolCallID: "consume-advisory",
		ToolName:   "write_file",
		Category:   runtime.ToolCategoryWrite,
	})
	require.NoError(t, err)
	require.True(t, out.Allow, out.DenyReason)
	return out.AdditionalContext
}

func TestGateController_PendingAdvisoryPreservedWithoutPostToolContext(t *testing.T) {
	ctx := context.Background()
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          &stubWorkspaceProbe{digest: "advisory-snap"},
		ReadOnlyCallCap:         11,
		SupportsPostToolContext: false,
		DenyFeedbackMode:        runtime.DenyFeedbackInline,
	})
	gates.SeedWorkspaceBaseline(ctx)

	pre, post := runReadToolViaGates(t, gates, "advisory-read-0", "sed -n 1,5p a.go")
	require.True(t, pre.Allow, pre.DenyReason)
	assert.NotContains(t, post.AdditionalContext, "[HARNESS BUDGET]")
	gates.mu.Lock()
	queued := gates.pendingAdvisoryContext
	gates.mu.Unlock()
	require.Contains(t, queued, "[HARNESS BUDGET]",
		"the first read past the soft threshold must queue a real budget advisory")

	allowed, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID:     "advisory-read-1",
		ToolName:       "shell",
		Category:       runtime.ToolCategoryExec,
		CommandPreview: "sed -n 1,5p b.go",
	})
	require.NoError(t, err)
	require.True(t, allowed.Allow, allowed.DenyReason)
	assert.NotContains(t, allowed.AdditionalContext, "[HARNESS BUDGET]",
		"inline allow must not consume the pending advisory without PostToolUse context")
	gates.mu.Lock()
	assert.Contains(t, gates.pendingAdvisoryContext, "[HARNESS BUDGET]")
	gates.mustPauseForHuman = true
	gates.mu.Unlock()

	denied, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "advisory-deny-1",
		ToolName:   "write_file",
		Category:   runtime.ToolCategoryWrite,
	})
	require.NoError(t, err)
	require.False(t, denied.Allow)
	assert.Contains(t, denied.DenyReason, "[HARNESS BUDGET]")
	gates.mu.Lock()
	assert.Empty(t, gates.pendingAdvisoryContext)
	gates.mu.Unlock()

	secondDeny, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "advisory-deny-2",
		ToolName:   "write_file",
		Category:   runtime.ToolCategoryWrite,
	})
	require.NoError(t, err)
	require.False(t, secondDeny.Allow)
	assert.NotContains(t, secondDeny.DenyReason, "[HARNESS BUDGET]",
		"the preserved advisory must be delivered exactly once")
}

func TestGateController_DualChannelSingleChargeAndEscalationRollback(t *testing.T) {
	ctx := context.Background()

	tools := []runtime.BuiltinToolSpec{
		{Name: "Read", Category: runtime.ToolCategoryRead, PathArgKeys: []string{"file_path"}},
		{Name: "write_probe", Category: runtime.ToolCategoryWrite, PathArgKeys: []string{"path"}},
	}
	t.Run("dual channel read charges once", func(t *testing.T) {
		gates := newSlice238Gate(GateControllerConfig{ReadOnlyCallCap: 10, BuiltinTools: tools})
		first, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:    "dual-read-hook",
			ToolName:      "Read",
			Category:      runtime.ToolCategoryRead,
			ArgumentsJSON: []byte(`{"file_path":"a.txt"}`),
			Channel:       runtime.ObservationChannelHook,
		})
		require.NoError(t, err)
		require.True(t, first.Allow, first.DenyReason)
		second, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolName:      "Read",
			Category:      runtime.ToolCategoryRead,
			ArgumentsJSON: []byte(`{"file_path":"a.txt"}`),
			Channel:       runtime.ObservationChannelPermission,
		})
		require.NoError(t, err)
		require.True(t, second.Allow, second.DenyReason)
		_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			ToolCallID: "dual-read-hook",
			ToolName:   "Read",
			Succeeded:  true,
		})
		require.NoError(t, err)
		assert.Equal(t, 9, gates.readBucket.Tokens(), "multi-channel read must charge the bucket once")
		assert.Equal(t, 1, gates.readBucket.CallsSinceLastMutation())
		assert.Equal(t, 0, gates.turnGate.activeCount())
	})

	t.Run("permission escalation rolls back once", func(t *testing.T) {
		quota, err := NewQuotaTracker(map[string]int{"Read": 3})
		require.NoError(t, err)
		gates := newSlice238Gate(GateControllerConfig{
			SessionRole: "qc", Policy: testReadOnlyPolicy("qc"), ReadOnlyCheckpointRole: true,
			Quota: quota, BuiltinTools: tools,
		})
		first, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:    "dual-1",
			ToolName:      "Read",
			Category:      runtime.ToolCategoryRead,
			ArgumentsJSON: []byte(`{}`),
			Channel:       runtime.ObservationChannelHook,
		})
		require.NoError(t, err)
		require.True(t, first.Allow, first.DenyReason)
		remaining, limited := quota.Remaining("Read")
		require.True(t, limited)
		require.Equal(t, 2, remaining)

		escalated, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolCallID:    "dual-1",
			ToolName:      "Read",
			Category:      runtime.ToolCategoryWrite,
			ArgumentsJSON: []byte(`{}`),
			Channel:       runtime.ObservationChannelPermission,
		})
		require.NoError(t, err)
		assert.False(t, escalated.Allow)
		assert.Contains(t, escalated.DenyReason, "write tools are denied")
		remaining, limited = quota.Remaining("Read")
		require.True(t, limited)
		assert.Equal(t, 3, remaining, "escalation denial must roll back quota exactly once")
		assert.Equal(t, 0, gates.turnGate.activeCount())
	})
}

func TestGateController_AnonymousPermissionEscalationRollback(t *testing.T) {
	cases := []struct {
		name, hookID, permissionID string
		limit                      int
	}{
		{name: "shared native id control", hookID: "native-1", permissionID: "native-1", limit: 3},
		{name: "both channels anonymous", limit: 3},
		{name: "hook anonymous permission native", permissionID: "permission-native-1", limit: 3},
		{name: "hook native permission anonymous", hookID: "hook-native-1", limit: 3},
		{name: "anonymous last quota ticket", limit: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runAnonymousEscalationCase(t, tc.hookID, tc.permissionID, tc.limit)
		})
	}
}

func runAnonymousEscalationCase(t *testing.T, hookID, permissionID string, limit int) {
	t.Helper()
	ctx := context.Background()
	quota, err := NewQuotaTracker(map[string]int{"file_tool": limit})
	require.NoError(t, err)
	gates := newSlice238Gate(GateControllerConfig{
		SessionRole:            "qc",
		Policy:                 testReadOnlyPolicy("qc"),
		ReadOnlyCheckpointRole: true,
		Quota:                  quota,
		BuiltinTools: []runtime.BuiltinToolSpec{
			{Name: "file_tool", Category: runtime.ToolCategoryRead, PathArgKeys: []string{"path"}},
		},
	})
	args := []byte(`{"path":"a.go"}`)
	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: hookID, ToolName: "file_tool", Category: runtime.ToolCategoryRead,
		ArgumentsJSON: args, Channel: runtime.ObservationChannelHook,
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	remaining, limited := quota.Remaining("file_tool")
	require.True(t, limited)
	require.Equal(t, limit-1, remaining)

	denied, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: permissionID, ToolName: "file_tool", Category: runtime.ToolCategoryWrite,
		ArgumentsJSON: args, Channel: runtime.ObservationChannelPermission,
	})
	require.NoError(t, err)
	assert.False(t, denied.Allow)
	assert.Contains(t, denied.DenyReason, "write tools are denied")
	remaining, limited = quota.Remaining("file_tool")
	require.True(t, limited)
	assert.Equal(t, limit, remaining, "denied permission escalation must restore the original ticket")
	assert.Zero(t, gates.turnGate.activeCount())
	assertAnonymousTerminalAccepted(t, ctx, gates)
}

func TestGateController_AnonymousPermissionEscalationAmbiguityFailsClosed(t *testing.T) {
	ctx := context.Background()
	quota, err := NewQuotaTracker(map[string]int{"file_tool": 3})
	require.NoError(t, err)
	gates := newSlice238Gate(GateControllerConfig{
		SessionRole:            "qc",
		Policy:                 testReadOnlyPolicy("qc"),
		ReadOnlyCheckpointRole: true,
		Quota:                  quota,
		BuiltinTools: []runtime.BuiltinToolSpec{
			{Name: "file_tool", Category: runtime.ToolCategoryRead, PathArgKeys: []string{"path"}},
		},
	})
	args := []byte(`{"path":"a.go"}`)
	for i := 0; i < 2; i++ {
		out, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
			ToolName: "file_tool", Category: runtime.ToolCategoryRead,
			ArgumentsJSON: args, Channel: runtime.ObservationChannelHook,
		})
		require.NoError(t, err)
		require.True(t, out.Allow, out.DenyReason)
	}
	require.Equal(t, 2, gates.turnGate.activeCount())

	denied, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolName: "file_tool", Category: runtime.ToolCategoryWrite,
		ArgumentsJSON: args, Channel: runtime.ObservationChannelPermission,
	})
	require.NoError(t, err)
	assert.False(t, denied.Allow)
	remaining, limited := quota.Remaining("file_tool")
	require.True(t, limited)
	assert.Equal(t, 1, remaining, "ambiguous escalation must only roll back its own ticket")
	assert.Equal(t, 2, gates.turnGate.activeCount(), "ambiguous escalation must not steal either admission")
}

func assertAnonymousTerminalAccepted(t *testing.T, ctx context.Context, gates *GateController) {
	t.Helper()
	ran := false
	finish := gates.WrapHostTool(
		DefaultProtocolToolNames().Complete,
		HostToolCompleteWork,
		"",
		func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
			ran = true
			return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "finished"}, nil
		},
	)
	out, err := finish(ctx, runtime.ToolInvocation{ToolName: DefaultProtocolToolNames().Complete, ArgumentsJSON: []byte(`{}`)})
	require.NoError(t, err)
	assert.True(t, ran, "terminal host handler must run once admission drained: %s", out.TextResultForLLM)
}

func TestGateController_AnonymousStreamCompletionSettlement(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name, phase, nativeID string
		streamFirst           bool
	}{
		{name: "work stream before post", phase: "work", streamFirst: true},
		{name: "qc stream before post", phase: "qc", streamFirst: true},
		{name: "readonly stream before post", phase: "readonly", streamFirst: true},
		{name: "qc post before stream control", phase: "qc"},
		{name: "qc native id stream fallback control", phase: "qc", nativeID: "native-1", streamFirst: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runAnonymousCompletionCase(t, ctx, tc.phase, tc.nativeID, tc.streamFirst)
		})
	}
	t.Run("duplicate stream completion settles once", func(t *testing.T) {
		runDuplicateAnonymousCompletionCase(t, ctx)
	})
}

func openWiredPhaseForCompletion(t *testing.T, ctx context.Context, phase string) wiredPhase {
	t.Helper()
	var wired wiredPhase
	switch phase {
	case "work":
		wired = openWiredWorkPhase(t, ctx, "")
	case "qc":
		wired = openWiredQCPhase(t, ctx, "")
	case "readonly":
		wired = openWiredReadOnlyPhase(t, ctx, "")
	default:
		t.Fatalf("unknown phase %q", phase)
	}
	t.Cleanup(wired.gates.turnGate.clearSlots)
	return wired
}

func runAnonymousCompletionCase(t *testing.T, ctx context.Context, phase, nativeID string, streamFirst bool) {
	t.Helper()
	wired := openWiredPhaseForCompletion(t, ctx, phase)
	gates := wired.gates
	probe := &stubWorkspaceProbe{digest: "unchanged-workspace"}
	gates.workspaceProbe = probe
	args := []byte(`{"file_path":"a.go"}`)
	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: nativeID, ToolName: "Read", Category: runtime.ToolCategoryRead,
		ArgumentsJSON: args, Channel: runtime.ObservationChannelHook,
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	wired.opened.emit(runtime.Event{
		Kind: runtime.EventToolExecutionStart, ToolCallID: nativeID, ToolName: "Read", ArgumentsJSON: args,
	})
	complete := func() {
		if nativeID != "" {
			_, postErr := gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
				HookCallID: "event-" + nativeID, ToolCallID: nativeID, ToolName: "Read", Succeeded: true,
			})
			require.NoError(t, postErr)
		}
		wired.opened.emit(runtime.Event{
			Kind: runtime.EventToolExecutionComplete, ToolCallID: nativeID, ToolName: "Read", ArgumentsJSON: args,
		})
	}
	if streamFirst {
		complete()
	}
	_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "post-hook", ToolCallID: nativeID, ToolName: "Read",
		ArgumentsJSON: args, Channel: runtime.ObservationChannelHook, Succeeded: true,
	})
	require.NoError(t, err)
	if !streamFirst {
		complete()
	}
	assert.Zero(t, gates.ActiveToolCalls())
	assert.Equal(t, 1, probe.callCount(), "stream completion + definitive PostToolUse must sample workspace once")
	assertAnonymousTerminalAccepted(t, ctx, gates)
}

func runDuplicateAnonymousCompletionCase(t *testing.T, ctx context.Context) {
	t.Helper()
	wired := openWiredPhaseForCompletion(t, ctx, "qc")
	gates := wired.gates
	probe := &stubWorkspaceProbe{digest: "unchanged-workspace"}
	gates.workspaceProbe = probe
	args := []byte(`{"file_path":"a.go"}`)
	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolName: "Read", Category: runtime.ToolCategoryRead,
		ArgumentsJSON: args, Channel: runtime.ObservationChannelHook,
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	wired.opened.emit(runtime.Event{Kind: runtime.EventToolExecutionStart, ToolName: "Read", ArgumentsJSON: args})
	for i := 0; i < 2; i++ {
		wired.opened.emit(runtime.Event{Kind: runtime.EventToolExecutionComplete, ToolName: "Read", ArgumentsJSON: args})
	}
	for i := 0; i < 2; i++ {
		_, err = gates.PostToolUseContext(ctx, runtime.PostToolUseInput{
			HookCallID: "post-hook", ToolName: "Read",
			ArgumentsJSON: args, Channel: runtime.ObservationChannelHook, Succeeded: true,
		})
		require.NoError(t, err)
	}
	wired.opened.emit(runtime.Event{Kind: runtime.EventToolExecutionComplete, ToolName: "Read", ArgumentsJSON: args})
	assert.Zero(t, gates.ActiveToolCalls())
	assert.Equal(t, 1, probe.callCount(), "duplicate completion channels must settle and sample once")
	assertAnonymousTerminalAccepted(t, ctx, gates)
}

func TestGateController_AllowedEscalationMergesAdmission(t *testing.T) {
	ctx := context.Background()
	gate := newSlice238Gate(GateControllerConfig{
		ReadOnlyCallCap: 10,
		BuiltinTools: []runtime.BuiltinToolSpec{
			{Name: "file_tool", Category: runtime.ToolCategoryRead, PathArgKeys: []string{"path"}},
		},
	})
	args := []byte(`{"path":"a.go"}`)
	pre, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolName: "file_tool", Category: runtime.ToolCategoryRead,
		ArgumentsJSON: args, Channel: runtime.ObservationChannelHook,
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	require.Equal(t, 1, gate.turnGate.activeCount())

	escalated, err := gate.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolName: "file_tool", Category: runtime.ToolCategoryWrite,
		ArgumentsJSON: args, Channel: runtime.ObservationChannelPermission,
	})
	require.NoError(t, err)
	require.True(t, escalated.Allow, escalated.DenyReason)
	assert.Equal(t, 1, gate.turnGate.activeCount(), "allowed escalation must merge into the admitted slot")
	assert.Equal(t, 10, gate.readBucket.Tokens())
	assert.Zero(t, gate.readBucket.CallsSinceLastMutation())

	_, err = gate.PostToolUseContext(ctx, runtime.PostToolUseInput{
		HookCallID: "post-hook", ToolName: "file_tool",
		ArgumentsJSON: args, Channel: runtime.ObservationChannelHook, Succeeded: true,
	})
	require.NoError(t, err)
	assert.Zero(t, gate.ActiveToolCalls(), "definitive PostToolUse must settle the merged admission")
	assert.Equal(t, 9, gate.readBucket.Tokens(), "merged escalation must charge the read bucket once")
	assert.Equal(t, 1, gate.readBucket.CallsSinceLastMutation())
	assertAnonymousTerminalAccepted(t, ctx, gate)
}
