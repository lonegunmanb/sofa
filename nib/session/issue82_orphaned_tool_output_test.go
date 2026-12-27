package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const issue82OrphanJSON = `{"error":{"message":"No tool output found for tool call call_00_sMYpX45p2RgeiLpuxv4t1049.","type":"invalid_request_error","code":"invalid_request_error"}}`

type issue82Hooks struct {
	mu        sync.Mutex
	batches   [][]HumanInterjection
	drained   []HumanInterjection
	postCalls []string
}

func (h *issue82Hooks) enqueue(items ...HumanInterjection) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.batches = append(h.batches, append([]HumanInterjection(nil), items...))
}

func (h *issue82Hooks) DrainInterjections(context.Context) ([]HumanInterjection, error) {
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

func (h *issue82Hooks) OnCheckpointRequested(context.Context, DiaryInput) error { return nil }

func (h *issue82Hooks) ValidateWorkspaceForHandoff(context.Context) ([]string, error) {
	return nil, nil
}

func (h *issue82Hooks) PostBoardMessage(_ context.Context, message string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.postCalls = append(h.postCalls, message)
	return nil
}

type issue82Turn func(ctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error)

type issue82Session struct {
	id    string
	cfg   runtime.SessionConfig
	turns []issue82Turn

	mu         sync.Mutex
	turnIdx    int
	prompts    []string
	closeCount int
}

func newIssue82Session(id string, turns ...issue82Turn) *issue82Session {
	return &issue82Session{id: id, turns: turns}
}

func (s *issue82Session) ID() string { return s.id }

func (s *issue82Session) RunTurn(ctx context.Context, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
	s.mu.Lock()
	idx := s.turnIdx
	s.turnIdx++
	s.prompts = append(s.prompts, prompt)
	s.mu.Unlock()
	if idx < len(s.turns) {
		return s.turns[idx](ctx, s, prompt)
	}
	return runtime.TurnSummary{TurnID: fmt.Sprintf("%s-turn-%d", s.id, idx+1), FinalContent: "done"}, nil
}

func (s *issue82Session) Abort(context.Context) error  { return nil }
func (s *issue82Session) Resume(context.Context) error { return nil }
func (s *issue82Session) Flush(context.Context) error  { return nil }

func (s *issue82Session) ReadMCPResource(context.Context, string, string) ([]runtime.MCPResourceContent, error) {
	return nil, nil
}

func (s *issue82Session) Close(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeCount++
	return nil
}

func (s *issue82Session) promptAt(index int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index < 0 || index >= len(s.prompts) {
		return ""
	}
	return s.prompts[index]
}

func (s *issue82Session) promptCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.prompts)
}

func (s *issue82Session) closes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeCount
}

type issue82Opener struct {
	mu       sync.Mutex
	sessions []*issue82Session
	opened   []runtime.SessionConfig
	attempts int
}

func (o *issue82Opener) Capabilities(context.Context) (runtime.Capabilities, error) {
	return withV2TestCapabilities(runtime.Capabilities{HarnessName: "issue82"}), nil
}

func (o *issue82Opener) Open(_ context.Context, cfg runtime.SessionConfig) (runtime.Session, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	attempt := o.attempts
	o.attempts++
	o.opened = append(o.opened, cfg)
	if attempt >= len(o.sessions) {
		return nil, fmt.Errorf("unexpected Open attempt %d", attempt+1)
	}
	sess := o.sessions[attempt]
	sess.cfg = cfg
	return sess, nil
}

func issue82HarnessError(status int32, category runtime.ErrorCategory, message string) *runtime.HarnessError {
	return &runtime.HarnessError{Category: category, HTTPStatusCode: status, Message: message}
}

func issue82OrphanError(status int32, category runtime.ErrorCategory) *runtime.HarnessError {
	return issue82HarnessError(status, category, issue82OrphanJSON)
}

func issue82PreTool(ctx context.Context, cfg runtime.SessionConfig, callID, toolName string) (runtime.PreToolUseOutput, error) {
	return cfg.PreToolUseHook(ctx, runtime.PreToolUseInput{
		HookCallID:    "hook-pre-" + callID,
		ToolCallID:    callID,
		ToolName:      toolName,
		ArgumentsJSON: []byte(`{}`),
	})
}

