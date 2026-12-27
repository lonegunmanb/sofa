package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type watchdogResultHooks struct {
	NoopControlHooks
	results []CheckpointResult
	calls   int
}

func (h *watchdogResultHooks) OnCheckpointRequestedWithResult(context.Context, DiaryInput) (CheckpointResult, error) {
	if len(h.results) == 0 {
		return CheckpointResult{}, nil
	}
	idx := h.calls
	if idx >= len(h.results) {
		idx = len(h.results) - 1
	}
	h.calls++
	return h.results[idx], nil
}

type watchdogCheckpointOptions struct {
	HasCustomTerminate bool
	SessionRole        string
	WritablePaths      []string
}

func newWatchdogCheckpointHandler(t *testing.T, cfg GateControllerConfig, opts watchdogCheckpointOptions) runtime.ToolHandler {
	t.Helper()
	gates := newTestGateController(cfg)
	if strings.TrimSpace(opts.SessionRole) != "" {
		gates.SetSessionRole(opts.SessionRole)
	}
	_, handler := NewCheckpointTool(DefaultProtocolToolNames().Checkpoint, "", gates, opts.WritablePaths)
	require.NotNil(t, handler)
	return handler
}

func invokeWatchdogCheckpoint(t *testing.T, handler runtime.ToolHandler, callID string) map[string]any {
	t.Helper()
	out, err := handler(context.Background(), runtime.ToolInvocation{
		ToolCallID:    callID,
		ToolName:      DefaultProtocolToolNames().Checkpoint,
		ArgumentsJSON: []byte(`{"completed":["reviewed files"],"next_steps":["continue"]}`),
	})
	require.NoError(t, err)
	require.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(out.TextResultForLLM), &payload))
	require.Equal(t, true, payload["accepted"])
	return payload
}

func watchdogCount(t *testing.T, payload map[string]any) int {
	t.Helper()
	raw, ok := payload["consecutive_no_change_checkpoints"]
	if !ok {
		return 0
	}
	value, ok := raw.(float64)
	require.True(t, ok, "consecutive_no_change_checkpoints must be numeric")
	return int(value)
}

func watchdogGuidance(payload map[string]any) (string, string) {
	warning, _ := payload["warning"].(string)
	guidance, _ := payload["guidance"].(string)
	return warning, guidance
}

func assertNoWatchdogWarning(t *testing.T, payload map[string]any) {
	t.Helper()
	warning, guidance := watchdogGuidance(payload)
	assert.Empty(t, warning)
	assert.Empty(t, guidance)
}

func TestCheckpointWatchdogBelowSoftThresholdHasNoWarning(t *testing.T) {
	hooks := &watchdogResultHooks{results: []CheckpointResult{{NoChanges: true}}}
	handler := newWatchdogCheckpointHandler(t,
		GateControllerConfig{Hooks: hooks},
		watchdogCheckpointOptions{HasCustomTerminate: true},
	)

	for i := 1; i <= 3; i++ {
		payload := invokeWatchdogCheckpoint(t, handler, fmt.Sprintf("ckpt-%d", i))
		assert.Equal(t, i, watchdogCount(t, payload))
		assertNoWatchdogWarning(t, payload)
	}
}

func TestCheckpointWatchdogSoftGuidanceAtFour(t *testing.T) {
	hooks := &watchdogResultHooks{results: []CheckpointResult{{NoChanges: true}}}
	handler := newWatchdogCheckpointHandler(t,
		GateControllerConfig{Hooks: hooks},
		watchdogCheckpointOptions{HasCustomTerminate: true},
	)

	for i := 1; i <= 3; i++ {
		payload := invokeWatchdogCheckpoint(t, handler, fmt.Sprintf("ckpt-%d", i))
		assertNoWatchdogWarning(t, payload)
	}

	payload := invokeWatchdogCheckpoint(t, handler, "ckpt-4")
	assert.Equal(t, 4, watchdogCount(t, payload))
	warning, guidance := watchdogGuidance(payload)
	require.NotEmpty(t, warning)
	require.NotEmpty(t, guidance)
	combined := strings.ToLower(warning + " " + guidance)
	assert.Contains(t, combined, "stop re-reading")
	assert.Contains(t, combined, "spec")
	assert.Contains(t, combined, "plan")
	assert.Contains(t, combined, "implement")
}

