package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	sdk "github.com/github/copilot-sdk/go"
	"github.com/google/uuid"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

const maxCommandPreviewBytes = 4096

// maxEventFieldBytes bounds plain-text outbound SessionEvent fields at the
// TurnForwarder choke point after secrets have been scrubbed.
const maxEventFieldBytes = 8192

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

var copilotPathArgKeys = []string{"path", "file_path", "filePath", "AbsolutePath", "Path", "target_file"}

func normalizeCopilotToolName(toolName string) string {
	return strings.ToLower(strings.TrimSpace(toolName))
}

func classifyCopilotTool(toolName string, argsBytes []byte) (harnessv2.ToolCategory, string) {
	name := normalizeCopilotToolName(toolName)
	switch name {
	case "view", "read", "read_file", "glob", "grep", "ls", "list_dir",
		"view_image", "view_file_chunked", "web_fetch", "fetch", "web_search",
		"read_agent", "list_agents", "list_bash", "list_powershell",
		"read_bash", "read_powershell":
		return harnessv2.ToolCategory_TOOL_CATEGORY_READ, ""
	case "str_replace_editor":
		if args, ok := decodedToolArgs(argsBytes); ok {
			if command, ok := args["command"].(string); ok && command == "view" {
				return harnessv2.ToolCategory_TOOL_CATEGORY_READ, ""
			}
		}
		return harnessv2.ToolCategory_TOOL_CATEGORY_WRITE, ""
	case "edit", "create", "write", "write_file", "multi_edit", "apply_patch", "patch", "insert", "str_replace":
		return harnessv2.ToolCategory_TOOL_CATEGORY_WRITE, ""
	case "bash", "sh", "shell", "powershell", "pwsh", "cmd", "run_command", "local_shell":
		return harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, extractCommandPreview(argsBytes)
	case "report_progress", "update_todo", "manage_todo_list", "todo_write", "think", "ask_user", "exit_plan_mode",
		"task", "task_complete", "write_agent", "send_inbox", "context_board", "skill", "tool_search_tool",
		"report_intent", "update_steps", "task_boundary", "sql", "store_memory",
		"stop_bash", "stop_powershell":
		return harnessv2.ToolCategory_TOOL_CATEGORY_META, ""
	default:
		return harnessv2.ToolCategory_TOOL_CATEGORY_UNSPECIFIED, ""
	}
}

// copilotBuiltinTools returns the complete Copilot SDK built-in tool manifest
// used by the host TurnGate for subject extraction and read-only accounting.
func copilotBuiltinTools() []*harnessv2.BuiltinToolSpec {
	readTools := []string{
		"view", "read", "read_file", "glob", "grep", "ls", "list_dir",
		"view_image", "view_file_chunked", "web_fetch", "fetch", "web_search",
		"read_agent", "list_agents", "list_bash", "list_powershell",
		"read_bash", "read_powershell",
	}
	writeTools := []string{
		"str_replace_editor", "edit", "create", "write", "write_file",
		"multi_edit", "apply_patch", "patch", "insert", "str_replace",
	}
	execTools := []string{"bash", "sh", "shell", "powershell", "pwsh", "cmd", "run_command", "local_shell"}
	// Native Copilot tools that emit a model-visible tool call and stream
	// execution start even though they are session-scoped orchestration.
	streamMetaTools := []string{"task", "tool_search_tool", "stop_bash", "stop_powershell"}
	metaTools := []string{
		"report_progress", "update_todo", "manage_todo_list", "todo_write", "think",
		"ask_user", "exit_plan_mode", "task_complete", "write_agent", "send_inbox",
		"context_board", "skill", "report_intent", "update_steps", "task_boundary",
		"sql", "store_memory",
	}

	tools := make([]*harnessv2.BuiltinToolSpec, 0,
		len(readTools)+len(writeTools)+len(execTools)+len(streamMetaTools)+len(metaTools))
	for _, name := range readTools {
		tools = append(tools, copilotBuiltinTool(name, harnessv2.ToolCategory_TOOL_CATEGORY_READ, copilotPathArgKeys, true))
	}
	for _, name := range writeTools {
		tools = append(tools, copilotBuiltinTool(name, harnessv2.ToolCategory_TOOL_CATEGORY_WRITE, copilotPathArgKeys, true))
	}
	for _, name := range execTools {
		tools = append(tools, copilotBuiltinTool(name, harnessv2.ToolCategory_TOOL_CATEGORY_EXEC, nil, true))
	}
	for _, name := range streamMetaTools {
		tools = append(tools, copilotBuiltinTool(name, harnessv2.ToolCategory_TOOL_CATEGORY_META, nil, true))
	}
	for _, name := range metaTools {
		tools = append(tools, copilotBuiltinTool(name, harnessv2.ToolCategory_TOOL_CATEGORY_META, nil, false))
	}
	return tools
}