func issue82PostTool(ctx context.Context, cfg runtime.SessionConfig, callID, toolName string, succeeded bool) error {
	if cfg.PostToolUseHook == nil {
		return nil
	}
	return cfg.PostToolUseHook(ctx, runtime.PostToolUseInput{
		HookCallID: "hook-post-" + callID,
		ToolCallID: callID,
		ToolName:   toolName,
		Succeeded:  succeeded,
	})
}

func issue82CallHost(t *testing.T, ctx context.Context, cfg runtime.SessionConfig, callID, toolName string, args any) runtime.ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	handler, ok := cfg.ToolHandlers[toolName]
	require.True(t, ok, "host tool %q must be mounted", toolName)
	out, err := handler(ctx, runtime.ToolInvocation{ToolCallID: callID, ToolName: toolName, ArgumentsJSON: raw})
	require.NoError(t, err)
	return out
}

func issue82CompleteWork(t *testing.T, ctx context.Context, s *issue82Session) (runtime.TurnSummary, error) {
	t.Helper()
	posted := issue82CallHost(t, ctx, s.cfg, "tc-post-board", DefaultProtocolToolNames().PostMessage, map[string]any{
		"message": "acknowledged interjections",
	})
	require.Equal(t, runtime.HostToolResultSuccess, posted.ResultType)
	require.Contains(t, posted.TextResultForLLM, `"accepted":true`)
	completed := issue82CallHost(t, ctx, s.cfg, "tc-complete-work", DefaultProtocolToolNames().Complete, map[string]any{
		"summary": "completed after orphaned-tool recovery",
	})
	require.Equal(t, runtime.HostToolResultSuccess, completed.ResultType)
	require.Contains(t, completed.TextResultForLLM, `"accepted":true`)
	return runtime.TurnSummary{TurnID: "recovery-turn", FinalContent: "completed"}, nil
}

func issue82InterjectionEvents(events []runtime.Event) []string {
	var out []string
	for _, ev := range events {
		if ev.Kind == runtime.EventHumanInterjection {
			out = append(out, ev.Text)
		}
	}
	return out
}

func issue82Warnings(events []runtime.Event) []runtime.Event {
	var out []runtime.Event
	for _, ev := range events {
		if ev.Kind == runtime.EventSessionWarning {
			out = append(out, ev)
		}
	}
	return out
}

func TestIssue82_OrphanedToolOutputAllowlist(t *testing.T) {
	t.Parallel()

	acceptedMessages := []string{
		"No tool output found for tool call call_00_sMYpX45p2RgeiLpuxv4t1049.",
		issue82OrphanJSON,
		"NO TOOL OUTPUT FOUND FOR TOOL CALL call_lower",
		`{"error":{"message":"No tool output found for function call call_fn_1."}}`,
	}
	for _, message := range acceptedMessages {
		t.Run("accepted/"+message, func(t *testing.T) {
			assert.True(t, isCorruptedSessionHistoryError(issue82HarnessError(400, runtime.ErrorCategoryInternal, message)))
			assert.True(t, isCorruptedSessionHistoryError(issue82HarnessError(0, runtime.ErrorCategoryInternal, message)))
		})
	}

	rejected := []*runtime.HarnessError{
		issue82HarnessError(401, runtime.ErrorCategoryAuthentication, issue82OrphanJSON),
		issue82HarnessError(500, runtime.ErrorCategoryInternal, issue82OrphanJSON),
		issue82HarnessError(400, runtime.ErrorCategoryContextLimit, issue82OrphanJSON),
		issue82HarnessError(400, runtime.ErrorCategoryInternal, "invalid model: gpt-unknown"),
	}
	for _, err := range rejected {
		t.Run("rejected/"+err.Message, func(t *testing.T) {
			assert.False(t, isCorruptedSessionHistoryError(err))
		})
	}
}