func TestCheckpointWatchdogHardEscalationAtEight(t *testing.T) {
	hooks := &watchdogResultHooks{results: []CheckpointResult{{NoChanges: true}}}
	handler := newWatchdogCheckpointHandler(t,
		GateControllerConfig{Hooks: hooks},
		watchdogCheckpointOptions{HasCustomTerminate: true},
	)

	for i := 1; i <= 7; i++ {
		payload := invokeWatchdogCheckpoint(t, handler, fmt.Sprintf("ckpt-%d", i))
		assert.Equal(t, i, watchdogCount(t, payload))
		if i >= DefaultNoChangeCheckpointSoftThreshold {
			warning, guidance := watchdogGuidance(payload)
			combined := strings.ToLower(warning + " " + guidance)
			assert.NotContains(t, combined, DefaultProtocolToolNames().RequestDecision)
		}
	}

	payload := invokeWatchdogCheckpoint(t, handler, "ckpt-8")
	assert.Equal(t, DefaultNoChangeCheckpointHardThreshold, watchdogCount(t, payload))
	warning, guidance := watchdogGuidance(payload)
	require.NotEmpty(t, warning)
	require.NotEmpty(t, guidance)
	combined := strings.ToLower(warning + " " + guidance)
	assert.Contains(t, combined, "concrete file progress")
	assert.Contains(t, combined, DefaultProtocolToolNames().RequestDecision)
}

func TestCheckpointWatchdogResetsWhenCheckpointHasChanges(t *testing.T) {
	hooks := &watchdogResultHooks{results: []CheckpointResult{
		{NoChanges: true},
		{NoChanges: true},
		{NoChanges: true},
		{NoChanges: true},
		{NoChanges: false, CommitSHA: "sha-advanced"},
		{NoChanges: true},
	}}
	handler := newWatchdogCheckpointHandler(t,
		GateControllerConfig{Hooks: hooks},
		watchdogCheckpointOptions{HasCustomTerminate: true},
	)

	for i := 1; i <= 4; i++ {
		_ = invokeWatchdogCheckpoint(t, handler, fmt.Sprintf("ckpt-%d", i))
	}

	changed := invokeWatchdogCheckpoint(t, handler, "ckpt-5")
	_, hasCounter := changed["consecutive_no_change_checkpoints"]
	assert.False(t, hasCounter, "a checkpoint with changes must omit the no-change counter")
	assertNoWatchdogWarning(t, changed)

	afterReset := invokeWatchdogCheckpoint(t, handler, "ckpt-6")
	assert.Equal(t, 1, watchdogCount(t, afterReset))
	assertNoWatchdogWarning(t, afterReset)
}

func TestCheckpointWatchdogResetsWhenNoChangesReportsAdvancedCommit(t *testing.T) {
	hooks := &watchdogResultHooks{results: []CheckpointResult{
		{NoChanges: true, CommitSHA: "sha-a"},
		{NoChanges: true, CommitSHA: "sha-a"},
		{NoChanges: true, CommitSHA: "sha-a"},
		{NoChanges: true, CommitSHA: "sha-b"},
		{NoChanges: true, CommitSHA: "sha-b"},
	}}
	handler := newWatchdogCheckpointHandler(t,
		GateControllerConfig{Hooks: hooks},
		watchdogCheckpointOptions{HasCustomTerminate: true},
	)

	for i := 1; i <= 3; i++ {
		payload := invokeWatchdogCheckpoint(t, handler, fmt.Sprintf("sha-a-%d", i))
		assert.Equal(t, i, watchdogCount(t, payload),
			"the first clean checkpoint must count as 1 and consecutive clean checkpoints must accumulate")
		assertNoWatchdogWarning(t, payload)
	}

	advanced := invokeWatchdogCheckpoint(t, handler, "sha-b-1")
	_, hasCounter := advanced["consecutive_no_change_checkpoints"]
	assert.False(t, hasCounter, "a clean checkpoint at a new HEAD must reset the no-change streak")
	assertNoWatchdogWarning(t, advanced)

	firstAtNewHead := invokeWatchdogCheckpoint(t, handler, "sha-b-2")
	assert.Equal(t, 1, watchdogCount(t, firstAtNewHead))
	assertNoWatchdogWarning(t, firstAtNewHead)
}

