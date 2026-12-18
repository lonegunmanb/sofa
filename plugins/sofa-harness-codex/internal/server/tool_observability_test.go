package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

func newObservabilitySession(t *testing.T, secrets ...string) (*session, *fakeStream) {
	t.Helper()
	stream := newFakeStream(context.Background())
	return &session{
		server:             New(WithClock(func() time.Time { return time.Unix(1700000000, 0) })),
		id:                 "thread-observability",
		stream:             stream,
		scrubber:           newSecretScrubber(secrets),
		toolNames:          map[string]string{},
		toolOutputStreamed: map[string]bool{},
		hookSeen:           map[string]bool{},
		hookMissingWarned:  map[string]bool{},
		hookPosted:         map[string]bool{},
		hookDeclined:       map[string]bool{},
	}, stream
}

func nextSessionEvent(t *testing.T, stream *fakeStream) *harnessv1.SessionEvent {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case frame := <-stream.sent:
			if event := frame.GetEvent(); event != nil {
				return event
			}
		case <-deadline:
			t.Fatal("timed out waiting for a session event")
		}
	}
}

func assertNoMoreEvents(t *testing.T, stream *fakeStream) {
	t.Helper()
	select {
	case frame := <-stream.sent:
		t.Fatalf("unexpected extra frame: event=%v result=%v", frame.GetEvent(), frame.GetTurnResult())
	case <-time.After(25 * time.Millisecond):
	}
}

func decodeArguments(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("arguments_json is not a JSON object: %v: %s", err, raw)
	}
	return out
}

