package runner

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/redact"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type toolSummarySecretAccess struct {
	redactor *redact.Redactor
}

func (s toolSummarySecretAccess) ValuesForScope(string) map[string]string { return nil }

func (s toolSummarySecretAccess) Scrub(value string) string {
	return s.redactor.Scrub(value)
}

func (s toolSummarySecretAccess) ScrubStreamChunk(raw []byte) (string, []byte) {
	return s.redactor.ScrubStreamChunk(raw, 8192)
}

var _ nibworker.SecretAccess = toolSummarySecretAccess{}

func TestHarnessEventPayloadForToolExecutionStartFallbackSummary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		event    harnessruntime.Event
		wantText string
	}{
		{
			name: "shell command",
			event: harnessruntime.Event{
				Kind:          harnessruntime.EventToolExecutionStart,
				ToolCallID:    "tc-shell",
				ToolName:      "bash",
				ArgumentsJSON: []byte(`{"command":"go test ./..."}`),
			},
			wantText: "$ go test ./...",
		},
		{
			name: "shell cwd",
			event: harnessruntime.Event{
				Kind:          harnessruntime.EventToolExecutionStart,
				ToolCallID:    "tc-cwd",
				ToolName:      "shell",
				ArgumentsJSON: []byte(`{"cmd":"ls -la","cwd":"/workspace"}`),
			},
			wantText: "$ ls -la (cwd: /workspace)",
		},
		{
			name: "shell wrapper argv",
			event: harnessruntime.Event{
				Kind:          harnessruntime.EventToolExecutionStart,
				ToolCallID:    "tc-argv",
				ToolName:      "local_shell",
				ArgumentsJSON: []byte(`{"command":["/bin/bash","-lc","make test"]}`),
			},
			wantText: "$ make test",
		},
		{
			name: "generic object sorted",
			event: harnessruntime.Event{
				Kind:          harnessruntime.EventToolExecutionStart,
				ToolCallID:    "tc-edit",
				ToolName:      "edit",
				ArgumentsJSON: []byte(`{"path":"src/a.go","line":7}`),
			},
			wantText: `line=7, path="src/a.go"`,
		},
		{
			name: "non-object json",
			event: harnessruntime.Event{
				Kind:          harnessruntime.EventToolExecutionStart,
				ToolCallID:    "tc-array",
				ToolName:      "custom",
				ArgumentsJSON: []byte(`["a",1]`),
			},
			wantText: `["a",1]`,
		},
		{
			name: "malformed json falls back to bounded raw text",
			event: harnessruntime.Event{
				Kind:          harnessruntime.EventToolExecutionStart,
				ToolCallID:    "tc-bad",
				ToolName:      "edit",
				ArgumentsJSON: []byte(`{not-json`),
			},
			wantText: `{not-json`,
		},
		{
			name: "existing text preserved",
			event: harnessruntime.Event{
				Kind:          harnessruntime.EventToolExecutionStart,
				ToolCallID:    "tc-existing",
				ToolName:      "bash",
				Text:          "plugin supplied summary",
				ArgumentsJSON: []byte(`{"command":"ignored"}`),
			},
			wantText: "plugin supplied summary",
		},
		{
			name: "non-start event not synthesized",
			event: harnessruntime.Event{
				Kind:          harnessruntime.EventToolExecutionComplete,
				ToolCallID:    "tc-complete",
				ToolName:      "bash",
				ArgumentsJSON: []byte(`{"command":"ignored"}`),
			},
			wantText: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			payload := harnessEventPayloadFor(tc.event, nil)
			assert.Equal(t, tc.wantText, payload.Text)
			assert.Equal(t, tc.event.ToolCallID, payload.ToolCallID)
			assert.Equal(t, tc.event.ToolName, payload.ToolName)
		})
	}
}

func TestHarnessEventPayloadForToolStartRedactsAndBoundsSummary(t *testing.T) {
	t.Parallel()

	t.Run("secret is scrubbed before formatting and truncation", func(t *testing.T) {
		t.Parallel()
		const secret = "SECRET_TOKEN_0123456789ABCDEF"
		raw, err := json.Marshal(map[string]any{
			"path": strings.Repeat("x", 2040) + secret,
		})
		require.NoError(t, err)
		access := toolSummarySecretAccess{redactor: redact.New([]string{secret})}

		payload := harnessEventPayloadFor(harnessruntime.Event{
			Kind:          harnessruntime.EventToolExecutionStart,
			ToolCallID:    "tc-secret",
			ToolName:      "edit",
			ArgumentsJSON: raw,
		}, access)

		require.NotEmpty(t, payload.Text)
		assert.NotContains(t, payload.Text, secret[:12])
		assert.NotContains(t, string(payload.Arguments), secret)
		assert.Contains(t, string(payload.Arguments), redact.Placeholder)
		assert.LessOrEqual(t, len(payload.Text), 2048)
		assert.True(t, strings.HasSuffix(payload.Text, "..."))
		assert.True(t, utf8.ValidString(payload.Text))
	})

	t.Run("multibyte truncation keeps valid utf8", func(t *testing.T) {
		t.Parallel()
		raw, err := json.Marshal(map[string]any{"command": strings.Repeat("界", 1500)})
		require.NoError(t, err)

		payload := harnessEventPayloadFor(harnessruntime.Event{
			Kind:          harnessruntime.EventToolExecutionStart,
			ToolCallID:    "tc-utf8",
			ToolName:      "bash",
			ArgumentsJSON: raw,
		}, nil)

		require.NotEmpty(t, payload.Text)
		assert.LessOrEqual(t, len(payload.Text), 2048)
		assert.True(t, strings.HasSuffix(payload.Text, "..."))
		assert.True(t, utf8.ValidString(payload.Text))
		assert.NotContains(t, payload.Text, "\uFFFD")
	})
}
