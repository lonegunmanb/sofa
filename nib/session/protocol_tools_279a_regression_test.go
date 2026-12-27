package session_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/session"
)

type protocolToolRegressionCase struct {
	name       string
	customName string
	build      func(name string, gates *session.GateController) (runtime.HostToolSpec, runtime.ToolHandler)
	malformed  string
	invalid    string
	invalidMsg string
	valid      string
}

func protocolToolRegressionCases() []protocolToolRegressionCase {
	return []protocolToolRegressionCase{
		{
			name:       "checkpoint",
			customName: "record_progress",
			build: func(name string, gates *session.GateController) (runtime.HostToolSpec, runtime.ToolHandler) {
				return session.NewCheckpointTool(name, "", gates, []string{"nib/**"})
			},
			malformed:  `[]`,
			invalid:    `{"completed":[],"next_steps":[]}`,
			invalidMsg: "diary must include at least one item in completed or next_steps",
			valid:      `{"completed":["saved work"],"next_steps":["continue"]}`,
		},
		{
			name:       "pause",
			customName: "pause_task",
			build: func(name string, gates *session.GateController) (runtime.HostToolSpec, runtime.ToolHandler) {
				return session.NewPauseTool(name, "", gates, []string{"nib/**"})
			},
			malformed:  `[]`,
			invalid:    `{"completed":[],"next_steps":[]}`,
			invalidMsg: "diary must include at least one item in completed or next_steps",
			valid:      `{"completed":["saved work"],"next_steps":["continue"]}`,
		},
		{
			name:       "complete",
			customName: "finish_report",
			build: func(name string, gates *session.GateController) (runtime.HostToolSpec, runtime.ToolHandler) {
				return session.NewCompleteTool(name, "", gates, []string{"nib/**"})
			},
			malformed:  `[]`,
			invalid:    `{"summary":""}`,
			invalidMsg: "summary is required",
			valid:      `{"summary":"all requested work is complete"}`,
		},
		{
			name:       "request_decision",
			customName: "ask_operator",
			build: func(name string, gates *session.GateController) (runtime.HostToolSpec, runtime.ToolHandler) {
				return session.NewRequestDecisionTool(name, "", gates)
			},
			malformed:  `[]`,
			invalid:    `{"question":"","context":"Need operator approval to change the frozen design.","category":"architecture"}`,
			invalidMsg: "decision question is required",
			valid:      `{"question":"May we proceed?","context":"Need operator approval to change the frozen design.","category":"architecture"}`,
		},
		{
			name:       "pause_for_human",
			customName: "handoff_human",
			build: func(name string, gates *session.GateController) (runtime.HostToolSpec, runtime.ToolHandler) {
				return session.NewPauseForHumanTool(name, "", gates)
			},
			malformed:  `[]`,
			invalid:    `{"reason":""}`,
			invalidMsg: "reason is required",
			valid:      `{"reason":"operator confirmation is required"}`,
		},
		{
			name:       "post_message",
			customName: "reply_board",
			build: func(name string, gates *session.GateController) (runtime.HostToolSpec, runtime.ToolHandler) {
				return session.NewPostMessageTool(name, "", gates)
			},
			malformed:  `[]`,
			invalid:    `{"message":""}`,
			invalidMsg: "message is required",
			valid:      `{"message":"acknowledging the human operator note"}`,
		},
		{
			name:       "escalate",
			customName: "escalate_upstream",
			build: func(name string, gates *session.GateController) (runtime.HostToolSpec, runtime.ToolHandler) {
				return session.NewEscalateTool(name, "", gates, []string{"replan"})
			},
			malformed:  `[]`,
			invalid:    `{"summary":""}`,
			invalidMsg: "escalation summary is required",
			valid:      `{"summary":"blocked on an upstream dependency"}`,
		},
	}
}