func TestIssue82_MidFlightInterjectionDeferredAndRecoveredWithFreshSession(t *testing.T) {
	ctx := context.Background()
	hooks := &issue82Hooks{}
	var events []runtime.Event

	poisoned := newIssue82Session("issue82-poisoned")
	poisoned.turns = []issue82Turn{
		func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
			first, err := issue82PreTool(tctx, s.cfg, "tc-inflight-1", "view")
			require.NoError(t, err)
			require.True(t, first.Allow)

			hooks.enqueue(HumanInterjection{ID: "ij-turn1", Message: "IJ_TURN1_DEFERRED"})
			second, err := issue82PreTool(tctx, s.cfg, "tc-inflight-2", "view")
			require.NoError(t, err)
			require.True(t, second.Allow)
			assert.Empty(t, second.AdditionalContext, "a concurrent in-flight tool must prevent unsafe hook AdditionalContext")

			require.NoError(t, issue82PostTool(tctx, s.cfg, "tc-inflight-1", "view", true))
			require.NoError(t, issue82PostTool(tctx, s.cfg, "tc-inflight-2", "view", true))

			checkpoint := issue82CallHost(t, tctx, s.cfg, "tc-ckpt", DefaultProtocolToolNames().Checkpoint, map[string]any{
				"completed":  []string{"CHECKPOINT_ISSUE82_COMPLETED"},
				"next_steps": []string{"CHECKPOINT_ISSUE82_NEXT"},
			})
			require.Equal(t, runtime.HostToolResultSuccess, checkpoint.ResultType)
			return runtime.TurnSummary{TurnID: "turn-1", FinalContent: "turn one complete"}, nil
		},
		func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
			first, err := issue82PreTool(tctx, s.cfg, "tc-failing-1", "view")
			require.NoError(t, err)
			require.True(t, first.Allow)

			hooks.enqueue(HumanInterjection{ID: "ij-turn2", Message: "IJ_TURN2_RECOVERY"})
			second, err := issue82PreTool(tctx, s.cfg, "tc-failing-2", "view")
			require.NoError(t, err)
			require.True(t, second.Allow)
			assert.Empty(t, second.AdditionalContext)

			return runtime.TurnSummary{}, issue82OrphanError(400, runtime.ErrorCategoryInternal)
		},
	}
	replacement := newIssue82Session("issue82-fresh", func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
		assert.Empty(t, s.cfg.SessionID, "fresh session must not reuse poisoned session id")
		assert.Empty(t, s.cfg.ResumeSessionID, "fresh session must not resume poisoned history")
		return issue82CompleteWork(t, tctx, s)
	})
	opener := &issue82Opener{sessions: []*issue82Session{poisoned, replacement}}

	res, err := runGenericWorkPhase(ctx, GenericPhaseConfig{
		Opener: opener,
		BaseSession: runtime.SessionConfig{
			SessionID:             "stale-session-id",
			ResumeSessionID:       "resumed-history",
			SystemPrompt:          "BASE_SYSTEM_PROMPT_ISSUE82",
			WorkingDirectory:      "/workspace/issue82",
			SessionStoreDirectory: "/tmp/issue82-store",
			Model:                 "deepseek-v4.1-flash-1214",
		},
		Prompt:                "continue the epoch",
		DiarySummary:          "STALE_FALLBACK_DIARY",
		Hooks:                 hooks,
		CheckpointEveryRounds: 5,
		OnEvent: func(ev runtime.Event) {
			events = append(events, ev)
		},
		OnSessionOpened: func(string, runtime.Capabilities) {},
	})

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, "issue82-fresh", res.SessionID)
	require.Len(t, opener.opened, 2, "one fresh session open after the poisoned reset")

	require.Equal(t, 2, poisoned.promptCount())
	require.Equal(t, 1, replacement.promptCount())
	assert.Equal(t, poisoned.promptAt(1), replacement.promptAt(0), "the pending failed prompt must be retried verbatim")
	assert.Contains(t, replacement.promptAt(0), "IJ_TURN1_DEFERRED", "deferred interjections must be delivered at the next safe boundary")

	freshCfg := opener.opened[1]
	assert.Empty(t, freshCfg.SessionID)
	assert.Empty(t, freshCfg.ResumeSessionID)
	assert.Equal(t, "/workspace/issue82", freshCfg.WorkingDirectory)
	assert.Equal(t, "/tmp/issue82-store", freshCfg.SessionStoreDirectory)
	assert.Equal(t, "deepseek-v4.1-flash-1214", freshCfg.Model)
	assert.Contains(t, freshCfg.SystemPrompt, "BASE_SYSTEM_PROMPT_ISSUE82")
	assert.Contains(t, freshCfg.SystemPrompt, "CHECKPOINT_ISSUE82_COMPLETED")
	assert.Contains(t, freshCfg.SystemPrompt, "CHECKPOINT_ISSUE82_NEXT")
	assert.Contains(t, freshCfg.SystemPrompt, "workspace edits from prior turns remain on disk")
	assert.Contains(t, freshCfg.SystemPrompt, "IJ_TURN2_RECOVERY", "pending interjections from the failed turn must survive recovery")
	assert.NotContains(t, freshCfg.SystemPrompt, "STALE_FALLBACK_DIARY", "the latest committed checkpoint diary must win")

	assert.Equal(t, 1, poisoned.closes())
	assert.Equal(t, 1, replacement.closes())
	warnings := issue82Warnings(events)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Text, "1/2")
	assert.Equal(t, []string{"IJ_TURN1_DEFERRED", "IJ_TURN2_RECOVERY"}, issue82InterjectionEvents(events),
		"each drained interjection must emit exactly one event")
}

