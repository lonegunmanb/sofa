package session

import (
	"strings"
	"testing"
)

func TestDetectPseudoToolCall(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		text  string
		want  pseudoToolCallTrigger
		found bool
	}{
		{
			name:  "tool_use tag",
			text:  `I will submit now: <tool_use>{"name":"sofa_complete_work"}</tool_use>`,
			want:  pseudoToolCallUse,
			found: true,
		},
		{
			name:  "tool_call tag",
			text:  "calling <tool_call>sofa_qc_submit_verdict</tool_call>",
			want:  pseudoToolCallCall,
			found: true,
		},
		{
			name:  "function tag",
			text:  `<function=test_submit_opinion>{"summary":"ok"}</function>`,
			want:  pseudoToolCallFunction,
			found: true,
		},
		{
			name:  "ToolSearch mention",
			text:  "Let me use ToolSearch to load sofa_qc_submit_verdict first.",
			want:  pseudoToolCallToolSearch,
			found: true,
		},
		{
			name:  "ToolSearch mention is case insensitive",
			text:  "toolsearch select:sofa_complete_work",
			want:  pseudoToolCallToolSearch,
			found: true,
		},
		{
			name: "plain prose",
			text: "Audit complete; no defects found.",
			want: pseudoToolCallNone,
		},
		{
			name: "empty",
			text: "",
			want: pseudoToolCallNone,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := detectPseudoToolCall(tc.text); got != tc.want {
				t.Fatalf("detectPseudoToolCall(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

func TestPseudoToolCallNudgePrompt(t *testing.T) {
	t.Parallel()

	names := DefaultProtocolToolNames()
	prompt := pseudoToolCallNudgePrompt(pseudoToolCallUse, "sofa_qc_submit_verdict", names)
	for _, want := range []string{
		"<tool_use>",
		"<tool_call>",
		"<function=",
		"ToolSearch",
		"native tool-calling API",
		"`sofa_qc_submit_verdict`",
		"`" + names.Checkpoint + "`",
		"`" + names.PauseForHuman + "`",
		"`" + names.RequestDecision + "`",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("nudge prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "Continue your QC audit") {
		t.Fatalf("pseudo nudge must replace the generic protocol reminder:\n%s", prompt)
	}
}

func TestPseudoToolCallNudgePromptDefaultsTerminalTool(t *testing.T) {
	t.Parallel()

	names := DefaultProtocolToolNames()
	prompt := pseudoToolCallNudgePrompt(pseudoToolCallFunction, "   ", names)
	wantTerminal := "`" + names.Complete + "`"
	if !strings.Contains(prompt, wantTerminal) {
		t.Fatalf("nudge prompt should default to %s:\n%s", wantTerminal, prompt)
	}
}
