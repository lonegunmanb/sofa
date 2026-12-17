package server

import (
	"bytes"
	"encoding/json"
	"math"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	sdk "github.com/github/copilot-sdk/go"
	"github.com/google/uuid"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

const maxCommandPreviewBytes = 4096

type copilotTelemetry struct {
	configuredContextWindow    int64
	configuredAutoCompactLimit int64

	mu              sync.Mutex
	activeSubagents map[string]struct{}
	sawUsageInfo    bool

	pendingCompactionCompleted atomic.Bool
}

func newCopilotTelemetry(contextWindowTokens, autoCompactTokenLimit int64) *copilotTelemetry {
	return &copilotTelemetry{
		configuredContextWindow:    contextWindowTokens,
		configuredAutoCompactLimit: autoCompactTokenLimit,
		activeSubagents:            make(map[string]struct{}),
	}
}

func classifyCopilotTool(toolName string, argsBytes []byte) (harnessv1.ToolCategory, string) {
	name := strings.ToLower(strings.TrimSpace(toolName))
	switch name {
	case "view", "read", "read_file", "glob", "grep", "ls", "list_dir",
		"view_image", "view_file_chunked", "web_fetch", "fetch", "web_search",
		"read_agent", "list_agents", "list_bash", "list_powershell":
		return harnessv1.ToolCategory_TOOL_CATEGORY_READ, ""
	case "str_replace_editor":
		if args, ok := decodedToolArgs(argsBytes); ok {
			if command, ok := args["command"].(string); ok && command == "view" {
				return harnessv1.ToolCategory_TOOL_CATEGORY_READ, ""
			}
		}
		return harnessv1.ToolCategory_TOOL_CATEGORY_WRITE, ""
	case "edit", "create", "write", "write_file", "multi_edit", "apply_patch", "patch", "insert", "str_replace":
		return harnessv1.ToolCategory_TOOL_CATEGORY_WRITE, ""
	case "bash", "sh", "shell", "powershell", "pwsh", "cmd", "run_command", "local_shell":
		return harnessv1.ToolCategory_TOOL_CATEGORY_EXEC, extractCommandPreview(argsBytes)
	default:
		return harnessv1.ToolCategory_TOOL_CATEGORY_UNSPECIFIED, ""
	}
}

func decodedToolArgs(argsBytes []byte) (map[string]any, bool) {
	value, ok := decodeJSONValue(argsBytes)
	if !ok {
		return nil, false
	}
	args, ok := value.(map[string]any)
	return args, ok
}

func decodeJSONValue(argsBytes []byte) (any, bool) {
	if len(bytes.TrimSpace(argsBytes)) == 0 {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(argsBytes))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	return value, true
}

func extractCommandPreview(argsBytes []byte) string {
	if len(argsBytes) == 0 {
		return ""
	}
	value, ok := decodeJSONValue(argsBytes)
	if !ok {
		return ""
	}
	if preview := previewFromCommandValue(value); preview != "" {
		return preview
	}
	args, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	if preview := previewFromCommandKeys(args); preview != "" {
		return preview
	}
	action, ok := args["action"].(map[string]any)
	if !ok {
		return ""
	}
	return previewFromCommandKeys(action)
}

func previewFromCommandKeys(args map[string]any) string {
	for _, key := range []string{"command", "cmd", "script"} {
		if preview := previewFromCommandValue(args[key]); preview != "" {
			return preview
		}
	}
	return ""
}

func previewFromCommandValue(value any) string {
	switch v := value.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return ""
		}
		return truncateCommandPreview(v)
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			part, ok := item.(string)
			if !ok {
				return ""
			}
			parts = append(parts, part)
		}
		return previewFromCommandParts(parts)
	case []string:
		return previewFromCommandParts(v)
	default:
		return ""
	}
}

func previewFromCommandParts(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	if script, ok := shellWrapperScript(parts); ok {
		if strings.TrimSpace(script) == "" {
			return ""
		}
		return truncateCommandPreview(script)
	}
	joined := strings.TrimSpace(strings.Join(parts, " "))
	if joined == "" {
		return ""
	}
	return truncateCommandPreview(joined)
}

