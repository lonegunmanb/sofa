package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

const (
	maxToolTextBytes     = 4096
	maxArgumentTextBytes = 2048
	maxCommandJSONBytes  = 8192
)

type commandDetails struct {
	normalized any
	display    string
	cwd        string
}

type fileChangeEntry struct {
	path string
	kind string
}

// scrubberForSession registers the provider and harness credentials the plugin
// already owns so they can never reappear in command arguments or output.
func scrubberForSession(req *harnessv1.OpenSessionRequest, auth authResolution) *secretScrubber {
	secrets := make([]string, 0, len(auth.ExtraEnv)+4)
	for _, value := range auth.ExtraEnv {
		secrets = append(secrets, value)
	}
	if provider := req.GetProvider(); provider != nil {
		secrets = append(secrets, provider.GetApiKey(), provider.GetBearerToken())
	}
	for key, value := range req.GetHarnessEnv() {
		upper := strings.ToUpper(strings.TrimSpace(key))
		if isScrubbedEnvKey(upper) || strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") || strings.Contains(upper, "KEY") || strings.Contains(upper, "AUTH") {
			secrets = append(secrets, value)
		}
	}
	return newSecretScrubber(secrets)
}

// commandExecutionObservability parses every command shape codex has emitted
// and returns a normalized argument snapshot plus the readable row text.
func commandExecutionObservability(item appserver.ThreadItem) ([]byte, string) {
	details := commandDetails{}
	if len(item.Command) > 0 {
		details = parseCommandJSON(item.Command)
	} else if len(item.Arguments) > 0 {
		details = parseCommandJSON(item.Arguments)
	}
	if details.cwd == "" {
		details.cwd = strings.TrimSpace(item.Cwd)
	}

	out := map[string]any{}
	if details.normalized != nil {
		out["command"] = details.normalized
	}
	if details.cwd != "" {
		out["cwd"] = details.cwd
	}
	var args []byte
	switch {
	case len(out) > 0:
		if encoded, err := json.Marshal(out); err == nil {
			args = encoded
		}
	case len(item.Arguments) > 0:
		args = item.Arguments
	case len(item.Command) > 0:
		args = item.Command
	}

	display := strings.TrimSpace(details.display)
	if display == "" {
		display = strings.TrimSpace(item.Text)
	}
	return args, renderCommandText(display, details.cwd)
}

func parseCommandJSON(raw json.RawMessage) commandDetails {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return commandDetails{display: strings.TrimSpace(string(raw))}
	}
	return parseCommandValue(value)
}

func parseCommandValue(value any) commandDetails {
	switch typed := value.(type) {
	case string:
		trimmed := strings.TrimSpace(typed)
		return commandDetails{normalized: trimmed, display: trimmed}
	case []any:
		parts := make([]any, 0, len(typed))
		words := make([]string, 0, len(typed))
		for _, entry := range typed {
			word := scalarString(entry)
			parts = append(parts, word)
			words = append(words, word)
		}
		return commandDetails{normalized: parts, display: shellJoin(words)}
	case map[string]any:
		cwd := firstString(typed, "cwd", "workdir", "workingDirectory", "working_directory", "dir")
		for _, key := range []string{"command", "cmd", "argv", "program", "executable", "args"} {
			raw, ok := typed[key]
			if !ok {
				continue
			}
			details := parseCommandValue(raw)
			if key == "program" || key == "executable" {
				if args, ok := typed["args"].([]any); ok {
					words := make([]string, 0, len(args)+1)
					parts := make([]any, 0, len(args)+1)
					program := scalarString(raw)
					words = append(words, program)
					parts = append(parts, program)
					for _, arg := range args {
						word := scalarString(arg)
						words = append(words, word)
						parts = append(parts, word)
					}
					details = commandDetails{normalized: parts, display: shellJoin(words)}
				}
			}
			if details.cwd == "" {
				details.cwd = cwd
			}
			return details
		}
		return commandDetails{cwd: cwd, display: compactJSON(typed)}
	case nil:
		return commandDetails{}
	default:
		return commandDetails{normalized: typed, display: scalarString(typed)}
	}
}

func renderCommandText(command, cwd string) string {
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
			builder.WriteString(" ")
		}
		builder.WriteString("(cwd: ")
		builder.WriteString(cwd)
		builder.WriteString(")")
	}
	return truncate(builder.String(), maxToolTextBytes)
}