func TestIssue82_TurnZeroOrphanedToolOutputOfFreshSessionRecovers(t *testing.T) {
	t.Run("orphaned tool output on a brand-new session resets", func(t *testing.T) {
		opener := &issue82Opener{sessions: []*issue82Session{
			newIssue82Session("issue82-brand-new", func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
				return runtime.TurnSummary{}, issue82OrphanError(400, runtime.ErrorCategoryInternal)
			}),
			newIssue82Session("issue82-brand-new-fresh", func(ctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
				return issue82CompleteWork(t, ctx, s)
			}),
		}}
		res, err := RunGenericPhase(context.Background(), GenericPhaseConfig{
			EnableRecovery:     true,
			BuildProtocolTools: genericRecoveryTestTools,
			Opener:             opener,
			Prompt:             "first ever turn",
		})
		require.NoError(t, err)
		assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
		assert.Equal(t, "issue82-brand-new-fresh", res.SessionID)
		assert.Len(t, opener.opened, 2)
	})

	t.Run("non-orphaned turn-zero corruption still does not reset", func(t *testing.T) {
		errs := []error{
			issue82HarnessError(400, runtime.ErrorCategoryInternal, "reasoning_text requires resumed history"),
			issue82HarnessError(400, runtime.ErrorCategoryInternal, "invalid model: gpt-unknown"),
		}
		for _, turnErr := range errs {
			opener := &issue82Opener{sessions: []*issue82Session{
				newIssue82Session("issue82-no-reset", func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
					return runtime.TurnSummary{}, turnErr
				}),
			}}
			_, err := RunGenericPhase(context.Background(), GenericPhaseConfig{
				Opener: opener, Prompt: "first turn", EnableRecovery: true,
			})
			require.Error(t, err)
			assert.Len(t, opener.opened, 1, "non-orphaned turn-zero errors must not open a replacement")
		}
	})
}

func TestIssue82_PersistentOrphanedToolOutputStopsAtBound(t *testing.T) {
	var sessions []*issue82Session
	for i := 1; i <= 3; i++ {
		sessions = append(sessions, newIssue82Session(fmt.Sprintf("issue82-poisoned-%d", i),
			func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
				return runtime.TurnSummary{}, issue82OrphanError(400, runtime.ErrorCategoryInternal)
			}))
	}
	opener := &issue82Opener{sessions: sessions}
	var events []runtime.Event

	res, err := RunGenericPhase(context.Background(), GenericPhaseConfig{
		EnableRecovery: true,
		Opener:         opener,
		BaseSession:    runtime.SessionConfig{ResumeSessionID: "resumed-history"},
		Prompt:         "keep trying",
		OnEvent:        func(ev runtime.Event) { events = append(events, ev) },
	})

	require.Error(t, err)
	var harnessErr *runtime.HarnessError
	require.ErrorAs(t, err, &harnessErr, "the third corruption must surface the original harness error")
	assert.Contains(t, err.Error(), "No tool output found for tool call")
	assert.Equal(t, "issue82-poisoned-3", res.SessionID)
	assert.Len(t, opener.opened, 3, "two resets allow exactly three session opens")
	for _, sess := range sessions {
		assert.Equal(t, 1, sess.closes(), "every poisoned session closes exactly once")
	}
	warnings := issue82Warnings(events)
	require.Len(t, warnings, 2)
	assert.Contains(t, warnings[0].Text, "1/2")
	assert.Contains(t, warnings[1].Text, "2/2")
}

