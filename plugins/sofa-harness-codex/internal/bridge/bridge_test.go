package bridge

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa-harness-codex/internal/serverproto"
)

// startControlServer serves one control request per connection with handler and
// returns the socket path plus the recorded requests.
func startControlServer(t *testing.T, handler func(serverproto.Request) serverproto.Response) (string, *[]serverproto.Request) {
	t.Helper()
	dir, err := os.MkdirTemp("", "sfb")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "c.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	recorded := make([]serverproto.Request, 0, 4)
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				reader := bufio.NewReader(conn)
				line, readErr := reader.ReadBytes('\n')
				if readErr != nil {
					return
				}
				var req serverproto.Request
				if decodeErr := json.Unmarshal(line, &req); decodeErr != nil {
					return
				}
				recorded = append(recorded, req)
				payload, _ := json.Marshal(handler(req))
				_, _ = conn.Write(append(payload, '\n'))
			}()
		}
	}()
	return socket, &recorded
}

func runMCP(t *testing.T, socket, input string) []map[string]any {
	t.Helper()
	var out strings.Builder
	if err := RunMCPStdio(socket, strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunMCPStdio: %v", err)
	}
	frames := make([]map[string]any, 0, 4)
	scanner := bufio.NewScanner(strings.NewReader(out.String()))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("decode frame %q: %v", line, err)
		}
		frames = append(frames, frame)
	}
	return frames
}

func TestParseArgs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		args       []string
		wantMode   Mode
		wantBridge bool
		wantSocket string
		wantErr    bool
	}{
		{name: "no args is the gRPC server", args: nil, wantMode: ModeServer},
		{name: "unrelated flags stay server", args: []string{"--debug"}, wantMode: ModeServer},
		{name: "mcp bridge", args: []string{"--mcp-stdio-bridge", "--socket", "/run/c.sock"}, wantMode: ModeMCP, wantBridge: true, wantSocket: "/run/c.sock"},
		{name: "hook bridge", args: []string{"--socket", "/run/c.sock", "--hook-bridge"}, wantMode: ModeHook, wantBridge: true, wantSocket: "/run/c.sock"},
		{name: "missing socket fails closed", args: []string{"--mcp-stdio-bridge"}, wantMode: ModeMCP, wantBridge: true, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inv, bridge, err := ParseArgs(tc.args)
			if tc.wantErr != (err != nil) {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if bridge != tc.wantBridge {
				t.Fatalf("bridge = %v, want %v", bridge, tc.wantBridge)
			}
			if inv.Mode != tc.wantMode {
				t.Fatalf("mode = %q, want %q", inv.Mode, tc.wantMode)
			}
			if inv.Socket != tc.wantSocket {
				t.Fatalf("socket = %q, want %q", inv.Socket, tc.wantSocket)
			}
		})
	}
}

func TestMCPStdioInitializesAndListsHostTools(t *testing.T) {
	t.Parallel()
	socket, recorded := startControlServer(t, func(req serverproto.Request) serverproto.Response {
		if req.Op != "list_tools" {
			t.Errorf("op = %q, want list_tools", req.Op)
		}
		return serverproto.Response{Tools: &[]serverproto.Tool{
			{Name: "sofa_complete_work", Description: "finish the node", InputSchema: json.RawMessage(`{"type":"object"}`)},
			{Name: "sofa_post_message", Description: "talk to the operator"},
		}}
	})

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		"",
	}, "\n")
	frames := runMCP(t, socket, input)
	if len(frames) != 2 {
		t.Fatalf("frames = %d, want 2: %+v", len(frames), frames)
	}
	initResult, _ := frames[0]["result"].(map[string]any)
	if initResult["protocolVersion"] != mcpProtocolVersion {
		t.Fatalf("protocolVersion = %v", initResult["protocolVersion"])
	}
	info, _ := initResult["serverInfo"].(map[string]any)
	if info["name"] != "nib_host" {
		t.Fatalf("serverInfo = %+v", info)
	}
	listResult, _ := frames[1]["result"].(map[string]any)
	tools, _ := listResult["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("tools = %+v", listResult["tools"])
	}
	first, _ := tools[0].(map[string]any)
	if first["name"] != "sofa_complete_work" || first["description"] != "finish the node" {
		t.Fatalf("tool[0] = %+v", first)
	}
	if schema, ok := first["inputSchema"].(map[string]any); !ok || schema["type"] != "object" {
		t.Fatalf("tool[0].inputSchema = %+v", first["inputSchema"])
	}
	// A tool without a declared schema still advertises a usable object schema.
	second, _ := tools[1].(map[string]any)
	if schema, ok := second["inputSchema"].(map[string]any); !ok || schema["type"] != "object" {
		t.Fatalf("tool[1].inputSchema = %+v", second["inputSchema"])
	}
	if len(*recorded) != 1 {
		t.Fatalf("control requests = %d, want 1", len(*recorded))
	}
}

