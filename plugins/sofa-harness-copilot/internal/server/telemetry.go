package server

import (
	"encoding/json"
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
	case "view", "read", "read_file", "glob", "grep", "ls", "list_dir":
		return harnessv1.ToolCategory_TOOL_CATEGORY_READ, ""
	case "edit", "create", "write", "write_file", "multi_edit", "apply_patch", "patch":
		return harnessv1.ToolCategory_TOOL_CATEGORY_WRITE, ""
	case "bash", "sh", "shell", "powershell", "pwsh", "cmd", "run_command":
		return harnessv1.ToolCategory_TOOL_CATEGORY_EXEC, extractCommandPreview(argsBytes)
	default:
		return harnessv1.ToolCategory_TOOL_CATEGORY_UNSPECIFIED, ""
	}
}

func extractCommandPreview(argsBytes []byte) string {
	if len(argsBytes) == 0 {
		return ""
	}
	var args map[string]any
	if err := json.Unmarshal(argsBytes, &args); err != nil {
		return ""
	}
	for _, key := range []string{"command", "cmd", "script"} {
		value, ok := args[key].(string)
		if !ok || strings.TrimSpace(value) == "" {
			continue
		}
		return truncateCommandPreview(value)
	}
	return ""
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