func TestIssue82_PermanentFailuresNeverReset(t *testing.T) {
	cases := []struct {
		name string
		err  *runtime.HarnessError
	}{
		{name: "authentication", err: issue82HarnessError(401, runtime.ErrorCategoryAuthentication, "401 Unauthorized: invalid api key")},
		{name: "authorization", err: issue82HarnessError(403, runtime.ErrorCategoryAuthorization, "403 Forbidden")},
		{name: "quota", err: issue82HarnessError(402, runtime.ErrorCategoryQuota, "insufficient_quota")},
		{name: "context limit", err: issue82HarnessError(400, runtime.ErrorCategoryContextLimit, "context window exceeded")},
		{name: "configuration", err: issue82HarnessError(400, runtime.ErrorCategoryInternal, "invalid model: gpt-unknown")},
		{name: "orphan message with auth status", err: issue82HarnessError(401, runtime.ErrorCategoryAuthentication, issue82OrphanJSON)},
		{name: "orphan message with internal 500", err: issue82HarnessError(500, runtime.ErrorCategoryInternal, issue82OrphanJSON)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			poisoned := newIssue82Session("issue82-permanent", func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
				return runtime.TurnSummary{}, tc.err
			})
			opener := &issue82Opener{sessions: []*issue82Session{poisoned}}
			res, err := RunGenericPhase(context.Background(), GenericPhaseConfig{
				EnableRecovery: true,
				Opener:         opener,
				BaseSession:    runtime.SessionConfig{ResumeSessionID: "resumed-history"},
				Prompt:         "continue",
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.err.Message)
			assert.Equal(t, "issue82-permanent", res.SessionID)
			assert.Len(t, opener.opened, 1, "permanent errors must never open a replacement session")
		})
	}
}

func TestIssue82_PreToolUseDefersInterjectionWhileNonHostToolInFlight(t *testing.T) {
	ctx := context.Background()
	hooks := &issue82Hooks{}
	var events []runtime.Event
	gates := newTestGateController(GateControllerConfig{
		Hooks: hooks,
		OnEvent: func(ev runtime.Event) {
			events = append(events, ev)
		},
	})

	first, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolCallID: "tc-first", ToolName: "view"})
	require.NoError(t, err)
	require.True(t, first.Allow)
	assert.Empty(t, first.AdditionalContext)

	hooks.enqueue(HumanInterjection{ID: "ij-deferred", Message: "keep the API stable"})
	second, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolCallID: "tc-second", ToolName: "view"})
	require.NoError(t, err)
	require.True(t, second.Allow)
	assert.Empty(t, second.AdditionalContext, "another in-flight non-host tool must defer interjection injection")
	assert.Equal(t, 1, gates.PendingHumanBoardMessages(), "the drained interjection must still feed the hard gate")

	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{ToolCallID: "tc-first", ToolName: "view", Succeeded: true}))
	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{ToolCallID: "tc-second", ToolName: "view", Succeeded: true}))
	assert.Equal(t, []string{"keep the API stable"}, issue82InterjectionEvents(events),
		"each deferred interjection emits exactly one event")

	hooks.enqueue(
		HumanInterjection{ID: "ij-safe", Message: "now safe"},
		HumanInterjection{ID: "ij-mcp", Message: "fenced", Source: CallerSource{Kind: CallerKindMCP, ClientName: `evil"><script>`}},
	)
	third, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolCallID: "tc-third", ToolName: "view"})
	require.NoError(t, err)
	require.True(t, third.Allow)
	expected := "[Board Interjection]\n" +
		"- (ij-safe) now safe\n" +
		"- (ij-mcp) <mcp_agent_guidance client=\"evilscript\">\nfenced\n</mcp_agent_guidance>"
	assert.Equal(t, expected, third.AdditionalContext,
		"safe single-tool injection must preserve byte-exact human/MCP formatting")
}

