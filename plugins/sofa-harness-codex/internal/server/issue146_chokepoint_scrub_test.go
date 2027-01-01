package server

import (
	"encoding/json"
	"strings"
	"testing"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
)

const (
	issue146Secret         = "q7z2v-issue146-boundary-secret"
	issue146BoundaryPrefix = 5
)

func TestIssue146CodexTurnForwarderScrubsBeforeTruncate(t *testing.T) {
	stream := newFakeStream(t.Context())
	sess, forwarder := newIssue74Session(t, stream)
	sess.scrubber = newSecretScrubber([]string{issue146Secret})
	forwarder.SetEventScrubber(sess.scrubber, maxEventFieldBytes)

	// The secret starts five bytes before each raw summary cut, so scrubbing
	// after truncation retains the exact prefix issue146Secret[:5].
	argumentPad := strings.Repeat("a", maxArgumentTextBytes-len(`token="`)-issue146BoundaryPrefix)
	errorPad := strings.Repeat("b", maxToolTextBytes-issue146BoundaryPrefix)
	sess.handleItemStarted(appserver.ThreadItem{
		ID:        "item-issue146",
		Type:      "mcpToolCall",
		Server:    "nib_host",
		Tool:      "sofa_boundary",
		Status:    "inProgress",
		Arguments: json.RawMessage(`{"token":"` + argumentPad + issue146Secret + ` tail"}`),
	}, "mcp_tool")
	sess.handleItemCompleted(appserver.ThreadItem{
		ID:        "item-issue146",
		Type:      "mcpToolCall",
		Server:    "nib_host",
		Tool:      "sofa_boundary",
		Status:    "failed",
		ErrMsg:    errorPad + issue146Secret + " tail",
		Arguments: json.RawMessage(`{"token":"` + issue146Secret + `"}`),
		Output:    json.RawMessage(`{"value":"` + issue146Secret + `"}`),
	}, "mcp_tool")

	var started, completed *harnessv2.SessionEvent
	for _, frame := range drainSessionEvents(t, sess, stream) {
		event := frame.GetEvent()
		if event == nil {
			continue
		}
		switch event.GetKind() {
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START:
			started = event
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE:
			completed = event
		}
	}
	if started == nil || completed == nil {
		t.Fatalf("missing tool lifecycle events: started=%v completed=%v", started != nil, completed != nil)
	}
	assertIssue146EventScrubbed(t, "tool start", started)
	assertIssue146EventScrubbed(t, "tool complete", completed)
	if !strings.Contains(started.GetText(), "[REDA") {
		t.Fatalf("start text must carry the scrubbed placeholder: %q", started.GetText())
	}
	if !strings.Contains(completed.GetErrorMessage(), "[REDA") {
		t.Fatalf("complete error_message must carry the scrubbed placeholder: %q", completed.GetErrorMessage())
	}
	if !strings.Contains(string(completed.GetResultJson()), "[REDACTED]") {
		t.Fatalf("complete result_json must carry the redacted value: %s", completed.GetResultJson())
	}
}

func TestIssue146CodexRunTurnScrubsToolEventsBeforeTruncate(t *testing.T) {
	t.Setenv(fakeTurnEnv, "mcp-boundary-secret-tool")
	t.Setenv(fakeBoundaryToolSecretEnv, issue146Secret)
	req := testProviderRequest(t)
	req.Provider.Auth = &harnessv2.ProviderConfig_ApiKey{ApiKey: issue146Secret}
	srv := newTestServer(t)
	opened := openTestSession(t, srv, req)
	if opened.GetError() != nil {
		t.Fatalf("OpenSession: %v", opened.GetError())
	}

	frames, result := issue82RunTurn(t, srv, opened.GetSessionId(), "host-turn-issue146", "hello")
	if result.GetError() != nil {
		t.Fatalf("turn error: %v", result.GetError())
	}
	var started, completed *harnessv2.SessionEvent
	for _, frame := range frames {
		event := frame.GetEvent()
		if event == nil {
			continue
		}
		switch event.GetKind() {
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START:
			started = event
		case harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE:
			completed = event
		}
	}
	if started == nil || completed == nil {
		t.Fatalf("missing RunTurn tool lifecycle events: started=%v completed=%v", started != nil, completed != nil)
	}
	assertIssue146EventScrubbed(t, "RunTurn tool start", started)
	assertIssue146EventScrubbed(t, "RunTurn tool complete", completed)
	if !strings.Contains(started.GetText(), "[REDA") {
		t.Fatalf("RunTurn start text must carry the scrubbed placeholder: %q", started.GetText())
	}
	if !strings.Contains(completed.GetErrorMessage(), "[REDA") {
		t.Fatalf("RunTurn complete error_message must carry the scrubbed placeholder: %q", completed.GetErrorMessage())
	}
}

func assertIssue146EventScrubbed(t *testing.T, label string, event *harnessv2.SessionEvent) {
	t.Helper()
	fields := map[string]string{
		"error_message":  event.GetErrorMessage(),
		"text":           event.GetText(),
		"arguments_json": string(event.GetArgumentsJson()),
		"result_json":    string(event.GetResultJson()),
	}
	for name, value := range fields {
		if value == "" {
			continue
		}
		if strings.Contains(value, issue146Secret) {
			t.Fatalf("%s %s leaked full secret: %q", label, name, value)
		}
		if fragment := issue146Secret[:issue146BoundaryPrefix]; strings.Contains(value, fragment) {
			t.Fatalf("%s %s leaked retained boundary fragment %q: %q", label, name, fragment, value)
		}
	}
	for _, name := range []string{"arguments_json", "result_json"} {
		if raw := fields[name]; raw != "" && !json.Valid([]byte(raw)) {
			t.Fatalf("%s %s is not valid JSON: %s", label, name, raw)
		}
	}
}