func TestMCPStdioCallsHostToolAndUnwrapsText(t *testing.T) {
	t.Parallel()
	socket, recorded := startControlServer(t, func(req serverproto.Request) serverproto.Response {
		if req.Op != "call_tool" || req.Tool != "sofa_complete_work" {
			t.Errorf("unexpected control request %+v", req)
		}
		if string(req.Args) != `{"summary":"done"}` {
			t.Errorf("args = %s", req.Args)
		}
		return serverproto.Response{Text: `{"text":"recorded"}`, ResultType: 1}
	})

	input := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"sofa_complete_work","arguments":{"summary":"done"}}}` + "\n"
	frames := runMCP(t, socket, input)
	if len(frames) != 1 {
		t.Fatalf("frames = %+v", frames)
	}
	result, _ := frames[0]["result"].(map[string]any)
	if result["isError"] != false {
		t.Fatalf("isError = %v", result["isError"])
	}
	content, _ := result["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %+v", content)
	}
	block, _ := content[0].(map[string]any)
	if block["text"] != "recorded" {
		t.Fatalf("text = %v, want the unwrapped envelope", block["text"])
	}
	if len(*recorded) != 1 {
		t.Fatalf("control requests = %d, want 1", len(*recorded))
	}
}

func TestMCPStdioReportsHandlerError(t *testing.T) {
	t.Parallel()
	socket, _ := startControlServer(t, func(serverproto.Request) serverproto.Response {
		return serverproto.Response{HandlerErr: "boom", ResultType: 2}
	})

	input := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sofa_complete_work","arguments":{}}}` + "\n"
	frames := runMCP(t, socket, input)
	result, _ := frames[0]["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("isError = %v, want true", result["isError"])
	}
	content, _ := result["content"].([]any)
	block, _ := content[0].(map[string]any)
	if block["text"] != "boom" {
		t.Fatalf("text = %v, want boom", block["text"])
	}
}

func TestMCPStdioRejectsUnknownMethodAndBadJSON(t *testing.T) {
	t.Parallel()
	socket, _ := startControlServer(t, func(serverproto.Request) serverproto.Response {
		return serverproto.Response{}
	})

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"prompts/get"}`,
		`not json`,
		"",
	}, "\n")
	frames := runMCP(t, socket, input)
	if len(frames) != 2 {
		t.Fatalf("frames = %+v", frames)
	}
	first, _ := frames[0]["error"].(map[string]any)
	if first["code"] != float64(-32601) {
		t.Fatalf("unknown method code = %v", first["code"])
	}
	second, _ := frames[1]["error"].(map[string]any)
	if second["code"] != float64(-32700) {
		t.Fatalf("parse error code = %v", second["code"])
	}
}

func TestMCPStdioFailsClosedWhenTheHostIsGone(t *testing.T) {
	t.Parallel()
	// No listener at this path: the bridge must report a tool error, not a pass.
	input := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sofa_complete_work","arguments":{}}}` + "\n"
	frames := runMCP(t, filepath.Join(t.TempDir(), "missing.sock"), input)
	result, _ := frames[0]["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("isError = %v, want true", result["isError"])
	}
}

func runHook(t *testing.T, socket, input string) map[string]any {
	t.Helper()
	var out strings.Builder
	if err := RunHookBridge(socket, strings.NewReader(input), &out); err != nil {
		t.Fatalf("RunHookBridge: %v", err)
	}
	line := strings.TrimSpace(out.String())
	var frame map[string]any
	if err := json.Unmarshal([]byte(line), &frame); err != nil {
		t.Fatalf("decode hook output %q: %v", line, err)
	}
	return frame
}