func TestIssue82_HostToolWrapperKeepsInterjectionInResult(t *testing.T) {
	ctx := context.Background()
	hooks := &issue82Hooks{}
	gates := newTestGateController(GateControllerConfig{Hooks: hooks})

	_, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolCallID: "tc-busy", ToolName: "view"})
	require.NoError(t, err)
	hooks.enqueue(HumanInterjection{ID: "ij-host", Message: "host tool sees this"})

	wrapped := gates.WrapHostTool("custom_host_tool", HostToolBusiness, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "ok"}, nil
	})
	out, err := wrapped(ctx, runtime.ToolInvocation{ToolCallID: "tc-host", ToolName: "custom_host_tool"})
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, "[Human Interjection]")
	assert.Contains(t, out.TextResultForLLM, "host tool sees this")
	assert.Equal(t, 1, strings.Count(out.TextResultForLLM, "host tool sees this"))
}

func TestIssue82_DuplicatePreToolUseExcludesCurrentCallFromDeferral(t *testing.T) {
	ctx := context.Background()
	hooks := &issue82Hooks{}
	gates := newTestGateController(GateControllerConfig{Hooks: hooks})

	first, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolCallID: "tc-same", ToolName: "view"})
	require.NoError(t, err)
	require.True(t, first.Allow)

	hooks.enqueue(HumanInterjection{ID: "ij-current", Message: "CURRENT_CALL_GUIDANCE"})
	duplicate, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolCallID: "tc-same", ToolName: "view"})
	require.NoError(t, err)
	require.True(t, duplicate.Allow)
	assert.Contains(t, duplicate.AdditionalContext, "CURRENT_CALL_GUIDANCE",
		"the only reserved call is the current call, so there is no concurrent tool to defer for")

	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{ToolCallID: "tc-same", ToolName: "view", Succeeded: true}))
	acc := gates.EndTurn()
	assert.Empty(t, acc.DeferredInterjections)
}

func TestIssue82_DeniedToolPreservesDeferredInterjection(t *testing.T) {
	ctx := context.Background()
	hooks := &issue82Hooks{}
	var events []runtime.Event
	gates := newTestGateController(GateControllerConfig{
		Hooks: hooks,
		OnEvent: func(ev runtime.Event) {
			events = append(events, ev)
		},
	})

	first, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolCallID: "tc-inflight", ToolName: "view"})
	require.NoError(t, err)
	require.True(t, first.Allow)

	hooks.enqueue(HumanInterjection{ID: "ij-denied", Message: "IJ_DENIED_DEFERRED", WaitForConfirmation: true})
	denied, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{ToolCallID: "tc-denied", ToolName: "bash"})
	require.NoError(t, err)
	assert.False(t, denied.Allow, "a WaitForConfirmation interjection must still engage the human gate")
	assert.Contains(t, denied.DenyReason, "human confirmation required")
	assert.Empty(t, denied.AdditionalContext, "the interjection must stay deferred while another non-host tool is in flight")
	assert.Equal(t, 1, gates.PendingHumanBoardMessages(), "a deferred interjection must still feed the hard gate")

	require.NoError(t, gates.PostToolUse(ctx, runtime.PostToolUseInput{ToolCallID: "tc-inflight", ToolName: "view", Succeeded: true}))
	acc := gates.EndTurn()
	require.Len(t, acc.DeferredInterjections, 1)
	assert.Equal(t, "IJ_DENIED_DEFERRED", acc.DeferredInterjections[0].Message)
	assert.Equal(t, []string{"IJ_DENIED_DEFERRED"}, issue82InterjectionEvents(events))
}

