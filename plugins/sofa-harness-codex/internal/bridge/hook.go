package bridge

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	nibsdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	"github.com/lonegunmanb/sofa-harness-codex/internal/serverproto"
)

// hookInput is the codex hook payload delivered on stdin.
type hookInput struct {
	HookEventName string          `json:"hook_event_name"`
	ToolName      string          `json:"tool_name"`
	ToolUseID     string          `json:"tool_use_id"`
	ToolInput     json.RawMessage `json:"tool_input"`
	ToolResponse  json.RawMessage `json:"tool_response"`
	Error         json.RawMessage `json:"error"`
	SessionID     string          `json:"session_id"`
}

// RunHookBridge asks the host for a PreToolUse decision (or reports a
// PostToolUse outcome) using the default host tool namespace.
func RunHookBridge(socket string, in io.Reader, out io.Writer) error {
	return RunHookBridgeForNamespace(socket, "", in, out)
}

// RunHookBridgeForNamespace asks the host for a PreToolUse decision (or reports
// a PostToolUse outcome) for the configured host tool namespace and prints the
// hook response codex expects.
func RunHookBridgeForNamespace(socket, namespace string, in io.Reader, out io.Writer) error {
	payload, err := io.ReadAll(io.LimitReader(in, 4<<20))
	if err != nil {
		return err
	}
	var input hookInput
	if err := json.Unmarshal(payload, &input); err != nil {
		return fmt.Errorf("decode hook input: %w", err)
	}
	event := strings.TrimSpace(input.HookEventName)
	if event == "" {
		if len(input.ToolResponse) > 0 {
			event = "PostToolUse"
		} else {
			event = "PreToolUse"
		}
	}
	if nibsdk.ResolveHostToolNamespace(namespace).IsHostTool(input.ToolName) {
		// Anti-double-interception: host tools never pass through agent hooks.
		return writeJSONLine(out, map[string]any{})
	}

	switch event {
	case "PreToolUse":
		resp, callErr := call(socket, preToolControlRequest(input))
		if callErr != nil {
			return callErr
		}
		specific := map[string]any{"hookEventName": "PreToolUse"}
		// Never emit hookSpecificOutput.additionalContext in Codex 0.174.0:
		// Codex injects additionalContext as an out-of-band message while
		// function_call items are still awaiting function_call_output, which
		// causes strict Responses API providers (e.g. DeepSeek) to reject the
		// turn with 400 "No tool output found for tool call". On deny, fold any
		// host context into permissionDecisionReason so it travels inside the
		// tool's own function_call_output.
		if !resp.Allow {
			reason := strings.TrimSpace(resp.Reason)
			if reason == "" {
				reason = "denied by sofa gate"
			}
			if extra := strings.TrimSpace(resp.Context); extra != "" && !strings.Contains(reason, extra) {
				reason = reason + "\n\n" + extra
			}
			specific["permissionDecision"] = "deny"
			specific["permissionDecisionReason"] = reason
		} else if len(resp.UpdatedArgs) > 0 && string(resp.UpdatedArgs) != "null" {
			var updated any
			if err := json.Unmarshal(resp.UpdatedArgs, &updated); err != nil {
				return fmt.Errorf("decode modified tool input: %w", err)
			}
			specific["permissionDecision"] = "allow"
			specific["updatedInput"] = updated
			if reason := strings.TrimSpace(resp.Reason); reason != "" {
				specific["permissionDecisionReason"] = reason
			}
		}
		return writeJSONLine(out, map[string]any{"hookSpecificOutput": specific})
	case "PostToolUse", "PostToolUseFailure":
		_, callErr := call(socket, postToolControlRequest(input, event))
		if callErr != nil {
			return callErr
		}
		// Never emit hookSpecificOutput.additionalContext on PostToolUse:
		// Codex 0.174.0 corrupts Responses API function_call_output pairing
		// when PostToolUse injects additionalContext, causing 400 "No tool
		// output found for tool call". Advisories flow via PreToolUse instead.
		return writeJSONLine(out, map[string]any{})
	default:
		return writeJSONLine(out, map[string]any{})
	}
}

