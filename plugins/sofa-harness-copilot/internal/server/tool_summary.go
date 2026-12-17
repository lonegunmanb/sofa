package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxToolArgumentSummaryBytes = 2048
	toolSummaryTruncatedSuffix  = "..."
)

var (
	summaryShellToolNames   = []string{"bash", "sh", "shell", "powershell", "pwsh", "cmd", "run_command", "local_shell", "exec_command", "shell_command"}
	summaryShellCwdKeys     = []string{"cwd", "workdir", "workingDirectory", "working_directory", "dir"}
	summaryShellCommandKeys = []string{"command", "cmd", "script", "argv"}
)

func summarizeToolArguments(toolName string, raw []byte) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	value, ok := decodeJSONValue(raw)
	if !ok {
		return truncateToolSummaryText(strings.TrimSpace(string(raw)))
	}
	summary := ""
	if isSummaryShellTool(toolName) {
		summary = summarizeShellArgs(value)
	}
	if summary == "" {
		summary = summarizeGenericArgs(value)
	}
	return truncateToolSummaryText(summary)
}

func isSummaryShellTool(toolName string) bool {
	name := strings.ToLower(strings.TrimSpace(toolName))
	for _, candidate := range summaryShellToolNames {
		if name == candidate {
			return true
		}
	}
	return false
}

func summarizeShellArgs(value any) string {
	command, cwd, ok := extractExpandedShellDetails(value, 0)
	if !ok {
		return ""
	}
	if command == "" && cwd == "" {
		return ""
	}
	var builder strings.Builder
	if command != "" {
		builder.WriteString("$ ")
		builder.WriteString(command)
	}
	if cwd != "" {
		if builder.Len() > 0 {
			builder.WriteByte(' ')
		}
		builder.WriteString("(cwd: ")
		builder.WriteString(cwd)
		builder.WriteByte(')')
	}
	return builder.String()
}

func extractExpandedShellDetails(value any, depth int) (string, string, bool) {
	if depth > 3 {
		return "", "", false
	}
	switch typed := value.(type) {
	case string:
		command := strings.TrimSpace(typed)
		return command, "", command != ""
	case []any:
		command := summaryCommandFromArray(typed)
		return command, "", command != ""
	case map[string]any:
		return extractExpandedShellObject(typed, depth)
	default:
		return "", "", false
	}
}

func extractExpandedShellObject(object map[string]any, depth int) (string, string, bool) {
	cwd := firstSummaryString(object, summaryShellCwdKeys...)
	if command, innerCwd, ok := firstSummaryShellField(object, depth); ok {
		return command, firstNonEmptyText(innerCwd, cwd), true
	}
	if command, ok := summaryProgramCommand(object); ok {
		return command, cwd, true
	}
	if raw, ok := object["args"]; ok {
		if command, innerCwd, found := extractExpandedShellDetails(raw, depth+1); found {
			return command, firstNonEmptyText(innerCwd, cwd), true
		}
	}
	if action, ok := object["action"]; ok {
		if command, innerCwd, found := extractExpandedShellDetails(action, depth+1); found {
			return command, firstNonEmptyText(innerCwd, cwd), true
		}
	}
	if cwd != "" {
		return "", cwd, true
	}
	return "", "", false
}

func firstSummaryShellField(object map[string]any, depth int) (string, string, bool) {
	for _, key := range summaryShellCommandKeys {
		raw, ok := object[key]
		if !ok {
			continue
		}
		if command, cwd, found := extractExpandedShellDetails(raw, depth+1); found {
			return command, cwd, true
		}
	}
	return "", "", false
}

func summaryProgramCommand(object map[string]any) (string, bool) {
	program := firstSummaryString(object, "program", "executable")
	if program == "" {
		return "", false
	}
	args, ok := object["args"].([]any)
	if !ok {
		return program, true
	}
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, program)
	for _, arg := range args {
		parts = append(parts, summaryScalarString(arg))
	}
	return strings.TrimSpace(strings.Join(parts, " ")), true
}

func summaryCommandFromArray(values []any) string {
	if len(values) == 0 {
		return ""
	}
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, summaryScalarString(value))
	}
	if script, ok := shellWrapperScript(parts); ok {
		return strings.TrimSpace(script)
	}
	return strings.TrimSpace(strings.Join(parts, " "))
}

func summarizeGenericArgs(value any) string {
	object, ok := value.(map[string]any)
	if !ok {
		return compactSummaryJSON(value)
	}
	if len(object) == 0 {
		return ""
	}
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+summaryArgumentScalar(object[key]))
	}
	return strings.Join(parts, ", ")
}

func summaryArgumentScalar(value any) string {
	switch typed := value.(type) {
	case string:
		return strconv.Quote(typed)
	case nil:
		return "null"
	case map[string]any, []any:
		return compactSummaryJSON(typed)
	default:
		return fmt.Sprint(typed)
	}
}

func compactSummaryJSON(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func summaryScalarString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case nil:
		return ""
	case map[string]any, []any:
		return compactSummaryJSON(typed)
	default:
		return fmt.Sprint(typed)
	}
}

func firstSummaryString(object map[string]any, keys ...string) string {
	for _, key := range keys {
		value, ok := object[key].(string)
		if ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func firstNonEmptyText(primary, fallback string) string {
	if primary != "" {
		return primary
	}
	return fallback
}

func truncateToolSummaryText(text string) string {
	valid := strings.ToValidUTF8(text, "\uFFFD")
	if len(valid) <= maxToolArgumentSummaryBytes {
		return valid
	}
	limit := maxToolArgumentSummaryBytes - len(toolSummaryTruncatedSuffix)
	cut := limit
	for cut > 0 && !utf8.RuneStart(valid[cut]) {
		cut--
	}
	return valid[:cut] + toolSummaryTruncatedSuffix
}