func copilotBuiltinTool(name string, category harnessv2.ToolCategory, pathArgKeys []string, expectsStreamStart bool) *harnessv2.BuiltinToolSpec {
	return &harnessv2.BuiltinToolSpec{
		Name:               name,
		Category:           category,
		PathArgKeys:        append([]string(nil), pathArgKeys...),
		ExpectsStreamStart: expectsStreamStart,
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
	clean := strings.ToValidUTF8(preview, "\uFFFD")
	if len(clean) <= maxCommandPreviewBytes {
		return clean
	}
	cut := maxCommandPreviewBytes
	for cut > 0 && !utf8.RuneStart(clean[cut]) {
		cut--
	}
	return clean[:cut]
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
			return int32(code), true //nolint:gosec // G115: process exit codes are small integers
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
		return int32(v), true //nolint:gosec // G115: process exit codes are small integers
	case int32:
		return v, true
	case int64:
		return int32(v), true //nolint:gosec // G115: process exit codes are small integers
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

func (t *copilotTelemetry) sessionUsageContextPressure(ev sdk.SessionEvent, isSubagent bool) *harnessv2.ContextPressure {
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

func (t *copilotTelemetry) assistantUsageContextPressure(ev sdk.SessionEvent, isSubagent bool) *harnessv2.ContextPressure {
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

func buildContextPressure(currentTokens, reportedWindow, effectiveLimit int64) *harnessv2.ContextPressure {
	pressure := &harnessv2.ContextPressure{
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

func derivedContextPressureEvent(primary *harnessv2.SessionEvent, pressure *harnessv2.ContextPressure) *harnessv2.SessionEvent {
	eventID := primary.GetEventId()
	if eventID != "" {
		eventID += ":context_pressure"
	}
	return &harnessv2.SessionEvent{
		EventId:           eventID,
		TimestampUnixNano: primary.GetTimestampUnixNano(),
		RawSdkEventJson:   primary.GetRawSdkEventJson(),
		Kind:              harnessv2.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE,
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

func pendingCompactionSessionEvent() *harnessv2.SessionEvent {
	return &harnessv2.SessionEvent{
		EventId:           "compaction-pending-" + uuid.NewString(),
		TimestampUnixNano: time.Now().UnixNano(),
		Kind:              harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED,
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

// emitSessionWarning forwards a host-side detection (for example a failed BYOK
// upstream request through the thinking proxy) to the active turn stream as a
// scrubbed SESSION_WARNING event. When no turn is active it is a no-op.
func (m *managedSession) emitSessionWarning(message string) {
	if m == nil {
		return
	}
	text := sanitizeUTF8(m.scrubber.ScrubWarning(strings.TrimSpace(message)))
	if text == "" {
		return
	}
	m.eventMu.Lock()
	defer m.eventMu.Unlock()
	turn := m.currentTurn()
	if turn == nil {
		return
	}
	_ = turn.emitEvent(&harnessv2.SessionEvent{
		EventId:           "proxy-warning-" + uuid.NewString(),
		TimestampUnixNano: time.Now().UnixNano(),
		Kind:              harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING,
		Text:              text,
	})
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

const redactedValue = "[REDACTED]"

var credentialShapePatterns = []*regexp.Regexp{
	regexp.MustCompile(`sk-ant-[A-Za-z0-9_\-]{8,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9_\-]{16,}`),
	regexp.MustCompile(`ghp_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{16,}`),
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=\-]{8,}`),
}

// secretScrubber removes registered provider and harness secrets plus
// credential-shaped tokens from tool observations before they cross the host
// boundary. A nil scrubber is a harmless pass-through.
type secretScrubber struct {
	literals []string
	// warningLiterals includes short explicitly configured credentials. They
	// are restricted to warning diagnostics so ordinary tool envelopes avoid
	// over-redacting short values while secrets never leak through warnings.
	warningLiterals []string
}

func newSecretScrubber(secrets []string) *secretScrubber {
	seen := map[string]struct{}{}
	warningSeen := map[string]struct{}{}
	for _, secret := range secrets {
		for _, candidate := range scrubLiteralCandidates(secret) {
			warningSeen[candidate] = struct{}{}
			if len(candidate) < 8 {
				continue
			}
			seen[candidate] = struct{}{}
		}
	}
	return &secretScrubber{
		literals:        sortScrubLiterals(seen),
		warningLiterals: sortScrubLiterals(warningSeen),
	}
}

func sortScrubLiterals(seen map[string]struct{}) []string {
	literals := make([]string, 0, len(seen))
	for literal := range seen {
		literals = append(literals, literal)
	}
	sort.Slice(literals, func(i, j int) bool {
		if len(literals[i]) != len(literals[j]) {
			return len(literals[i]) > len(literals[j])
		}
		return literals[i] < literals[j]
	})
	return literals
}

func scrubLiteralCandidates(secret string) []string {
	trimmed := strings.TrimSpace(secret)
	if trimmed == "" {
		return nil
	}
	base := []string{trimmed}
	if len(trimmed) > len("Bearer ") && strings.EqualFold(trimmed[:len("Bearer ")], "Bearer ") {
		if token := strings.TrimSpace(trimmed[len("Bearer "):]); token != "" {
			base = append(base, token)
		}
	}
	out := make([]string, 0, len(base)*2)
	for _, candidate := range base {
		out = append(out, candidate)
		if encoded, err := json.Marshal(candidate); err == nil && len(encoded) >= 2 {
			escaped := string(encoded[1 : len(encoded)-1])
			if escaped != candidate {
				out = append(out, escaped)
			}
		}
	}
	return out
}

func (s *secretScrubber) Scrub(text string) string {
	if s == nil || text == "" {
		return text
	}
	out := text
	for _, literal := range s.literals {
		if strings.Contains(out, literal) {
			out = strings.ReplaceAll(out, literal, redactedValue)
		}
	}
	for _, pattern := range credentialShapePatterns {
		out = pattern.ReplaceAllString(out, redactedValue)
	}
	return out
}

// ScrubWarning redacts every explicitly configured credential regardless of
// length plus credential-shaped tokens from warning diagnostics.
func (s *secretScrubber) ScrubWarning(text string) string {
	if s == nil || text == "" {
		return text
	}
	out := text
	if len(s.warningLiterals) > 0 {
		oldnew := make([]string, 0, len(s.warningLiterals)*2)
		for _, literal := range s.warningLiterals {
			oldnew = append(oldnew, literal, redactedValue)
		}
		out = strings.NewReplacer(oldnew...).Replace(out)
	}
	for _, pattern := range credentialShapePatterns {
		out = pattern.ReplaceAllString(out, redactedValue)
	}
	return out
}

func (s *secretScrubber) scrubBytes(raw []byte) []byte {
	if s == nil || len(raw) == 0 {
		return raw
	}
	return []byte(s.Scrub(string(raw)))
}

func scrubberForSession(req *harnessv2.OpenSessionRequest) *secretScrubber {
	if req == nil {
		return newSecretScrubber(nil)
	}
	secrets := make([]string, 0, len(req.GetHarnessEnv())+6)
	if provider := req.GetProvider(); provider != nil {
		secrets = append(secrets, provider.GetApiKey(), provider.GetBearerToken())
		for _, value := range provider.GetHeaders() {
			secrets = append(secrets, value)
		}
	}
	for key, value := range req.GetHarnessEnv() {
		if isSensitiveHarnessEnvKey(key) {
			secrets = append(secrets, value)
		}
	}
	return newSecretScrubber(secrets)
}

func isSensitiveHarnessEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	for _, marker := range []string{"TOKEN", "SECRET", "KEY", "PASSWORD", "PASSWD", "AUTH", "CREDENTIAL", "COOKIE", "PRIVATE"} {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return false
}

func (m *managedSession) marshalToolArgs(toolName string, args any) ([]byte, error) {
	if args == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("marshal tool args for %q: %w", toolName, err)
	}
	return m.scrubber.scrubBytes(encoded), nil
}