func TestHookBridgePreToolUseAllowsWithHostVerdict(t *testing.T) {
	t.Parallel()
	socket, recorded := startControlServer(t, func(req serverproto.Request) serverproto.Response {
		if req.Op != "pre_tool_use" || req.Tool != "Bash" {
			t.Errorf("unexpected control request %+v", req)
		}
		if string(req.Args) != `{"command":"ls"}` {
			t.Errorf("args = %s", req.Args)
		}
		if req.CallID != "call-1" || req.HookID != "" {
			t.Errorf("call_id=%q hook_id=%q, want native call-1 and empty hook id", req.CallID, req.HookID)
		}
		if req.SessionID != "sess-pre" {
			t.Errorf("session_id = %q, want sess-pre", req.SessionID)
		}
		return serverproto.Response{
			Allow:       true,
			Reason:      "gate 1 allows read-only commands",
			Context:     "remember the constitution",
			UpdatedArgs: json.RawMessage(`{"command":"ls -la"}`),
		}
	})

	frame := runHook(t, socket, `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_use_id":"call-1","tool_input":{"command":"ls"},"session_id":"sess-pre"}`)
	specific, _ := frame["hookSpecificOutput"].(map[string]any)
	if specific["permissionDecision"] != "allow" {
		t.Fatalf("permissionDecision = %v", specific["permissionDecision"])
	}
	if specific["permissionDecisionReason"] != "gate 1 allows read-only commands" {
		t.Fatalf("reason = %v", specific["permissionDecisionReason"])
	}
	if _, ok := specific["additionalContext"]; ok {
		t.Fatalf("PreToolUse allow must not emit additionalContext (breaks Codex 0.174.0 Responses API): %+v", specific)
	}
	updated, _ := specific["updatedInput"].(map[string]any)
	if updated["command"] != "ls -la" {
		t.Fatalf("updatedInput = %+v", updated)
	}
	if len(*recorded) != 1 || (*recorded)[0].CallID != "call-1" {
		t.Fatalf("recorded = %+v", *recorded)
	}
}

func TestHookBridgePreToolUseDenies(t *testing.T) {
	t.Parallel()
	socket, _ := startControlServer(t, func(serverproto.Request) serverproto.Response {
		return serverproto.Response{Allow: false, Reason: "gate 1 denies git push"}
	})

	frame := runHook(t, socket, `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_use_id":"call-2","tool_input":{"command":"git push"}}`)
	specific, _ := frame["hookSpecificOutput"].(map[string]any)
	if specific["permissionDecision"] != "deny" {
		t.Fatalf("permissionDecision = %v, want deny", specific["permissionDecision"])
	}
	if specific["permissionDecisionReason"] != "gate 1 denies git push" {
		t.Fatalf("reason = %v", specific["permissionDecisionReason"])
	}
}

func TestHookBridgePreToolUseDeniesWithEmptyReasonFallback(t *testing.T) {
	t.Parallel()
	socket, _ := startControlServer(t, func(serverproto.Request) serverproto.Response {
		return serverproto.Response{Allow: false, Reason: "  ", Context: "pause required"}
	})

	frame := runHook(t, socket, `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_use_id":"call-empty-reason","tool_input":{"command":"ls"}}`)
	specific, _ := frame["hookSpecificOutput"].(map[string]any)
	if specific["permissionDecision"] != "deny" {
		t.Fatalf("permissionDecision = %v, want deny", specific["permissionDecision"])
	}
	if specific["permissionDecisionReason"] != "denied by sofa gate\n\npause required" {
		t.Fatalf("permissionDecisionReason = %v", specific["permissionDecisionReason"])
	}
	if _, ok := specific["additionalContext"]; ok {
		t.Fatalf("PreToolUse deny must fold context into permissionDecisionReason instead of additionalContext: %+v", specific)
	}
	if _, ok := specific["updatedInput"]; ok {
		t.Fatalf("deny unexpectedly supplied updatedInput: %+v", specific)
	}
}