func TestProtocolToolConstructorsNilControllerValidateSafely(t *testing.T) {
	for _, tc := range protocolToolRegressionCases() {
		t.Run(tc.name, func(t *testing.T) {
			spec, handler := tc.build(tc.customName, nil)
			if spec.Name != tc.customName {
				t.Fatalf("spec name = %q, want %q", spec.Name, tc.customName)
			}
			if handler == nil {
				t.Fatal("nil controller must still return a validating handler")
			}
			lowerDescription := strings.ToLower(spec.Description)
			for _, forbidden := range []string{"sofa", "gatekeeper", "qc"} {
				if strings.Contains(lowerDescription, forbidden) {
					t.Fatalf("default description must not contain %q: %q", forbidden, spec.Description)
				}
			}

			malformedOut, err := handler(t.Context(), runtime.ToolInvocation{
				ToolCallID:    "malformed-" + tc.name,
				ToolName:      tc.customName,
				ArgumentsJSON: []byte(tc.malformed),
			})
			if err != nil {
				t.Fatalf("malformed input returned error: %v", err)
			}
			if !strings.Contains(malformedOut.TextResultForLLM, "invalid "+tc.customName+" arguments") {
				t.Fatalf("malformed rejection must name %q, got %s", tc.customName, malformedOut.TextResultForLLM)
			}
			if strings.Contains(malformedOut.TextResultForLLM, `"accepted":true`) {
				t.Fatalf("malformed input must not be accepted: %s", malformedOut.TextResultForLLM)
			}

			invalidOut, err := handler(t.Context(), runtime.ToolInvocation{
				ToolCallID:    "invalid-" + tc.name,
				ToolName:      tc.customName,
				ArgumentsJSON: []byte(tc.invalid),
			})
			if err != nil {
				t.Fatalf("schema-shaped invalid input returned error: %v", err)
			}
			if !strings.Contains(invalidOut.TextResultForLLM, tc.customName) {
				t.Fatalf("semantic rejection must name %q, got %s", tc.customName, invalidOut.TextResultForLLM)
			}
			if !strings.Contains(invalidOut.TextResultForLLM, tc.invalidMsg) {
				t.Fatalf("semantic rejection must include %q, got %s", tc.invalidMsg, invalidOut.TextResultForLLM)
			}
			if strings.Contains(invalidOut.TextResultForLLM, `"accepted":true`) {
				t.Fatalf("invalid input must not be accepted: %s", invalidOut.TextResultForLLM)
			}

			validOut, err := handler(t.Context(), runtime.ToolInvocation{
				ToolCallID:    "valid-" + tc.name,
				ToolName:      tc.customName,
				ArgumentsJSON: []byte(tc.valid),
			})
			if err != nil {
				t.Fatalf("valid input with nil controller returned error: %v", err)
			}
			if validOut.ResultType != runtime.HostToolResultFailure {
				t.Fatalf("valid input with nil controller must fail cleanly, got %+v", validOut)
			}
			if !strings.Contains(validOut.TextResultForLLM, tc.customName) || !strings.Contains(validOut.TextResultForLLM, "no gate controller is configured") {
				t.Fatalf("unavailable-controller failure must name %q and explain why, got %+v", tc.customName, validOut)
			}
			if !strings.Contains(validOut.HandlerError, tc.customName) {
				t.Fatalf("handler error must name %q, got %q", tc.customName, validOut.HandlerError)
			}
			if strings.Contains(validOut.TextResultForLLM, `"accepted":true`) {
				t.Fatalf("unavailable controller must not claim success: %+v", validOut)
			}
		})
	}
}

func TestProtocolToolConstructorsIncludeConfiguredNameInSemanticRejections(t *testing.T) {
	for _, tc := range protocolToolRegressionCases() {
		t.Run(tc.name, func(t *testing.T) {
			gates := session.NewGateController(session.GateControllerConfig{
				FlushHook:      func(context.Context) error { return nil },
				PauseRequested: func() bool { return false },
			})
			_, handler := tc.build(tc.customName, gates)
			out, err := handler(t.Context(), runtime.ToolInvocation{
				ToolCallID:    "invalid-gated-" + tc.name,
				ToolName:      tc.customName,
				ArgumentsJSON: []byte(tc.invalid),
			})
			if err != nil {
				t.Fatalf("semantic rejection returned error: %v", err)
			}
			if !strings.Contains(out.TextResultForLLM, tc.customName) {
				t.Fatalf("rejection must include configured name %q, got %s", tc.customName, out.TextResultForLLM)
			}
			if !strings.Contains(out.TextResultForLLM, tc.invalidMsg) {
				t.Fatalf("rejection must include field-specific reason %q, got %s", tc.invalidMsg, out.TextResultForLLM)
			}
			if strings.Contains(out.TextResultForLLM, `"accepted":true`) {
				t.Fatalf("invalid input must not be accepted: %s", out.TextResultForLLM)
			}
			if _, done := gates.Outcome(); done {
				t.Fatal("invalid input must not complete the phase")
			}
		})
	}
}

type protocolPauseRegressionHooks struct {
	mu           sync.Mutex
	checkpoints  int
	onCheckpoint func()
}

func (h *protocolPauseRegressionHooks) DrainInterjections(context.Context) ([]session.HumanInterjection, error) {
	return nil, nil
}