// fileChangeObservability parses codex's changes shapes and returns a stable
// path/kind summary for both lifecycle rows.
func fileChangeObservability(item appserver.ThreadItem) ([]byte, string) {
	entries := parseFileChanges(item.Changes)
	summary := summarizeFileChanges(entries)
	args := item.Arguments
	if len(args) == 0 && len(item.Changes) > 0 {
		args = item.Changes
	}
	if summary == "" {
		summary = strings.TrimSpace(item.Text)
	}
	if summary == "" {
		return args, "apply_patch"
	}
	return args, truncate("apply_patch: "+summary, maxToolTextBytes)
}

func parseFileChanges(raw json.RawMessage) []fileChangeEntry {
	if len(raw) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil
	}
	return parseFileChangeValue(value)
}

func parseFileChangeValue(value any) []fileChangeEntry {
	switch typed := value.(type) {
	case []any:
		entries := make([]fileChangeEntry, 0, len(typed))
		for _, item := range typed {
			entry := parseFileChangeEntry(item)
			if entry.path != "" {
				entries = append(entries, entry)
			}
		}
		return entries
	case map[string]any:
		if nested, ok := typed["changes"]; ok {
			return parseFileChangeValue(nested)
		}
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		entries := make([]fileChangeEntry, 0, len(keys))
		for _, path := range keys {
			entries = append(entries, fileChangeEntry{path: path, kind: changeKind(typed[path])})
		}
		return entries
	case string:
		if strings.TrimSpace(typed) == "" {
			return nil
		}
		return []fileChangeEntry{{path: strings.TrimSpace(typed)}}
	default:
		return nil
	}
}

func parseFileChangeEntry(value any) fileChangeEntry {
	switch typed := value.(type) {
	case string:
		return fileChangeEntry{path: strings.TrimSpace(typed)}
	case map[string]any:
		path := firstString(typed, "path", "file", "filePath", "file_path", "filename", "name")
		kind := ""
		for _, key := range []string{"kind", "operation", "op", "change", "changeKind", "change_kind"} {
			if parsed := changeKind(typed[key]); parsed != "" {
				kind = parsed
				break
			}
		}
		if path == "" {
			if change, ok := typed["change"].(map[string]any); ok {
				if nestedPath := firstString(change, "path", "file", "filePath", "file_path", "filename", "name"); nestedPath != "" {
					path = nestedPath
				}
			}
		}
		return fileChangeEntry{path: path, kind: kind}
	default:
		return fileChangeEntry{}
	}
}

func changeKind(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case map[string]any:
		return firstString(typed, "type", "kind", "operation", "op", "change", "changeKind", "change_kind")
	default:
		return ""
	}
}

func summarizeFileChanges(entries []fileChangeEntry) string {
	if len(entries) == 0 {
		return ""
	}
	parts := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.kind == "" {
			parts = append(parts, entry.path)
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", entry.path, entry.kind))
	}
	return strings.Join(parts, ", ")
}

// mcpArgumentsSummary renders a bounded, stable, scrubbed argument summary.
func mcpArgumentsSummary(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return truncate(strings.TrimSpace(string(raw)), maxArgumentTextBytes)
	}
	summary := summarizeJSONValue(value)
	return truncate(summary, maxArgumentTextBytes)
}

func summarizeJSONValue(value any) string {
	object, ok := value.(map[string]any)
	if !ok {
		return compactJSON(value)
	}
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+summarizeJSONScalar(object[key]))
	}
	return strings.Join(parts, ", ")
}

func summarizeJSONScalar(value any) string {
	switch typed := value.(type) {
	case string:
		return strconv.Quote(typed)
	case nil:
		return "null"
	case map[string]any, []any:
		return compactJSON(typed)
	default:
		return fmt.Sprint(typed)
	}
}

func scalarString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case nil:
		return ""
	default:
		return fmt.Sprint(typed)
	}
}

