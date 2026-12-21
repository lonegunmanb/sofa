package server

import (
	"encoding/json"
	"strings"
	"testing"

	harnessv2 "github.com/lonegunmanb/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
)

func TestIssue146CodexTurnForwarderScrubsBeforeTruncate(t *testing.T) {
	stream := newFakeStream(t.Context())
	sess, forwarder := newIssue74Session(t, stream)
	secret := "token-issue146-boundary-secret"
	sess.scrubber = newSecretScrubber([]string{secret})
	forwarder.SetEventScrubber(sess.scrubber, maxEventFieldBytes)

	// The secret starts just before the raw 4096-byte tool text truncation
	// boundary, so scrubbing after truncation would leak a prefix.
	padded := strings.Repeat("a", maxToolTextBytes-5) + secret + " tail"
	sess.handleItemCompleted(appserver.ThreadItem{
		ID:        "item-issue146",
		Type:      "mcpToolCall",
		Status:    "failed",
		ErrMsg:    padded,
		Arguments: json.RawMessage(`{"token":"` + secret + `"}`),
		Output:    json.RawMessage(`{"value":"` + secret + `"}`),
	}, "mcp_tool")

	var completed *harnessv2.SessionEvent
	for _, frame := range drainSessionEvents(t, sess, stream) {
		event := frame.GetEvent()
		if event != nil && event.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE {
			completed = event
		}
	}
	if completed == nil {
		t.Fatal("missing TOOL_EXECUTION_COMPLETE event")
	}
	for name, value := range map[string]string{
		"error_message": completed.GetErrorMessage(),
		"text":          completed.GetText(),
		"result_json":   string(completed.GetResultJson()),
	} {
		if strings.Contains(value, "issue146-boundary-secret") {
			t.Fatalf("%s leaked secret: %q", name, value)
		}
		if strings.Contains(value, "token-issue") {
			t.Fatalf("%s leaked truncated credential prefix: %q", name, value)
		}
	}
	if len(completed.GetResultJson()) > 0 && !json.Valid(completed.GetResultJson()) {
		t.Fatalf("result_json is not valid JSON: %s", completed.GetResultJson())
	}
}