func (h *protocolPauseRegressionHooks) OnCheckpointRequested(context.Context, session.DiaryInput) error {
	h.mu.Lock()
	h.checkpoints++
	onCheckpoint := h.onCheckpoint
	h.mu.Unlock()
	if onCheckpoint != nil {
		onCheckpoint()
	}
	return nil
}

func (h *protocolPauseRegressionHooks) ValidateWorkspaceForHandoff(context.Context) ([]string, error) {
	return nil, nil
}

func (h *protocolPauseRegressionHooks) checkpointCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.checkpoints
}

func TestNamedCooperativePauseRegression(t *testing.T) {
	diary := `{"completed":["saved work"],"next_steps":["continue"]}`
	for _, name := range []string{session.DefaultProtocolToolNames().Pause, "pause_task"} {
		t.Run(name, func(t *testing.T) {
			var paused atomic.Bool
			var flushes atomic.Int32
			hooks := &protocolPauseRegressionHooks{}
			gates := session.NewGateController(session.GateControllerConfig{
				Hooks:          hooks,
				FlushHook:      func(context.Context) error { flushes.Add(1); return nil },
				PauseRequested: paused.Load,
			})
			_, handler := session.NewPauseTool(name, "", gates, []string{"nib/**"})

			before, err := handler(t.Context(), runtime.ToolInvocation{
				ToolCallID:    "pause-before",
				ToolName:      name,
				ArgumentsJSON: []byte(diary),
			})
			if err != nil {
				t.Fatalf("pre-pause call returned error: %v", err)
			}
			if !strings.Contains(before.TextResultForLLM, `"accepted":false`) ||
				!strings.Contains(before.TextResultForLLM, name+": only available after the controller requested a pause") {
				t.Fatalf("pre-pause call must be rejected with the configured name, got %s", before.TextResultForLLM)
			}
			if _, done := gates.Outcome(); done {
				t.Fatal("pre-pause rejection must not complete the phase")
			}
			if hooks.checkpointCount() != 0 || len(gates.Diaries()) != 0 {
				t.Fatal("pre-pause rejection must not persist a checkpoint")
			}

			paused.Store(true)
			after, err := handler(t.Context(), runtime.ToolInvocation{
				ToolCallID:    "pause-after",
				ToolName:      name,
				ArgumentsJSON: []byte(diary),
			})
			if err != nil {
				t.Fatalf("post-pause call returned error: %v", err)
			}
			if !strings.Contains(after.TextResultForLLM, `"accepted":true`) {
				t.Fatalf("post-pause call must be accepted, got %s", after.TextResultForLLM)
			}
			if flushes.Load() == 0 {
				t.Fatal("cooperative pause handoff must execute a successful drain flush")
			}
			if hooks.checkpointCount() != 1 || len(gates.Diaries()) != 1 {
				t.Fatalf("cooperative pause must persist exactly one checkpoint, got hooks=%d diaries=%d", hooks.checkpointCount(), len(gates.Diaries()))
			}
			outcome, done := gates.Outcome()
			if !done || outcome.Status != session.OutcomePaused {
				t.Fatalf("cooperative pause must end with OutcomePaused, got done=%t outcome=%+v", done, outcome)
			}
		})
	}
}

func TestNamedCooperativePauseDoesNotBroadenGatePolicy(t *testing.T) {
	gates := session.NewGateController(session.GateControllerConfig{
		PauseRequested: func() bool { return true },
		FlushHook:      func(context.Context) error { return nil },
	})
	unrelated := gates.WrapHostTool("unrelated_task", session.HostToolBusiness, "", func(context.Context, runtime.ToolInvocation) (runtime.ToolOutput, error) {
		return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "unexpected"}, nil
	})
	out, err := unrelated(t.Context(), runtime.ToolInvocation{
		ToolCallID:    "unrelated-1",
		ToolName:      "unrelated_task",
		ArgumentsJSON: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("unrelated tool returned error: %v", err)
	}
	if out.ResultType != runtime.HostToolResultFailure || !strings.Contains(out.TextResultForLLM, "pause") {
		t.Fatalf("unrelated tool must remain denied while pause is requested, got %+v", out)
	}
	pre, err := gates.PreToolUse(t.Context(), runtime.PreToolUseInput{
		HookCallID: "unrelated-pre",
		ToolCallID: "unrelated-bash",
		ToolName:   "bash",
	})
	if err != nil {
		t.Fatalf("PreToolUse returned error: %v", err)
	}
	if pre.Allow || !strings.Contains(pre.DenyReason, "pause") {
		t.Fatalf("unrelated non-host tool must remain denied while pause is requested, got %+v", pre)
	}
}