func TestHookBridgePreToolUseAllowsWithoutDecisionOrRewrite(t *testing.T) {
	t.Parallel()
	socket, _ := startControlServer(t, func(serverproto.Request) serverproto.Response {
		return serverproto.Response{Allow: true, Reason: "ignored for ordinary allow", Context: "remember"}
	})

	frame := runHook(t, socket, `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_use_id":"call-unchanged","tool_input":{"command":"ls"}}`)
	specific, _ := frame["hookSpecificOutput"].(map[string]any)
	for _, key := range []string{"permissionDecision", "permissionDecisionReason", "updatedInput"} {
		if _, ok := specific[key]; ok {
			t.Fatalf("ordinary allow unexpectedly supplied %s: %+v", key, specific)
		}
	}
	if _, ok := specific["additionalContext"]; ok {
		t.Fatalf("ordinary allow must not emit additionalContext: %+v", specific)
	}
}

func TestHookBridgePostToolUseReportsOutcome(t *testing.T) {
	t.Parallel()
	socket, recorded := startControlServer(t, func(req serverproto.Request) serverproto.Response {
		if req.Op != "post_tool_use" {
			t.Errorf("op = %q, want post_tool_use", req.Op)
		}
		if req.Succeeded == nil || !*req.Succeeded {
			t.Errorf("succeeded = %v, want true", req.Succeeded)
		}
		if req.CallID != "call-3" || req.HookID != "" {
			t.Errorf("call_id=%q hook_id=%q, want native call-3 and empty hook id", req.CallID, req.HookID)
		}
		if string(req.Args) != `{"command":"ls"}` {
			t.Errorf("post args = %s, want native tool_input", req.Args)
		}
		if req.SessionID != "sess-post" {
			t.Errorf("session_id = %q, want sess-post", req.SessionID)
		}
		return serverproto.Response{OK: true}
	})

	frame := runHook(t, socket, `{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_use_id":"call-3","tool_input":{"command":"ls"},"tool_response":{"exit_code":0},"session_id":"sess-post"}`)
	if len(frame) != 0 {
		t.Fatalf("post-tool frame = %+v, want empty object", frame)
	}
	if len(*recorded) != 1 {
		t.Fatalf("control requests = %d, want 1", len(*recorded))
	}
}

func TestHookBridgeEmptyToolUseIDNeverForged(t *testing.T) {
	t.Parallel()
	socket, recorded := startControlServer(t, func(req serverproto.Request) serverproto.Response {
		if req.CallID != "" || req.HookID != "" {
			t.Errorf("call_id=%q hook_id=%q, want both empty", req.CallID, req.HookID)
		}
		return serverproto.Response{Allow: true, OK: true}
	})
	_ = runHook(t, socket, `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`)
	if len(*recorded) != 1 || (*recorded)[0].CallID != "" || (*recorded)[0].HookID != "" {
		t.Fatalf("recorded = %+v", *recorded)
	}
}

func TestHookBridgePostToolUseFailureReportsFailedOutcome(t *testing.T) {
	t.Parallel()
	socket, recorded := startControlServer(t, func(req serverproto.Request) serverproto.Response {
		if req.Op != "post_tool_use" {
			t.Errorf("op = %q, want post_tool_use", req.Op)
		}
		if req.Succeeded == nil || *req.Succeeded {
			t.Errorf("succeeded = %v, want false", req.Succeeded)
		}
		return serverproto.Response{OK: true}
	})

	frame := runHook(t, socket, `{"hook_event_name":"PostToolUseFailure","tool_name":"Bash","tool_use_id":"call-failed","tool_input":{"command":"false"},"error":"exit 1"}`)
	if len(frame) != 0 {
		t.Fatalf("post-tool failure frame = %+v, want empty object", frame)
	}
	if len(*recorded) != 1 || (*recorded)[0].CallID != "call-failed" {
		t.Fatalf("recorded = %+v", *recorded)
	}
}