func TestCheckpointWatchdogBackwardCompatibleCommitSHA(t *testing.T) {
	hooks := &watchdogResultHooks{results: []CheckpointResult{
		{CommitSHA: "sha-1"},
		{CommitSHA: "sha-1"},
		{CommitSHA: "sha-2"},
	}}
	handler := newWatchdogCheckpointHandler(t,
		GateControllerConfig{Hooks: hooks},
		watchdogCheckpointOptions{HasCustomTerminate: true},
	)

	first := invokeWatchdogCheckpoint(t, handler, "ckpt-1")
	assert.Equal(t, 0, watchdogCount(t, first))
	assertNoWatchdogWarning(t, first)

	unchanged := invokeWatchdogCheckpoint(t, handler, "ckpt-2")
	assert.Equal(t, 1, watchdogCount(t, unchanged))

	advanced := invokeWatchdogCheckpoint(t, handler, "ckpt-3")
	assert.Equal(t, 0, watchdogCount(t, advanced))
	_, hasCounter := advanced["consecutive_no_change_checkpoints"]
	assert.False(t, hasCounter)
	assertNoWatchdogWarning(t, advanced)
}

func TestCheckpointWatchdogLegacyHooksNeverWarn(t *testing.T) {
	handler := newWatchdogCheckpointHandler(t,
		GateControllerConfig{Hooks: NoopControlHooks{}},
		watchdogCheckpointOptions{HasCustomTerminate: true},
	)

	for i := 1; i <= 10; i++ {
		payload := invokeWatchdogCheckpoint(t, handler, fmt.Sprintf("legacy-%d", i))
		_, hasCounter := payload["consecutive_no_change_checkpoints"]
		assert.False(t, hasCounter)
		assertNoWatchdogWarning(t, payload)
	}
}

func TestCheckpointWatchdogExemptsReadOnlyRoles(t *testing.T) {
	roles := []string{"qc", "expert1", "expert2", " QC "}
	for _, role := range roles {
		t.Run(strings.TrimSpace(role), func(t *testing.T) {
			hooks := &watchdogResultHooks{results: []CheckpointResult{{NoChanges: true}}}
			handler := newWatchdogCheckpointHandler(t,
				GateControllerConfig{Hooks: hooks, SessionRole: role, ReadOnlyCheckpointRole: true},
				watchdogCheckpointOptions{HasCustomTerminate: true},
			)
			for i := 1; i <= 9; i++ {
				payload := invokeWatchdogCheckpoint(t, handler, fmt.Sprintf("readonly-%d", i))
				_, hasCounter := payload["consecutive_no_change_checkpoints"]
				assert.False(t, hasCounter)
				assertNoWatchdogWarning(t, payload)
			}
		})
	}

	t.Run("work protocol option role", func(t *testing.T) {
		hooks := &watchdogResultHooks{results: []CheckpointResult{{NoChanges: true}}}
		handler := newWatchdogCheckpointHandler(t,
			GateControllerConfig{Hooks: hooks, ReadOnlyCheckpointRole: true},
			watchdogCheckpointOptions{HasCustomTerminate: true, SessionRole: "expert2"},
		)
		for i := 1; i <= 9; i++ {
			payload := invokeWatchdogCheckpoint(t, handler, fmt.Sprintf("readonly-option-%d", i))
			_, hasCounter := payload["consecutive_no_change_checkpoints"]
			assert.False(t, hasCounter)
			assertNoWatchdogWarning(t, payload)
		}
	})

	t.Run("policy read-only role", func(t *testing.T) {
		hooks := &watchdogResultHooks{results: []CheckpointResult{{NoChanges: true}}}
		handler := newWatchdogCheckpointHandler(t,
			GateControllerConfig{Hooks: hooks, SessionRole: "reviewer", Policy: testReadOnlyPolicy("reviewer")},
			watchdogCheckpointOptions{HasCustomTerminate: true},
		)
		for i := 1; i <= 9; i++ {
			payload := invokeWatchdogCheckpoint(t, handler, fmt.Sprintf("readonly-policy-%d", i))
			_, hasCounter := payload["consecutive_no_change_checkpoints"]
			assert.False(t, hasCounter)
			assertNoWatchdogWarning(t, payload)
		}
	})
}

