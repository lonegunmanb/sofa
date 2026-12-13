package bridge

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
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

// hostToolPrefix mirrors codex's MCP namespacing for the sofa bridge server.
const hostToolPrefix = "mcp__sofa__"

// RunHookBridge asks the sofa host for a PreToolUse decision (or reports a
// PostToolUse outcome) and prints the hook response codex expects.
func RunHookBridge(socket string, in io.Reader, out io.Writer) error {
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
	if strings.HasPrefix(input.ToolName, hostToolPrefix) {
		// Anti-double-interception: host tools never pass through agent hooks.
		return writeJSONLine(out, map[string]any{})
	}

	switch event {
	case "PreToolUse":
		resp, callErr := call(socket, controlRequest{
			Op:     "pre_tool_use",
			Tool:   input.ToolName,
			CallID: input.ToolUseID,
			HookID: input.ToolUseID,
			Args:   input.ToolInput,
		})
		if callErr != nil {
			return callErr
		}
		specific := map[string]any{"hookEventName": "PreToolUse"}
		if resp.Context != "" {
			specific["additionalContext"] = resp.Context
		}
		if !resp.Allow {
			reason := strings.TrimSpace(resp.Reason)
			if reason == "" {
				reason = "denied by sofa gate"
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
		succeeded := event == "PostToolUse" && len(input.ToolResponse) > 0
		_, callErr := call(socket, controlRequest{
			Op:        "post_tool_use",
			Tool:      input.ToolName,
			CallID:    input.ToolUseID,
			HookID:    input.ToolUseID,
			Succeeded: &succeeded,
			Error:     hookErrorText(input.Error),
		})
		if callErr != nil {
			return callErr
		}

		func hookErrorText(raw json.RawMessage) string {
			if len(raw) == 0 || string(raw) == "null" {
				return ""
			}
			var text string
			if err := json.Unmarshal(raw, &text); err == nil {
				return text
			}
			return string(raw)
		}
		return writeJSONLine(out, map[string]any{})
	default:
		return writeJSONLine(out, map[string]any{})
	}
}

func writeJSONLine(out io.Writer, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = out.Write(append(payload, '\n'))
	return err
}
