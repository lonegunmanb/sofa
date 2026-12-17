package server

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	sdk "github.com/github/copilot-sdk/go"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFillToolExecutionStartPopulatesReadableArgumentSummary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		toolName string
		args     map[string]any
		wantText string
	}{
		{
			name:     "shell command",
			toolName: "bash",
			args:     map[string]any{"command": "go test ./..."},
			wantText: "$ go test ./...",
		},
		{
			name:     "shell command with cwd",
			toolName: "shell",
			args:     map[string]any{"cmd": "go vet ./...", "workdir": "/workspace"},
			wantText: "$ go vet ./... (cwd: /workspace)",
		},
		{
			name:     "shell wrapper argv",
			toolName: "local_shell",
			args:     map[string]any{"command": []any{"/bin/bash", "-lc", "make test"}},
			wantText: "$ make test",
		},
		{
			name:     "file args sorted key value",
			toolName: "edit",
			args: map[string]any{
				"path":       "internal/app.go",
				"old_string": "before",
				"new_string": "after",
			},
			wantText: `new_string="after", old_string="before", path="internal/app.go"`,
		},
		{
			name:     "numeric scalar",
			toolName: "glob",
			args:     map[string]any{"pattern": "**/*.go", "limit": 50},
			wantText: `limit=50, pattern="**/*.go"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := &harnessv1.SessionEvent{}
			fillToolExecutionStart(out, &sdk.ToolExecutionStartData{
				ToolCallID: "tc-summary",
				ToolName:   tc.toolName,
				Arguments:  tc.args,
			}, nil, false)

			expectedArgs, err := json.Marshal(tc.args)
			require.NoError(t, err)
			assert.Equal(t, harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START, out.GetKind())
			assert.Equal(t, "tc-summary", out.GetToolCallId())
			assert.Equal(t, tc.toolName, out.GetToolName())
			assert.JSONEq(t, string(expectedArgs), string(out.GetArgumentsJson()))
			assert.Equal(t, tc.wantText, out.GetText())
		})
	}
}

func TestFillToolExecutionStartSummarizesNonObjectAndBoundsArgs(t *testing.T) {
	t.Parallel()

	t.Run("non-object json preview", func(t *testing.T) {
		t.Parallel()
		out := &harnessv1.SessionEvent{}
		fillToolExecutionStart(out, &sdk.ToolExecutionStartData{
			ToolCallID: "tc-array",
			ToolName:   "custom",
			Arguments:  []any{"a", float64(1)},
		}, nil, false)
		assert.Equal(t, `["a",1]`, out.GetText())
	})

	t.Run("long ascii summary", func(t *testing.T) {
		t.Parallel()
		out := &harnessv1.SessionEvent{}
		fillToolExecutionStart(out, &sdk.ToolExecutionStartData{
			ToolCallID: "tc-long",
			ToolName:   "bash",
			Arguments:  map[string]any{"command": strings.Repeat("a", 5000)},
		}, nil, false)
		assert.LessOrEqual(t, len(out.GetText()), 2048)
		assert.True(t, strings.HasSuffix(out.GetText(), "..."))
		assert.True(t, strings.HasPrefix(out.GetText(), "$ aaa"))
	})

	t.Run("multibyte summary stays valid utf8", func(t *testing.T) {
		t.Parallel()
		out := &harnessv1.SessionEvent{}
		fillToolExecutionStart(out, &sdk.ToolExecutionStartData{
			ToolCallID: "tc-utf8",
			ToolName:   "bash",
			Arguments:  map[string]any{"command": strings.Repeat("界", 1500)},
		}, nil, false)
		assert.LessOrEqual(t, len(out.GetText()), 2048)
		assert.True(t, strings.HasSuffix(out.GetText(), "..."))
		assert.True(t, utf8.ValidString(out.GetText()))
		assert.NotContains(t, out.GetText(), "\uFFFD")
	})
}

func TestFillToolExecutionStartLeavesNilArgumentsTextEmpty(t *testing.T) {
	t.Parallel()

	out := &harnessv1.SessionEvent{}
	fillToolExecutionStart(out, &sdk.ToolExecutionStartData{
		ToolCallID: "tc-empty",
		ToolName:   "view",
	}, nil, false)

	assert.Empty(t, out.GetText())
	assert.Empty(t, out.GetArgumentsJson())
}