func TestCodexHookBridge_PostToolUseAdditionalContextAndCleanPreToolAllow(t *testing.T) {
	t.Parallel()
	socket, recorded := startControlServer(t, func(req serverproto.Request) serverproto.Response {
		switch req.Op {
		case "pre_tool_use":
			return serverproto.Response{Allow: true, OK: true}
		case "post_tool_use":
			if req.CallID == "call-exec" {
				return serverproto.Response{OK: true, Context: "advisory context from host"}
			}
			return serverproto.Response{OK: true}
		default:
			return serverproto.Response{}
		}
	})

	pre := runHook(t, socket, `{"hook_event_name":"PreToolUse","tool_name":"shell","tool_use_id":"call-exec","tool_input":{"command":["sh","-c","go test ./..."]}}`)
	specific, _ := pre["hookSpecificOutput"].(map[string]any)
	for _, key := range []string{"permissionDecision", "permissionDecisionReason", "updatedInput"} {
		if _, ok := specific[key]; ok {
			t.Fatalf("clean PreToolUse allow unexpectedly contained %s: %+v", key, specific)
		}
	}

	post := runHook(t, socket, `{"hook_event_name":"PostToolUse","tool_name":"shell","tool_use_id":"call-exec","tool_input":{"command":"go test ./..."},"tool_response":{"exit_code":0}}`)
	if len(post) != 0 {
		t.Fatalf("PostToolUse with host context = %+v, want empty object to avoid codex orphaned tool outputs", post)
	}

	empty := runHook(t, socket, `{"hook_event_name":"PostToolUse","tool_name":"shell","tool_use_id":"call-noctx","tool_input":{"command":"go test ./..."},"tool_response":{"exit_code":0}}`)
	if len(empty) != 0 {
		t.Fatalf("PostToolUse without context = %+v, want empty object", empty)
	}

	write := runHook(t, socket, `{"hook_event_name":"PreToolUse","tool_name":"apply_patch","tool_use_id":"call-write","tool_input":{}}`)
	writeSpecific, _ := write["hookSpecificOutput"].(map[string]any)
	if _, ok := writeSpecific["permissionDecision"]; ok {
		t.Fatalf("clean PreToolUse write allow unexpectedly contained permissionDecision: %+v", writeSpecific)
	}

	if len(*recorded) != 4 {
		t.Fatalf("control requests = %d, want 4: %+v", len(*recorded), *recorded)
	}
	preReq := (*recorded)[0]
	if preReq.Category != serverproto.ToolCategoryExec {
		t.Fatalf("pre category = %q, want %q", preReq.Category, serverproto.ToolCategoryExec)
	}
	if preReq.CommandPreview != "go test ./..." {
		t.Fatalf("pre command preview = %q, want %q", preReq.CommandPreview, "go test ./...")
	}
	postReq := (*recorded)[1]
	if postReq.Category != serverproto.ToolCategoryExec || postReq.CommandPreview != "go test ./..." {
		t.Fatalf("post exec metadata = %+v", postReq)
	}
	if !postReq.HasExitCode || postReq.ExitCode != 0 {
		t.Fatalf("post exit code = %d (has=%v), want 0 (has=true)", postReq.ExitCode, postReq.HasExitCode)
	}
	if (*recorded)[3].Category != serverproto.ToolCategoryWrite {
		t.Fatalf("write category = %q, want %q", (*recorded)[3].Category, serverproto.ToolCategoryWrite)
	}
}

func TestHookBridgeSkipsHostTools(t *testing.T) {
	t.Parallel()
	// A nonexistent socket proves no control round trip happens for host tools.
	frame := runHook(t, filepath.Join(t.TempDir(), "missing.sock"),
		`{"hook_event_name":"PreToolUse","tool_name":"mcp__nib_host__sofa_complete_work","tool_use_id":"call-4","tool_input":{}}`)
	if len(frame) != 0 {
		t.Fatalf("frame = %+v, want empty object (anti-double-interception)", frame)
	}
}