func firstString(object map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := object[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func compactJSON(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return truncate(string(encoded), maxCommandJSONBytes)
}

func shellJoin(words []string) string {
	parts := make([]string, 0, len(words))
	for _, word := range words {
		parts = append(parts, shellQuote(word))
	}
	return strings.Join(parts, " ")
}

func shellQuote(word string) string {
	if word == "" {
		return "''"
	}
	safe := true
	for _, r := range word {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("_@%+=:,./-", r):
		default:
			safe = false
		}
		if !safe {
			break
		}
	}
	if safe {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

func commandExitCode(item appserver.ThreadItem) *int {
	if item.ExitCode != nil {
		code := *item.ExitCode
		return &code
	}
	return exitCodeFromOutput(item.Output)
}

func exitCodeFromOutput(raw json.RawMessage) *int {
	if len(raw) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	for _, key := range []string{"exitCode", "exit_code"} {
		if code, ok := intFromJSON(object[key]); ok {
			return &code
		}
	}
	return nil
}

func aggregatedToolOutput(item appserver.ThreadItem) string {
	if item.AggregatedOutput != nil && *item.AggregatedOutput != "" {
		return *item.AggregatedOutput
	}
	return aggregatedOutputFromRaw(item.Output)
}

func aggregatedOutputFromRaw(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return typed
	case map[string]any:
		parts := make([]string, 0, 3)
		for _, key := range []string{"aggregatedOutput", "aggregated_output", "output", "stdout", "text", "stderr"} {
			if text, ok := typed[key].(string); ok && text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func intFromJSON(value any) (int, bool) {
	switch typed := value.(type) {
	case json.Number:
		parsed, err := typed.Int64()
		return int(parsed), err == nil
	case float64:
		return int(typed), true
	case int:
		return typed, true
	default:
		return 0, false
	}
}

func toolFailure(item appserver.ThreadItem) (bool, string) {
	if code := commandExitCode(item); code != nil && *code != 0 {
		return true, fmt.Sprintf("exit code %d", *code)
	}
	if message := toolErrorMessage(item); message != "" {
		return true, message
	}
	if unsuccessfulToolStatus(item.Status) {
		return true, "tool execution " + item.Status
	}
	return false, ""
}

func toolErrorMessage(item appserver.ThreadItem) string {
	if message := strings.TrimSpace(item.ErrMsg); message != "" {
		return truncate(message, maxToolTextBytes)
	}
	if len(item.Error) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(item.Error, &text); err == nil {
		return truncate(strings.TrimSpace(text), maxToolTextBytes)
	}
	var object map[string]any
	if err := json.Unmarshal(item.Error, &object); err == nil {
		return truncate(strings.TrimSpace(firstString(object, "message", "error", "detail")), maxToolTextBytes)
	}
	return truncate(strings.TrimSpace(string(item.Error)), maxToolTextBytes)
}

func completionResultJSON(item appserver.ThreadItem) []byte {
	if len(item.Output) > 0 {
		return item.Output
	}
	result := map[string]any{}
	if item.Status != "" {
		result["status"] = item.Status
	}
	if code := commandExitCode(item); code != nil {
		result["exitCode"] = *code
	}
	if aggregate := aggregatedToolOutput(item); aggregate != "" {
		result["aggregatedOutput"] = aggregate
	}
	if message := toolErrorMessage(item); message != "" {
		result["error"] = message
	}
	if len(result) == 0 {
		return nil
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil
	}
	return encoded
}

func (s *session) toolNameFor(itemID, fallback string) string {
	if itemID != "" {
		s.stateMu.Lock()
		name := s.toolNames[itemID]
		s.stateMu.Unlock()
		if name != "" {
			return name
		}
	}
	return fallback
}

func (s *session) markToolOutputStreamed(itemID string) {
	if itemID == "" {
		return
	}
	s.stateMu.Lock()
	if s.toolOutputStreamed == nil {
		s.toolOutputStreamed = map[string]bool{}
	}
	s.toolOutputStreamed[itemID] = true
	s.stateMu.Unlock()
}

func (s *session) toolOutputWasStreamed(itemID string) bool {
	if itemID == "" {
		return false
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.toolOutputStreamed[itemID]
}

func outputDeltaToolName(method string) string {
	switch method {
	case "item/commandExecution/outputDelta", "execCommandOutputDelta":
		return "shell"
	case "item/fileChange/outputDelta", "applyPatchOutputDelta":
		return "apply_patch"
	default:
		return ""
	}
}