func TestCheckpointWatchdogHonorsConfiguredThresholds(t *testing.T) {
	hooks := &watchdogResultHooks{results: []CheckpointResult{{NoChanges: true}}}
	handler := newWatchdogCheckpointHandler(t, GateControllerConfig{
		Hooks:                           hooks,
		NoChangeCheckpointSoftThreshold: 2,
		NoChangeCheckpointHardThreshold: 3,
	}, watchdogCheckpointOptions{HasCustomTerminate: true})

	first := invokeWatchdogCheckpoint(t, handler, "custom-1")
	assertNoWatchdogWarning(t, first)

	soft := invokeWatchdogCheckpoint(t, handler, "custom-2")
	warning, guidance := watchdogGuidance(soft)
	assert.Contains(t, strings.ToLower(warning+" "+guidance), "stop re-reading")
	assert.NotContains(t, strings.ToLower(warning+" "+guidance), DefaultProtocolToolNames().RequestDecision)

	hard := invokeWatchdogCheckpoint(t, handler, "custom-3")
	warning, guidance = watchdogGuidance(hard)
	assert.Contains(t, strings.ToLower(warning+" "+guidance), DefaultProtocolToolNames().RequestDecision)
}

func watchdogCallsSinceLastMutation(t *testing.T, payload map[string]any) int {
	t.Helper()
	raw, ok := payload["calls_since_last_mutation"]
	if !ok {
		return 0
	}
	value, ok := raw.(float64)
	require.True(t, ok, "calls_since_last_mutation must be numeric")
	return int(value)
}