func shellWrapperScript(parts []string) (string, bool) {
	if len(parts) < 3 || !isShellExecutable(parts[0]) {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(parts[1])) {
	case "-c", "-lc", "--command", "-command":
		return parts[2], true
	default:
		return "", false
	}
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

func truncateCommandPreview(preview string) string {
	if len(preview) <= maxCommandPreviewBytes {
		return preview
	}
	truncated := preview[:maxCommandPreviewBytes]
	for len(truncated) > 0 && !utf8.ValidString(truncated) {
		truncated = truncated[:len(truncated)-1]
	}
	return truncated
}

func canonicalToolArgs(args any) string {
	if args == nil {
		return ""
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return ""
	}
	return canonicalJSONString(raw)
}

func canonicalJSONString(raw []byte) string {
	value, ok := decodeJSONValue(raw)
	if !ok || value == nil {
		return ""
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	if string(encoded) == "null" {
		return ""
	}
	return string(encoded)
}

func isUnambiguouslyReadOnlyCopilotTool(toolName string) bool {
	category, _ := classifyCopilotTool(toolName, nil)
	return category == harnessv1.ToolCategory_TOOL_CATEGORY_READ
}

func extractToolExitCode(result any) (int32, bool) {
	if result == nil {
		return 0, false
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return 0, false
	}
	value, ok := decodeJSONValue(raw)
	if !ok {
		return 0, false
	}
	root, ok := value.(map[string]any)
	if !ok {
		return 0, false
	}
	if code, ok := exitCodeFromContents(root); ok {
		return code, true
	}
	return exitCodeFromTelemetry(root)
}

func exitCodeFromContents(root map[string]any) (int32, bool) {
	contents, ok := root["contents"].([]any)
	if !ok {
		return 0, false
	}
	for _, item := range contents {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if code, ok := numericExitCode(entry["exitCode"]); ok {
			return code, true
		}
	}
	return 0, false
}

func exitCodeFromTelemetry(root map[string]any) (int32, bool) {
	telemetry, ok := root["toolTelemetry"].(map[string]any)
	if !ok {
		return 0, false
	}
	metrics, ok := telemetry["metrics"].(map[string]any)
	if !ok {
		return 0, false
	}
	return numericExitCode(metrics["exit_code"])
}

func numericExitCode(value any) (int32, bool) {
	switch v := value.(type) {
	case json.Number:
		if code, err := v.Int64(); err == nil {
			return int32(code), true
		}
		if f, err := v.Float64(); err == nil && f == math.Trunc(f) {
			return int32(f), true
		}
	case float64:
		if v == math.Trunc(v) {
			return int32(v), true
		}
	case float32:
		if float64(v) == math.Trunc(float64(v)) {
			return int32(v), true
		}
	case int:
		return int32(v), true
	case int32:
		return v, true
	case int64:
		return int32(v), true
	case string:
		if code, err := strconv.ParseInt(strings.TrimSpace(v), 10, 32); err == nil {
			return int32(code), true
		}
	}
	return 0, false
}

func (t *copilotTelemetry) observeEvent(ev sdk.SessionEvent, raw []byte) bool {
	if t == nil {
		return false
	}
	t.observeSubagentLifecycle(ev)
	isSubagent := t.isSubagentUsage(ev, raw)
	if _, ok := ev.Data.(*sdk.SessionUsageInfoData); ok && !isSubagent {
		t.markUsageInfoSeen()
	}
	return isSubagent
}

func (t *copilotTelemetry) observeSubagentLifecycle(ev sdk.SessionEvent) {
	switch d := ev.Data.(type) {
	case *sdk.SubagentStartedData:
		if d != nil {
			t.addSubagent(d.ToolCallID)
		}
	case *sdk.SubagentCompletedData:
		if d != nil {
			t.removeSubagent(d.ToolCallID)
		}
	case *sdk.SubagentFailedData:
		if d != nil {
			t.removeSubagent(d.ToolCallID)
		}
	}
}

func (t *copilotTelemetry) addSubagent(toolCallID string) {
	key := strings.TrimSpace(toolCallID)
	if key == "" {
		return
	}
	t.mu.Lock()
	t.activeSubagents[key] = struct{}{}
	t.mu.Unlock()
}

func (t *copilotTelemetry) removeSubagent(toolCallID string) {
	key := strings.TrimSpace(toolCallID)
	if key == "" {
		return
	}
	t.mu.Lock()
	delete(t.activeSubagents, key)
	t.mu.Unlock()
}

func (t *copilotTelemetry) hasActiveSubagent() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.activeSubagents) > 0
}