func preToolControlRequest(input hookInput) controlRequest {
	category := hookToolCategory(input.ToolName)
	preview := ""
	if category == serverproto.ToolCategoryExec {
		preview = commandPreview(input.ToolInput)
	}
	return controlRequest{
		Op:             "pre_tool_use",
		Tool:           input.ToolName,
		CallID:         input.ToolUseID,
		Args:           input.ToolInput,
		Category:       category,
		CommandPreview: preview,
		SessionID:      input.SessionID,
	}
}

func postToolControlRequest(input hookInput, event string) controlRequest {
	succeeded := event == "PostToolUse" && len(input.ToolResponse) > 0
	exitCode, hasExitCode := exitCodeFromToolResponse(input.ToolResponse)
	category := hookToolCategory(input.ToolName)
	preview := ""
	if category == serverproto.ToolCategoryExec {
		preview = commandPreview(input.ToolInput)
	}
	return controlRequest{
		Op:             "post_tool_use",
		Tool:           input.ToolName,
		CallID:         input.ToolUseID,
		Args:           input.ToolInput,
		Succeeded:      &succeeded,
		Error:          hookErrorText(input.Error),
		Category:       category,
		CommandPreview: preview,
		ExitCode:       exitCode,
		HasExitCode:    hasExitCode,
		SessionID:      input.SessionID,
	}
}

func hookToolCategory(toolName string) string {
	switch hookToolFamily(toolName) {
	case "apply_patch":
		return serverproto.ToolCategoryWrite
	case "shell":
		return serverproto.ToolCategoryExec
	case "read", "read_file", "view_file", "view_image", "glob", "grep", "list_dir", "list_files", "search", "find", "ls":
		return serverproto.ToolCategoryRead
	default:
		return ""
	}
}

func hookToolFamily(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash", "shell", "commandexecution", "command_execution", "exec_command", "unified_exec", "local_shell", "local_shell_call", "locallshellcall":
		return "shell"
	case "apply_patch", "applypatch", "filechange", "file_change", "patch":
		return "apply_patch"
	default:
		return strings.ToLower(strings.TrimSpace(name))
	}
}

func commandPreview(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var payload struct {
		Command json.RawMessage `json:"command"`
		Cmd     json.RawMessage `json:"cmd"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	if text := commandText(payload.Command); text != "" {
		return text
	}
	return commandText(payload.Cmd)
}

func commandText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return strings.TrimSpace(single)
	}
	var parts []string
	if err := json.Unmarshal(raw, &parts); err == nil {
		if script, ok := extractWrappedShellScript(parts); ok {
			return strings.TrimSpace(script)
		}
		return strings.TrimSpace(strings.Join(parts, " "))
	}
	return ""
}

func extractWrappedShellScript(parts []string) (string, bool) {
	if len(parts) < 3 {
		return "", false
	}
	bin := strings.TrimSpace(parts[0])
	if idx := strings.LastIndexAny(bin, "/\\"); idx >= 0 && idx+1 < len(bin) {
		bin = bin[idx+1:]
	}
	switch strings.ToLower(bin) {
	case "sh", "bash":
	default:
		return "", false
	}
	for i := 1; i < len(parts)-1; i++ {
		arg := parts[i]
		if !strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "--") {
			return "", false
		}
		if strings.ContainsRune(arg[1:], 'c') {
			return parts[i+1], true
		}
	}
	return "", false
}

func exitCodeFromToolResponse(raw json.RawMessage) (int32, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return 0, false
	}
	for _, key := range []string{"exit_code", "exitCode"} {
		value, ok := fields[key]
		if !ok {
			continue
		}
		if code, ok := parseJSONInt32(value); ok {
			return code, true
		}
	}
	return 0, false
}

func parseJSONInt32(raw json.RawMessage) (int32, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false
	}
	var number int32
	if err := json.Unmarshal([]byte(trimmed), &number); err == nil {
		return number, true
	}
	var text string
	if err := json.Unmarshal([]byte(trimmed), &text); err == nil {
		parsed, err := strconv.ParseInt(strings.TrimSpace(text), 10, 32)
		if err == nil {
			return int32(parsed), true
		}
	}
	return 0, false
}

func hookErrorText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.ToValidUTF8(text, "\uFFFD")
	}
	return strings.ToValidUTF8(string(raw), "\uFFFD")
}

func writeJSONLine(out io.Writer, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = out.Write(append(payload, '\n'))
	return err
}