func TestExitCodeFromToolResponseTreatsNullAsAbsent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		raw     string
		want    int32
		hasCode bool
	}{
		{name: "snake null", raw: `{"exit_code":null}`},
		{name: "camel null", raw: `{"exitCode":null}`},
		{name: "snake zero", raw: `{"exit_code":0}`, want: 0, hasCode: true},
		{name: "camel zero", raw: `{"exitCode":0}`, want: 0, hasCode: true},
		{name: "snake non-zero", raw: `{"exit_code":1}`, want: 1, hasCode: true},
		{name: "camel numeric string", raw: `{"exitCode":"0"}`, want: 0, hasCode: true},
		{name: "null snake falls through to camel", raw: `{"exit_code":null,"exitCode":0}`, want: 0, hasCode: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, ok := exitCodeFromToolResponse(json.RawMessage(tc.raw))
			if code != tc.want || ok != tc.hasCode {
				t.Fatalf("exitCodeFromToolResponse(%s) = (%d, %v), want (%d, %v)", tc.raw, code, ok, tc.want, tc.hasCode)
			}
		})
	}
}

func TestHookBridgeFailsClosedWhenTheHostIsGone(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	err := RunHookBridge(filepath.Join(t.TempDir(), "missing.sock"),
		strings.NewReader(`{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`), &out)
	if err == nil {
		t.Fatalf("expected an error so codex blocks the tool, got output %q", out.String())
	}
	if out.Len() != 0 {
		t.Fatalf("unexpected hook output %q", out.String())
	}
}

func TestHookBridgeRejectsMalformedInput(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	err := RunHookBridge("/nonexistent", strings.NewReader(`{`), &out)
	if err == nil {
		t.Fatal("expected an error for malformed hook input")
	}
	if !strings.Contains(err.Error(), "decode hook input") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunDispatchesBridgeModes(t *testing.T) {
	t.Parallel()
	if err := Run(Invocation{Mode: ModeServer}); err != nil {
		t.Fatalf("server mode must be a no-op here: %v", err)
	}
	// Run hands os.Stdin to the bridge; an empty stdin is a clean EOF.
	if err := Run(Invocation{Mode: ModeMCP, Socket: filepath.Join(t.TempDir(), "missing.sock")}); err != nil {
		t.Fatalf("Run(MCP): %v", err)
	}
	if err := Run(Invocation{Mode: ModeHook, Socket: "/nonexistent"}); err == nil {
		t.Fatal("expected the hook bridge to fail closed on malformed stdin")
	}
}

func TestCommandPreviewExtractsCmdAndWrappedBashScript(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "command string",
			raw:  `{"command":"go test ./..."}`,
			want: "go test ./...",
		},
		{
			name: "cmd string",
			raw:  `{"cmd":"apply_patch <<'EOF'\n*** Begin Patch\n*** End Patch\nEOF"}`,
			want: "apply_patch <<'EOF'\n*** Begin Patch\n*** End Patch\nEOF",
		},
		{
			name: "wrapped bash -lc array preserves multiline script verbatim",
			raw:  `{"command":["/bin/bash","-lc","apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: a.go\n*** End Patch\nEOF"]}`,
			want: "apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: a.go\n*** End Patch\nEOF",
		},
		{
			name: "wrapped sh -c in cmd array",
			raw:  `{"cmd":["sh","-c","grep foo bar 2>/dev/null"]}`,
			want: "grep foo bar 2>/dev/null",
		},
		{
			name: "non-shell array joins tokens",
			raw:  `{"command":["go","test","./..."]}`,
			want: "go test ./...",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := commandPreview(json.RawMessage(tc.raw)); got != tc.want {
				t.Fatalf("commandPreview(%s) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestHookErrorTextSanitizesInvalidUTF8(t *testing.T) {
	t.Parallel()
	rawFallback := json.RawMessage([]byte("raw \xff\xfe"))
	got := hookErrorText(rawFallback)
	if !utf8.ValidString(got) {
		t.Fatalf("hookErrorText(%q) produced invalid UTF-8: %q", rawFallback, got)
	}
	if !strings.Contains(got, "raw ") || !strings.Contains(got, "\uFFFD") {
		t.Fatalf("hookErrorText fallback = %q, want sanitized raw payload", got)
	}

	quoted := json.RawMessage([]byte("\"quoted \xff\xfe\""))
	got = hookErrorText(quoted)
	if !utf8.ValidString(got) {
		t.Fatalf("hookErrorText(%q) produced invalid UTF-8: %q", quoted, got)
	}
	if !strings.Contains(got, "quoted ") {
		t.Fatalf("hookErrorText string = %q, want quoted payload", got)
	}
}