func (t *copilotTelemetry) markUsageInfoSeen() {
	t.mu.Lock()
	t.sawUsageInfo = true
	t.mu.Unlock()
}

func (t *copilotTelemetry) usageInfoSeen() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sawUsageInfo
}

func (t *copilotTelemetry) isSubagentUsage(ev sdk.SessionEvent, raw []byte) bool {
	if isExplicitSubagentEvent(ev) {
		return true
	}
	if t.hasActiveSubagent() {
		return true
	}
	if d, ok := ev.Data.(*sdk.AssistantUsageData); ok && assistantUsageHasSubagentMarker(d) {
		return true
	}
	return rawSDKEventHasSubagentMarker(raw)
}

func assistantUsageHasSubagentMarker(d *sdk.AssistantUsageData) bool {
	if d == nil {
		return false
	}
	if d.ParentToolCallID != nil && strings.TrimSpace(*d.ParentToolCallID) != "" {
		return true
	}
	if d.Initiator != nil && strings.EqualFold(strings.TrimSpace(*d.Initiator), "sub-agent") {
		return true
	}
	return d.InteractionType != nil && strings.EqualFold(strings.TrimSpace(*d.InteractionType), "conversation-subagent")
}

type rawSDKEventMetadata struct {
	AgentID string `json:"agentId"`
	Data    struct {
		ParentToolCallID string `json:"parentToolCallId"`
		SubagentName     string `json:"subagentName"`
		Initiator        string `json:"initiator"`
		InteractionType  string `json:"interactionType"`
	} `json:"data"`
}

func rawSDKEventHasSubagentMarker(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var meta rawSDKEventMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		return false
	}
	if strings.TrimSpace(meta.AgentID) != "" {
		return true
	}
	if strings.TrimSpace(meta.Data.ParentToolCallID) != "" {
		return true
	}
	if strings.TrimSpace(meta.Data.SubagentName) != "" {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(meta.Data.Initiator), "sub-agent") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(meta.Data.InteractionType), "conversation-subagent")
}

func (t *copilotTelemetry) sessionUsageContextPressure(ev sdk.SessionEvent, isSubagent bool) *harnessv1.ContextPressure {
	if t == nil {
		return nil
	}
	d, ok := ev.Data.(*sdk.SessionUsageInfoData)
	if !ok || d == nil || isSubagent || d.CurrentTokens <= 0 {
		return nil
	}
	reportedWindow := t.configuredContextWindow
	if reportedWindow <= 0 {
		reportedWindow = d.TokenLimit
	}
	effectiveLimit := t.configuredAutoCompactLimit
	if effectiveLimit <= 0 {
		effectiveLimit = d.TokenLimit
	}
	if effectiveLimit <= 0 {
		effectiveLimit = reportedWindow
	}
	return buildContextPressure(d.CurrentTokens, reportedWindow, effectiveLimit)
}

func (t *copilotTelemetry) assistantUsageContextPressure(ev sdk.SessionEvent, isSubagent bool) *harnessv1.ContextPressure {
	if t == nil {
		return nil
	}
	d, ok := ev.Data.(*sdk.AssistantUsageData)
	if !ok || d == nil || isSubagent || t.usageInfoSeen() {
		return nil
	}
	currentTokens := int64Val(d.InputTokens) + int64Val(d.CacheReadTokens) + int64Val(d.CacheWriteTokens)
	if currentTokens <= 0 {
		return nil
	}
	reportedWindow := t.configuredContextWindow
	if reportedWindow <= 0 {
		reportedWindow = t.configuredAutoCompactLimit
	}
	effectiveLimit := t.configuredAutoCompactLimit
	if effectiveLimit <= 0 {
		effectiveLimit = t.configuredContextWindow
	}
	return buildContextPressure(currentTokens, reportedWindow, effectiveLimit)
}

