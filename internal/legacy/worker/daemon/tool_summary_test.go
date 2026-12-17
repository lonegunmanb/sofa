package daemon

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNodeLogPipelineBuildLogEventToolStartFallbackSummary(t *testing.T) {
	t.Parallel()

	const secret = "DAEMON_SECRET_TOKEN_0123456789"
	pipeline := &nodeLogPipeline{cfg: logPipelineConfig{
		RunID:     "run-summary",
		NodeAddr:  "worker.summary",
		Epoch:     1,
		ProcessID: "proc-summary",
		Redactor:  redact.New([]string{secret}),
	}}

	t.Run("shell command", func(t *testing.T) {
		t.Parallel()
		ev := pipeline.buildLogEvent(harnessruntime.Event{
			Kind:          harnessruntime.EventToolExecutionStart,
			ToolCallID:    "tc-shell",
			ToolName:      "bash",
			ArgumentsJSON: []byte(`{"command":"go test ./..."}`),
		})
		assert.Equal(t, "tool_execution_start", ev.Kind)
		assert.Equal(t, "$ go test ./...", ev.Text)
	})

	t.Run("generic object is sorted and redacted", func(t *testing.T) {
		t.Parallel()
		raw, err := json.Marshal(map[string]any{
			"path":  "src/a.go",
			"token": secret,
		})
		require.NoError(t, err)
		ev := pipeline.buildLogEvent(harnessruntime.Event{
			Kind:          harnessruntime.EventToolExecutionStart,
			ToolCallID:    "tc-edit",
			ToolName:      "edit",
			ArgumentsJSON: raw,
		})
		assert.Equal(t, `path="src/a.go", token="[redacted]"`, ev.Text)
		assert.NotContains(t, ev.Text, secret)
	})

	t.Run("existing text is preserved", func(t *testing.T) {
		t.Parallel()
		ev := pipeline.buildLogEvent(harnessruntime.Event{
			Kind:          harnessruntime.EventToolExecutionStart,
			ToolCallID:    "tc-existing",
			ToolName:      "bash",
			Text:          "plugin supplied summary",
			ArgumentsJSON: []byte(`{"command":"ignored"}`),
		})
		assert.Equal(t, "plugin supplied summary", ev.Text)
	})

	t.Run("long multibyte summary is bounded", func(t *testing.T) {
		t.Parallel()
		raw, err := json.Marshal(map[string]any{"command": strings.Repeat("界", 1500)})
		require.NoError(t, err)
		ev := pipeline.buildLogEvent(harnessruntime.Event{
			Kind:          harnessruntime.EventToolExecutionStart,
			ToolCallID:    "tc-long",
			ToolName:      "bash",
			ArgumentsJSON: raw,
		})
		assert.NotEmpty(t, ev.Text)
		assert.LessOrEqual(t, len(ev.Text), 2048)
		assert.True(t, strings.HasSuffix(ev.Text, "..."))
		assert.True(t, utf8.ValidString(ev.Text))
	})
}