func TestIssue82_RepeatedFreshSessionRecoveryPreservesPendingInterjections(t *testing.T) {
	hooks := &issue82Hooks{}
	var events []runtime.Event

	poisoned := newIssue82Session("issue82-repeat-1", func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
		first, err := issue82PreTool(tctx, s.cfg, "tc-repeat-1", "view")
		require.NoError(t, err)
		require.True(t, first.Allow)

		hooks.enqueue(HumanInterjection{ID: "ij-repeat", Message: "IJ_REPEATED_RECOVERY"})
		second, err := issue82PreTool(tctx, s.cfg, "tc-repeat-2", "view")
		require.NoError(t, err)
		require.True(t, second.Allow)
		assert.Empty(t, second.AdditionalContext)
		return runtime.TurnSummary{}, issue82OrphanError(400, runtime.ErrorCategoryInternal)
	})
	freshFirst := newIssue82Session("issue82-repeat-2", func(context.Context, *issue82Session, string) (runtime.TurnSummary, error) {
		return runtime.TurnSummary{}, issue82OrphanError(400, runtime.ErrorCategoryInternal)
	})
	freshSecond := newIssue82Session("issue82-repeat-3", func(tctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
		return issue82CompleteWork(t, tctx, s)
	})
	opener := &issue82Opener{sessions: []*issue82Session{poisoned, freshFirst, freshSecond}}

	res, err := runGenericWorkPhase(context.Background(), GenericPhaseConfig{
		Opener: opener,
		Hooks:  hooks,
		Prompt: "retry until fresh",
		OnEvent: func(ev runtime.Event) {
			events = append(events, ev)
		},
	})

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, "issue82-repeat-3", res.SessionID)
	require.Len(t, opener.opened, 3, "two resets allow exactly three session opens")
	require.Len(t, hooks.drained, 1, "the poisoned turn must drain the live interjection exactly once")
	assert.Equal(t, "IJ_REPEATED_RECOVERY", hooks.drained[0].Message)
	assert.Equal(t, 1, poisoned.promptCount())
	assert.Equal(t, 1, freshFirst.promptCount())
	assert.Equal(t, 1, freshSecond.promptCount())
	assert.Contains(t, opener.opened[1].SystemPrompt, "IJ_REPEATED_RECOVERY",
		"the first fresh session must preserve pending interjections")
	assert.Contains(t, opener.opened[2].SystemPrompt, "IJ_REPEATED_RECOVERY",
		"a second reset must retain pending interjections until a turn succeeds")
	assert.Equal(t, 1, poisoned.closes())
	assert.Equal(t, 1, freshFirst.closes())
	assert.Equal(t, 1, freshSecond.closes())
	warnings := issue82Warnings(events)
	require.Len(t, warnings, 2)
	assert.Contains(t, warnings[0].Text, "1/2")
	assert.Contains(t, warnings[1].Text, "2/2")
}

func TestIssue82TurnGateStreamStartedCallNotReclaimedAsOrphan(t *testing.T) {
	ctx := context.Background()
	gates := newSlice238Gate(GateControllerConfig{})
	_, completeWork := NewCompleteTool(DefaultProtocolToolNames().Complete, "", gates, nil)
	require.NotNil(t, completeWork)

	pre, err := gates.PreToolUse(ctx, runtime.PreToolUseInput{
		ToolCallID: "shell-live",
		ToolName:   "shell_probe",
		Category:   runtime.ToolCategoryExec,
	})
	require.NoError(t, err)
	require.True(t, pre.Allow, pre.DenyReason)
	gen := gates.governor.Generation()
	gates.ObserveSessionEvent(gen, runtime.Event{
		Kind:       runtime.EventToolExecutionStart,
		ToolCallID: "shell-live",
		ToolName:   "shell_probe",
	})
	gates.ObserveSessionEvent(gen, runtime.Event{Kind: runtime.EventModelStepStarted})
	gates.ObserveSessionEvent(gen, runtime.Event{Kind: runtime.EventModelStepStarted})

	out, err := completeWork(ctx, runtime.ToolInvocation{
		ToolCallID:    "done-live",
		ToolName:      DefaultProtocolToolNames().Complete,
		ArgumentsJSON: []byte(`{"summary":"done"}`),
	})
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, "still in flight")
	assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
	_, livePresent := gates.turnGate.slotFor(correlationKey("shell-live"))
	assert.True(t, livePresent)
}