func TestCommandExecutionStartedRendersReadableCommandAndArguments(t *testing.T) {
	tests := []struct {
		name     string
		command  string
		cwd      string
		wantText []string
		wantArgs map[string]any
	}{
		{
			name:     "array command",
			command:  `["bash","-lc","echo hello"]`,
			cwd:      "/workspace/repo",
			wantText: []string{"bash", "-lc", "'echo hello'", "cwd: /workspace/repo"},
			wantArgs: map[string]any{
				"command": []any{"bash", "-lc", "echo hello"},
				"cwd":     "/workspace/repo",
			},
		},
		{
			name:     "string command",
			command:  `"git status --short"`,
			wantText: []string{"git status --short"},
			wantArgs: map[string]any{"command": "git status --short"},
		},
		{
			name:     "object command with cwd",
			command:  `{"command":["go","test","./..."],"cwd":"/tmp/work"}`,
			wantText: []string{"go test ./...", "cwd: /tmp/work"},
			wantArgs: map[string]any{
				"command": []any{"go", "test", "./..."},
				"cwd":     "/tmp/work",
			},
		},
		{
			name:     "object cmd with workdir",
			command:  `{"cmd":"make test","workdir":"/tmp/build"}`,
			wantText: []string{"make test", "cwd: /tmp/build"},
			wantArgs: map[string]any{"command": "make test", "cwd": "/tmp/build"},
		},
		{
			name:     "program with args",
			command:  `{"program":"node","args":["script.js","--flag"]}`,
			wantText: []string{"node script.js --flag"},
			wantArgs: map[string]any{"command": []any{"node", "script.js", "--flag"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sess, stream := newObservabilitySession(t)
			id := "call-command"
			sess.hookSeen[id] = true
			sess.handleItem(true, appserver.ThreadItem{
				ID:      id,
				Type:    "commandExecution",
				Command: json.RawMessage(tt.command),
				Cwd:     tt.cwd,
				Status:  "inProgress",
			})

			event := nextSessionEvent(t, stream)
			if event.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START {
				t.Fatalf("kind = %v, want TOOL_EXECUTION_START", event.GetKind())
			}
			if event.GetToolName() != "shell" || event.GetToolCallId() != id {
				t.Fatalf("tool identity = %q/%q", event.GetToolName(), event.GetToolCallId())
			}
			for _, want := range tt.wantText {
				if !strings.Contains(event.GetText(), want) {
					t.Fatalf("text %q does not contain %q", event.GetText(), want)
				}
			}
			got := decodeArguments(t, event.GetArgumentsJson())
			for key, want := range tt.wantArgs {
				if !jsonValuesEqual(got[key], want) {
					t.Fatalf("arguments[%q] = %#v, want %#v (raw=%s)", key, got[key], want, event.GetArgumentsJson())
				}
			}
			assertNoMoreEvents(t, stream)
		})
	}
}

func TestCommandOutputDeltaBecomesScrubbedShellOutput(t *testing.T) {
	const secret = "sk-live-command-secret-1234567890"
	sess, stream := newObservabilitySession(t, secret)
	id := "call-output"
	sess.hookSeen[id] = true
	sess.handleItem(true, appserver.ThreadItem{
		ID:      id,
		Type:    "commandExecution",
		Command: json.RawMessage(`["echo","hi"]`),
		Status:  "inProgress",
	})
	if event := nextSessionEvent(t, stream); event.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START {
		t.Fatalf("first event = %v, want start", event.GetKind())
	}

	params, _ := json.Marshal(map[string]any{
		"threadId": "thread-observability", "turnId": "turn-1", "itemId": id,
		"delta": "line one\nAuthorization: Bearer " + secret + "\n",
	})
	sess.handleNotification(appserver.Notification{Method: "item/commandExecution/outputDelta", Params: params})

	event := nextSessionEvent(t, stream)
	if event.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT {
		t.Fatalf("kind = %v, want TOOL_SHELL_OUTPUT", event.GetKind())
	}
	if event.GetToolCallId() != id || event.GetToolName() != "shell" {
		t.Fatalf("tool identity = %q/%q", event.GetToolCallId(), event.GetToolName())
	}
	if !strings.Contains(event.GetText(), "line one") {
		t.Fatalf("shell output lost text: %q", event.GetText())
	}
	if strings.Contains(event.GetText(), secret) || !strings.Contains(event.GetText(), "[REDACTED]") {
		t.Fatalf("shell output was not scrubbed: %q", event.GetText())
	}
	assertNoMoreEvents(t, stream)
}

func TestFileChangeOutputDeltaUsesApplyPatchToolWhenStartWasMissed(t *testing.T) {
	sess, stream := newObservabilitySession(t)
	params, _ := json.Marshal(map[string]any{
		"itemId": "file-call", "chunk": "patch output",
	})
	sess.handleNotification(appserver.Notification{Method: "item/fileChange/outputDelta", Params: params})

	event := nextSessionEvent(t, stream)
	if event.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT {
		t.Fatalf("kind = %v, want TOOL_SHELL_OUTPUT", event.GetKind())
	}
	if event.GetToolCallId() != "file-call" || event.GetToolName() != "apply_patch" {
		t.Fatalf("tool identity = %q/%q", event.GetToolCallId(), event.GetToolName())
	}
	if event.GetText() != "patch output" {
		t.Fatalf("text = %q", event.GetText())
	}
}

func TestCommandCompletionReportsExitCodeWithoutDuplicateAggregatedOutput(t *testing.T) {
	sess, stream := newObservabilitySession(t)
	id := "call-exit"
	sess.hookSeen[id] = true
	sess.handleItem(true, appserver.ThreadItem{
		ID: id, Type: "commandExecution", Command: json.RawMessage(`["false"]`), Status: "inProgress",
	})
	if event := nextSessionEvent(t, stream); event.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START {
		t.Fatalf("first event = %v", event.GetKind())
	}

	delta, _ := json.Marshal(map[string]any{"itemId": id, "delta": "already streamed\n"})
	sess.handleNotification(appserver.Notification{Method: "item/commandExecution/outputDelta", Params: delta})
	if event := nextSessionEvent(t, stream); event.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT {
		t.Fatalf("delta event = %v", event.GetKind())
	}

	exit := 1
	aggregate := "already streamed\n"
	sess.handleItem(false, appserver.ThreadItem{
		ID: id, Type: "commandExecution", Command: json.RawMessage(`["false"]`), Status: "failed",
		ExitCode: &exit, AggregatedOutput: &aggregate,
		Output: json.RawMessage(`{"exitCode":1}`),
	})

	complete := nextSessionEvent(t, stream)
	if complete.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE {
		t.Fatalf("completion kind = %v (aggregated output was duplicated?)", complete.GetKind())
	}
	if !strings.Contains(complete.GetErrorMessage(), "exit code 1") {
		t.Fatalf("error message = %q, want exit code", complete.GetErrorMessage())
	}
	if !strings.Contains(complete.GetText(), "exit code 1") {
		t.Fatalf("completion text = %q, want exit code", complete.GetText())
	}
	assertNoMoreEvents(t, stream)
}

func TestCommandCompletionFallsBackToAggregatedOutputOnlyWhenNoDeltaWasStreamed(t *testing.T) {
	sess, stream := newObservabilitySession(t)
	id := "call-fallback"
	sess.hookSeen[id] = true
	sess.handleItem(true, appserver.ThreadItem{
		ID: id, Type: "commandExecution", Command: json.RawMessage(`["make"]`), Status: "inProgress",
	})
	if event := nextSessionEvent(t, stream); event.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START {
		t.Fatalf("first event = %v", event.GetKind())
	}

	aggregate := "full output\nsecond line\n"
	sess.handleItem(false, appserver.ThreadItem{
		ID: id, Type: "commandExecution", Command: json.RawMessage(`["make"]`), Status: "completed",
		AggregatedOutput: &aggregate,
	})

	output := nextSessionEvent(t, stream)
	if output.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT {
		t.Fatalf("fallback event = %v, want TOOL_SHELL_OUTPUT", output.GetKind())
	}
	if output.GetText() != aggregate {
		t.Fatalf("fallback text = %q, want %q", output.GetText(), aggregate)
	}
	complete := nextSessionEvent(t, stream)
	if complete.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE {
		t.Fatalf("completion kind = %v", complete.GetKind())
	}
	if complete.GetErrorMessage() != "" {
		t.Fatalf("zero exit must not be an error: %q", complete.GetErrorMessage())
	}
	assertNoMoreEvents(t, stream)
}

func TestCommandCompletionParsesLegacyOutputExitCodeAndAggregate(t *testing.T) {
	sess, stream := newObservabilitySession(t)
	id := "call-legacy"
	sess.hookSeen[id] = true
	sess.handleItem(true, appserver.ThreadItem{
		ID: id, Type: "commandExecution", Command: json.RawMessage(`["false"]`), Status: "inProgress",
	})
	if event := nextSessionEvent(t, stream); event.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START {
		t.Fatalf("first event = %v", event.GetKind())
	}

	sess.handleItem(false, appserver.ThreadItem{
		ID: id, Type: "commandExecution", Command: json.RawMessage(`["false"]`), Status: "completed",
		Output: json.RawMessage(`{"exitCode":2,"aggregatedOutput":"boom"}`),
	})
	output := nextSessionEvent(t, stream)
	if output.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT || output.GetText() != "boom" {
		t.Fatalf("legacy aggregate = %v/%q", output.GetKind(), output.GetText())
	}
	complete := nextSessionEvent(t, stream)
	if !strings.Contains(complete.GetErrorMessage(), "exit code 2") {
		t.Fatalf("legacy exit code error = %q", complete.GetErrorMessage())
	}
}

func TestFileChangeStartAndCompleteSummarizePathsAndKinds(t *testing.T) {
	sess, stream := newObservabilitySession(t)
	id := "file-call"
	sess.hookSeen[id] = true
	changes := json.RawMessage(`[
		{"path":"internal/a.go","kind":"update"},
		{"path":"docs/b.md","kind":{"type":"add"}},
		{"path":"old/c.txt","operation":"delete"}
	]`)
	sess.handleItem(true, appserver.ThreadItem{ID: id, Type: "fileChange", Changes: changes, Status: "inProgress"})
	start := nextSessionEvent(t, stream)
	if start.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START || start.GetToolName() != "apply_patch" {
		t.Fatalf("start = %v/%q", start.GetKind(), start.GetToolName())
	}
	for _, want := range []string{"internal/a.go", "docs/b.md", "old/c.txt", "update", "add", "delete"} {
		if !strings.Contains(start.GetText(), want) {
			t.Fatalf("start text %q missing %q", start.GetText(), want)
		}
	}

	sess.handleItem(false, appserver.ThreadItem{ID: id, Type: "fileChange", Changes: changes, Status: "completed"})
	complete := nextSessionEvent(t, stream)
	if complete.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE {
		t.Fatalf("completion = %v", complete.GetKind())
	}
	for _, want := range []string{"internal/a.go", "docs/b.md", "old/c.txt"} {
		if !strings.Contains(complete.GetText(), want) {
			t.Fatalf("completion text %q missing %q", complete.GetText(), want)
		}
	}
	assertNoMoreEvents(t, stream)
}

func TestMCPToolCallStartSummarizesScrubbedArguments(t *testing.T) {
	const secret = "sk-live-mcp-secret-1234567890"
	sess, stream := newObservabilitySession(t, secret)
	id := "mcp-call"
	sess.handleItem(true, appserver.ThreadItem{
		ID: id, Type: "mcpToolCall", Server: "sofa", Tool: "sofa_query", Status: "inProgress",
		Arguments: json.RawMessage(`{"query":"select * from t where key='` + secret + `'","limit":5}`),
	})
	event := nextSessionEvent(t, stream)
	if event.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START {
		t.Fatalf("kind = %v", event.GetKind())
	}
	if event.GetToolName() != "mcp__sofa__sofa_query" || event.GetToolCallId() != id {
		t.Fatalf("tool identity = %q/%q", event.GetToolName(), event.GetToolCallId())
	}
	for _, want := range []string{"arguments:", "query", "limit", "5", "[REDACTED]"} {
		if !strings.Contains(event.GetText(), want) {
			t.Fatalf("mcp summary %q missing %q", event.GetText(), want)
		}
	}
	if strings.Contains(event.GetText(), secret) || strings.Contains(string(event.GetArgumentsJson()), secret) {
		t.Fatalf("mcp secret leaked: text=%q args=%s", event.GetText(), event.GetArgumentsJson())
	}
}

func TestSecretScrubberRedactsLiteralsAndCredentialShapes(t *testing.T) {
	const literal = "registered-secret-value"
	scrubber := newSecretScrubber([]string{literal})
	input := strings.Join([]string{
		"literal=" + literal,
		"bearer=Bearer abcdefgh12345678",
		"openai=sk-abcdefghijklmnopqrstuvwxyz",
		"anthropic=sk-ant-api03-abcdefghijklmnop",
		"github=ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"pat=github_pat_abcdefghijklmnopqrstuvwxyz",
	}, " ")
	got := scrubber.Scrub(input)
	for _, leaked := range []string{literal, "abcdefgh12345678", "sk-abcdefghijklmnopqrstuvwxyz", "sk-ant-api03", "ghp_abcdefghijklmnop", "github_pat_abcdefghijklmnop"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("scrubbed text still contains %q: %q", leaked, got)
		}
	}
	if strings.Count(got, "[REDACTED]") < 6 {
		t.Fatalf("expected every credential shape to be redacted, got %q", got)
	}
}