func TestCheckpointWatchdogPostCommitStallAfterChangedCheckpoint(t *testing.T) {
	ctx := context.Background()
	probe := &stubWorkspaceProbe{digest: "sha-1"}
	hooks := &watchdogResultHooks{results: []CheckpointResult{
		{NoChanges: false, CommitSHA: "sha-2"},
		{NoChanges: true, CommitSHA: "sha-2"},
		{NoChanges: true, CommitSHA: "sha-2"},
	}}
	gates := newTestGateController(GateControllerConfig{
		Hooks:                   hooks,
		WorkspaceProbe:          probe,
		ReadOnlyCallCap:         100,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)
	_, checkpoint := NewCheckpointTool(DefaultProtocolToolNames().Checkpoint, "", gates, nil)
	require.NotNil(t, checkpoint)

	progress := invokeWatchdogCheckpoint(t, checkpoint, "ckpt-progress")
	warning, _ := watchdogGuidance(progress)
	require.Empty(t, warning, "the checkpoint that persisted changes must not warn")

	for i := 1; i <= 45; i++ {
		pre, post := runReadToolViaGates(t, gates, fmt.Sprintf("stall-read-%d", i),
			fmt.Sprintf("sed -n %d,10p docs/stall%d.md", i, i))
		require.True(t, pre.Allow)
		if i < DefaultPostCommitStallSoftThreshold {
			require.NotContains(t, post.AdditionalContext, "post-commit stall")
		} else {
			require.Contains(t, post.AdditionalContext, "post-commit stall")
		}
	}

	soft := invokeWatchdogCheckpoint(t, checkpoint, "ckpt-soft")
	assert.Equal(t, 1, watchdogCount(t, soft))
	assert.Equal(t, 45, watchdogCallsSinceLastMutation(t, soft))
	softWarning, softGuidance := watchdogGuidance(soft)
	combinedSoft := strings.ToLower(softWarning + " " + softGuidance)
	assert.Contains(t, combinedSoft, "stall")
	assert.Contains(t, combinedSoft, "no workspace file changes")
	assert.NotContains(t, combinedSoft, DefaultProtocolToolNames().RequestDecision)

	for i := 46; i <= 60; i++ {
		pre, _ := runReadToolViaGates(t, gates, fmt.Sprintf("stall-read-%d", i),
			fmt.Sprintf("sed -n %d,10p docs/stall%d.md", i, i))
		require.True(t, pre.Allow)
	}

	hard := invokeWatchdogCheckpoint(t, checkpoint, "ckpt-hard")
	assert.Equal(t, 2, watchdogCount(t, hard))
	assert.Equal(t, 60, watchdogCallsSinceLastMutation(t, hard))
	hardWarning, hardGuidance := watchdogGuidance(hard)
	combinedHard := strings.ToLower(hardWarning + " " + hardGuidance)
	assert.Contains(t, combinedHard, "stall")
	assert.Contains(t, combinedHard, "concrete file progress")
	assert.Contains(t, combinedHard, DefaultProtocolToolNames().RequestDecision)
}

func TestGateController_ContinuousMarkdownOrArtifactEditsZeroFalsePositive(t *testing.T) {
	ctx := context.Background()
	probe := &stubWorkspaceProbe{digest: "doc-0"}
	gates := newTestGateController(GateControllerConfig{
		WorkspaceProbe:          probe,
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)

	for step := 1; step <= 80; step++ {
		reads := 5 + (step % 6)
		for read := 0; read < reads; read++ {
			command := fmt.Sprintf("sed -n %d,20p docs/artifact-%d.md", read*20+1, step)
			pre, post := runReadToolViaGates(t, gates, fmt.Sprintf("doc-%d-read-%d", step, read), command)
			require.True(t, pre.Allow, "step %d read %d must be allowed: %s", step, read, pre.DenyReason)
			assert.NotContains(t, post.AdditionalContext, "[HARNESS BUDGET]")
			assert.NotContains(t, strings.ToLower(post.AdditionalContext), "stall")
		}
		runWriteToolViaGates(t, gates, probe, fmt.Sprintf("doc-%d-write", step), fmt.Sprintf("doc-%d", step))
		assert.Equal(t, 0, gates.readBucket.CallsSinceLastMutation())
	}
}

func TestCheckpointWatchdogHandoffDrainingSkipsNoChangeIncrement(t *testing.T) {
	ctx := context.Background()
	hooks := &watchdogResultHooks{results: []CheckpointResult{{NoChanges: true}}}
	gates := newTestGateController(GateControllerConfig{
		Hooks:                   hooks,
		WorkspaceProbe:          &stubWorkspaceProbe{digest: "handoff-snap"},
		SupportsPostToolContext: true,
	})
	gates.SeedWorkspaceBaseline(ctx)
	gates.mu.Lock()
	gates.handoffDraining = true
	gates.mu.Unlock()

	_, checkpoint := NewCheckpointTool(DefaultProtocolToolNames().Checkpoint, "", gates, nil)
	require.NotNil(t, checkpoint)
	for i := 1; i <= 9; i++ {
		payload := invokeWatchdogCheckpoint(t, checkpoint, fmt.Sprintf("handoff-ckpt-%d", i))
		_, hasCounter := payload["consecutive_no_change_checkpoints"]
		assert.False(t, hasCounter, "handoff checkpoints must not increment the no-change streak")
		assertNoWatchdogWarning(t, payload)
	}
}
