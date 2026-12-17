package runtime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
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
	shellToolNames   = []string{"bash", "sh", "shell", "powershell", "pwsh", "cmd", "run_command", "local_shell", "exec_command", "shell_command"}
	shellCwdKeys     = []string{"cwd", "workdir", "workingDirectory", "working_directory", "dir"}
	shellCommandKeys = []string{"command", "cmd", "script", "argv"}
)

// SummarizeToolArguments renders a concise, bounded tool-start summary from raw JSON
// arguments. The scrub callback is applied before parsing and again before truncation so a
// truncated summary can never expose part of a secret.
func SummarizeToolArguments(toolName string, raw []byte, scrub func(string) string) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	text := scrubToolSummaryText(scrub, string(trimmed))
	value, ok := decodeToolSummaryJSON(text)
	if !ok {
		return truncateToolSummary(scrubToolSummaryText(scrub, strings.TrimSpace(text)))
	}
	summary := ""
	if isShellToolName(toolName) {
		summary = summarizeShellArguments(value)
	}
	if summary == "" {
		summary = summarizeGenericArguments(value)
	}
	return truncateToolSummary(scrubToolSummaryText(scrub, summary))
}

func decodeToolSummaryJSON(text string) (any, bool) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	return value, true
}

func isShellToolName(toolName string) bool {
	name := strings.ToLower(strings.TrimSpace(toolName))
	for _, candidate := range shellToolNames {
		if name == candidate {
			return true
		}
	}
	return false
}

func summarizeShellArguments(value any) string {
	command, cwd, ok := extractShellDetails(value, 0)
	if !ok {
		return ""
	}
	return renderShellSummary(command, cwd)
}

func extractShellDetails(value any, depth int) (string, string, bool) {
	if depth > 3 {
		return "", "", false
	}
	switch typed := value.(type) {
	case string:
		command := strings.TrimSpace(typed)
		return command, "", command != ""
	case []any:
		command := shellCommandFromArray(typed)
		return command, "", command != ""
	case map[string]any:
		return extractShellObject(typed, depth)
	default:
		return "", "", false
	}
}

func extractShellObject(object map[string]any, depth int) (string, string, bool) {
	cwd := firstSummaryString(object, shellCwdKeys...)
	if command, innerCwd, ok := firstShellField(object, depth); ok {
		return command, firstNonEmptySummary(innerCwd, cwd), true
	}
	if command, ok := programCommandSummary(object); ok {
		return command, cwd, true
	}
	if raw, ok := object["args"]; ok {
		if command, innerCwd, found := extractShellDetails(raw, depth+1); found {
			return command, firstNonEmptySummary(innerCwd, cwd), true
		}
	}
	if action, ok := object["action"]; ok {
		if command, innerCwd, found := extractShellDetails(action, depth+1); found {
			return command, firstNonEmptySummary(innerCwd, cwd), true
		}
	}
	if cwd != "" {
		return "", cwd, true
	}
	return "", "", false
}

func firstShellField(object map[string]any, depth int) (string, string, bool) {
	for _, key := range shellCommandKeys {
		raw, ok := object[key]
		if !ok {
			continue
		}
		if command, cwd, found := extractShellDetails(raw, depth+1); found {
			return command, cwd, true
		}
	}
	return "", "", false
}

func programCommandSummary(object map[string]any) (string, bool) {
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

func shellCommandFromArray(values []any) string {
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

func shellWrapperScript(parts []string) (string, bool) {
	if len(parts) < 3 || !isShellExecutable(parts[0]) || !isShellCommandFlag(parts[1]) {
		return "", false
	}
	return parts[2], true
}

func isShellExecutable(command string) bool {
	normalized := strings.ReplaceAll(strings.TrimSpace(command), "\\", "/")
	base := strings.ToLower(path.Base(normalized))
	base = strings.TrimSuffix(base, ".exe")
	switch base {
	case "sh", "bash", "zsh", "dash", "ksh", "ash", "powershell", "pwsh":
		return true
	default:
		return false
	}
}

func isShellCommandFlag(flag string) bool {
	switch strings.ToLower(strings.TrimSpace(flag)) {
	case "-c", "-lc", "--command", "-command":
		return true
	default:
		return false
	}
}

func renderShellSummary(command, cwd string) string {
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

func summarizeGenericArguments(value any) string {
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
		parts = append(parts, key+"="+summarizeArgumentScalar(object[key]))
	}
	return strings.Join(parts, ", ")
}

func summarizeArgumentScalar(value any) string {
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

func firstNonEmptySummary(primary, fallback string) string {
	if primary != "" {
		return primary
	}
	return fallback
}

func scrubToolSummaryText(scrub func(string) string, text string) string {
	if scrub == nil {
		return text
	}
	return scrub(text)
}

func truncateToolSummary(text string) string {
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