func TestScrubberForSessionRegistersProviderAndHarnessSecrets(t *testing.T) {
	const (
		providerKey = "sk-live-provider-secret-1234567890"
		bearerToken = "bearer-literal-secret-value"
		envToken    = "env-literal-secret-value"
	)
	req := &harnessv1.OpenSessionRequest{
		Provider: &harnessv1.ProviderConfig{
			Type:    "openai",
			BaseUrl: "https://api.example.test/v1",
			Auth:    &harnessv1.ProviderConfig_ApiKey{ApiKey: providerKey},
		},
		HarnessEnv: map[string]string{"SERVICE_TOKEN": envToken},
	}
	auth := authResolution{ExtraEnv: map[string]string{providerAuthHeaderEnv: "Bearer " + bearerToken}}
	scrubber := scrubberForSession(req, auth)
	got := scrubber.Scrub(strings.Join([]string{providerKey, bearerToken, envToken}, " "))
	for _, leaked := range []string{providerKey, bearerToken, envToken} {
		if strings.Contains(got, leaked) {
			t.Fatalf("session scrubber leaked %q in %q", leaked, got)
		}
	}
}

func TestToolErrorMessageSanitizesInvalidUTF8(t *testing.T) {
	tests := []struct {
		name string
		item appserver.ThreadItem
		want string
	}{
		{
			name: "raw invalid json array fallback",
			item: appserver.ThreadItem{Error: json.RawMessage([]byte("[\"boom \xff\xfe\"]"))},
			want: "[\"boom \uFFFD\"]",
		},
		{
			name: "raw invalid json string",
			item: appserver.ThreadItem{Error: json.RawMessage([]byte("\"boom \xff\xfe\""))},
			want: "boom \uFFFD\uFFFD",
		},
		{
			name: "raw invalid json object field",
			item: appserver.ThreadItem{Error: json.RawMessage([]byte("{\"message\":\"boom \xff\xfe\"}"))},
			want: "boom \uFFFD\uFFFD",
		},
		{
			name: "raw invalid err msg",
			item: appserver.ThreadItem{ErrMsg: "boom \xff\xfe"},
			want: "boom \uFFFD",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := toolErrorMessage(tt.item)
			if !utf8.ValidString(got) {
				t.Fatalf("toolErrorMessage produced invalid UTF-8: %q", got)
			}
			if got != tt.want {
				t.Fatalf("toolErrorMessage = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestToolErrorMessageBoundsOversizedRawFallback(t *testing.T) {
	payload := "[\"" + strings.Repeat("a", maxToolTextBytes+128) + "\xff\xfe\"]"
	got := toolErrorMessage(appserver.ThreadItem{Error: json.RawMessage([]byte(payload))})
	if !utf8.ValidString(got) {
		t.Fatalf("toolErrorMessage produced invalid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "... (truncated)") {
		t.Fatalf("toolErrorMessage = %q, want truncation suffix", got)
	}
	if len(got) > maxToolTextBytes+len("... (truncated)") {
		t.Fatalf("toolErrorMessage length = %d, want bounded", len(got))
	}
}

func jsonValuesEqual(got, want any) bool {
	gotJSON, err := json.Marshal(got)
	if err != nil {
		return false
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		return false
	}
	return string(gotJSON) == string(wantJSON)
}