func buildContextPressure(currentTokens, reportedWindow, effectiveLimit int64) *harnessv1.ContextPressure {
	pressure := &harnessv1.ContextPressure{
		CurrentContextTokens: currentTokens,
		ReportedWindowTokens: reportedWindow,
	}
	if effectiveLimit > 0 {
		pressure.Known = true
		pressure.EffectiveAutoCompactLimit = effectiveLimit
		pressure.FillRatio = float64(currentTokens) / float64(effectiveLimit)
	}
	return pressure
}

func derivedContextPressureEvent(primary *harnessv1.SessionEvent, pressure *harnessv1.ContextPressure) *harnessv1.SessionEvent {
	eventID := primary.GetEventId()
	if eventID != "" {
		eventID += ":context_pressure"
	}
	return &harnessv1.SessionEvent{
		EventId:           eventID,
		TimestampUnixNano: primary.GetTimestampUnixNano(),
		RawSdkEventJson:   primary.GetRawSdkEventJson(),
		Kind:              harnessv1.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE,
		ContextPressure:   pressure,
	}
}

func (t *copilotTelemetry) markPendingCompaction() {
	if t == nil {
		return
	}
	t.pendingCompactionCompleted.Store(true)
}

func (t *copilotTelemetry) consumePendingCompaction() bool {
	if t == nil {
		return false
	}
	return t.pendingCompactionCompleted.Swap(false)
}

func pendingCompactionSessionEvent() *harnessv1.SessionEvent {
	return &harnessv1.SessionEvent{
		EventId:           "compaction-pending-" + uuid.NewString(),
		TimestampUnixNano: time.Now().UnixNano(),
		Kind:              harnessv1.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED,
	}
}

func (m *managedSession) handleSDKEvent(ev sdk.SessionEvent) {
	if ev.Data == nil {
		return
	}
	m.eventMu.Lock()
	defer m.eventMu.Unlock()
	if turn := m.currentTurn(); turn != nil && turn.state != nil {
		turn.state.forward(ev, turn)
		return
	}
	m.observeInterTurnEvent(ev)
}

func (m *managedSession) observeInterTurnEvent(ev sdk.SessionEvent) {
	if m.telemetry == nil {
		return
	}
	if m.interTurnEventHook != nil {
		m.interTurnEventHook()
	}
	m.telemetry.observeSubagentLifecycle(ev)
	switch d := ev.Data.(type) {
	case *sdk.SessionCompactionCompleteData:
		if d != nil && !isExplicitSubagentEvent(ev) {
			m.telemetry.markPendingCompaction()
		}
	case *sdk.SessionUsageInfoData:
		if d == nil {
			return
		}
		raw, err := json.Marshal(ev)
		if err != nil {
			raw = nil
		}
		if !m.telemetry.isSubagentUsage(ev, raw) {
			m.telemetry.markUsageInfoSeen()
		}
	}
}

func isExplicitSubagentEvent(ev sdk.SessionEvent) bool {
	return ev.AgentID != nil && strings.TrimSpace(*ev.AgentID) != ""
}

func isSubagentToolEvent(ev sdk.SessionEvent) bool {
	if isExplicitSubagentEvent(ev) {
		return true
	}
	switch d := ev.Data.(type) {
	case *sdk.ToolExecutionStartData:
		return d != nil && hasNonEmptyStringPointer(d.ParentToolCallID)
	case *sdk.ToolExecutionCompleteData:
		return d != nil && hasNonEmptyStringPointer(d.ParentToolCallID)
	default:
		return false
	}
}

func hasNonEmptyStringPointer(value *string) bool {
	return value != nil && strings.TrimSpace(*value) != ""
}
