package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
)

const (
	// DefaultFactLedgerMaxBytes is the hard UTF-8-safe ceiling for a rendered physical fact snapshot.
	DefaultFactLedgerMaxBytes = 6 * 1024

	maxFactLedgerRecentActions    = 3
	maxFactLedgerTrackedReadItems = 24
	maxFactLedgerCommandPreview   = 120
)

var factPathKeys = []string{
	"path", "file_path", "filePath", "TargetFile",
	"notebook_path", "AbsolutePath", "DirectoryPath", "SearchPath", "CodeFile",
}

// FactActionRecord describes one recent write or verification action and its observed outcome.
type FactActionRecord struct {
	Summary     string
	HasExitCode bool
	ExitCode    int32
	Succeeded   bool
	trackedID   uint64
}

// FactReadEntry describes a read performed at the current workspace snapshot. Modified is set
// as soon as the target is written or appears changed in a new workspace snapshot.
type FactReadEntry struct {
	Target       string
	RangeOrQuery string
	Modified     bool
}

// ExecutionFactLedger is a workflow-agnostic physical execution fact ledger. Its zero value is
// ready to use, and all exported methods are safe for concurrent use.
type ExecutionFactLedger struct {
	mu           sync.Mutex
	actions      []FactActionRecord
	reads        []FactReadEntry
	changedFiles []string
	lastDigest   string
	nextActionID uint64
}

// NewExecutionFactLedger constructs an empty physical execution fact ledger.
func NewExecutionFactLedger() *ExecutionFactLedger {
	return &ExecutionFactLedger{}
}

// RecordRead records a file/range read or normalized shell read command. Identical
// (Target, RangeOrQuery) entries are refreshed and moved to the LRU tail. Re-reading a modified
// range clears only that range's Modified flag; unread ranges of the same file stay invalidated.
func (l *ExecutionFactLedger) RecordRead(toolName string, argsJSON []byte, commandPreview string) {
	entry, ok := buildFactReadEntry(toolName, argsJSON, commandPreview)
	if !ok {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recordReadLocked(entry)
}

func (l *ExecutionFactLedger) recordStaleRead(toolName string, argsJSON []byte, commandPreview string) {
	entry, ok := buildFactReadEntry(toolName, argsJSON, commandPreview)
	if !ok {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.reads {
		if l.reads[i].Target == entry.Target && l.reads[i].RangeOrQuery == entry.RangeOrQuery && !l.reads[i].Modified {
			return
		}
	}
	entry.Modified = true
	l.recordReadLocked(entry)
}

// RecordAction records the latest write or verification action. Only write tool calls and
// verifier shell commands are retained, bounded to the latest three entries.
func (l *ExecutionFactLedger) RecordAction(
	cat runtime.ToolCategory,
	toolName string,
	argsJSON []byte,
	commandPreview string,
	succeeded bool,
	hasExit bool,
	exitCode int32,
) {
	isWrite, isVerifier := classifyFactAction(cat, commandPreview)
	if !isWrite && !isVerifier {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.appendActionLocked(isWrite, toolName, argsJSON, commandPreview, succeeded, hasExit, exitCode, 0)
}

func (l *ExecutionFactLedger) recordTrackedAction(
	cat runtime.ToolCategory,
	toolName string,
	argsJSON []byte,
	commandPreview string,
	succeeded bool,
	hasExit bool,
	exitCode int32,
) uint64 {
	isWrite, isVerifier := classifyFactAction(cat, commandPreview)
	if !isWrite && !isVerifier {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nextActionID++
	id := l.nextActionID
	l.appendActionLocked(isWrite, toolName, argsJSON, commandPreview, succeeded, hasExit, exitCode, id)
	return id
}

func (l *ExecutionFactLedger) reconcileTrackedAction(id uint64, succeeded, hasExit bool, exitCode int32) {
	if id == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.actions {
		if l.actions[i].trackedID != id {
			continue
		}
		l.actions[i].Succeeded = succeeded
		l.actions[i].HasExitCode = hasExit
		l.actions[i].ExitCode = exitCode
		return
	}
}

func classifyFactAction(cat runtime.ToolCategory, commandPreview string) (bool, bool) {
	isWrite := cat == runtime.ToolCategoryWrite
	isVerifier := !isWrite && ClassifyShellCommand(commandPreview) == ShellCommandVerifier
	return isWrite, isVerifier
}

func (l *ExecutionFactLedger) appendActionLocked(
	isWrite bool,
	toolName string,
	argsJSON []byte,
	commandPreview string,
	succeeded, hasExit bool,
	exitCode int32,
	trackedID uint64,
) {
	target := ""
	if isWrite {
		target = extractJSONPath(argsJSON)
	}
	record := FactActionRecord{
		Summary:     formatFactActionSummary(isWrite, target, toolName, commandPreview),
		HasExitCode: hasExit,
		ExitCode:    exitCode,
		Succeeded:   succeeded,
		trackedID:   trackedID,
	}
	if isWrite && target != "" {
		l.markReadsModifiedLocked(target)
	}
	l.actions = append(l.actions, record)
	if len(l.actions) > maxFactLedgerRecentActions {
		l.actions = append([]FactActionRecord(nil), l.actions[len(l.actions)-maxFactLedgerRecentActions:]...)
	}
}

// ObserveSnapshot updates the current changed-file list and invalidates reads whose targets
// may have changed between snapshots. Because the digest is aggregate and the changed-path list
// cannot distinguish a newly added path from another edit to a retained dirty path, every path in
// the previous or current changed set is conservatively invalidated whenever the digest changes.
func (l *ExecutionFactLedger) ObserveSnapshot(prevChanged []string, snap WorkspaceSnapshot) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.changedFiles = slices.Clone(snap.ChangedFiles)
	if snap.Digest == "" || l.lastDigest == "" {
		if snap.Digest != "" {
			l.lastDigest = snap.Digest
		}
		return
	}
	if snap.Digest == l.lastDigest {
		return
	}
	l.markSnapshotChangesLocked(prevChanged, snap.ChangedFiles)
	l.lastDigest = snap.Digest
}

// FormatSnapshot renders the physical execution fact snapshot within the 6 KiB UTF-8-safe cap.
func (l *ExecutionFactLedger) FormatSnapshot() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var b strings.Builder
	b.WriteString("## Physical Execution Fact Snapshot\n")
	b.WriteString("Workspace Dirty/Artifact Files: ")
	if len(l.changedFiles) == 0 {
		b.WriteString("clean (no uncommitted changes)\n")
	} else {
		b.WriteString(strings.Join(l.changedFiles, ", "))
		b.WriteString("\n")
	}
	writeFactActions(&b, l.actions)
	writeFactReads(&b, l.reads)
	return truncateUTF8(b.String(), DefaultFactLedgerMaxBytes)
}

func buildFactReadEntry(toolName string, argsJSON []byte, commandPreview string) (FactReadEntry, bool) {
	if target, rng, ok := extractJSONReadTarget(argsJSON); ok {
		return FactReadEntry{Target: target, RangeOrQuery: rng}, true
	}
	if target, rng, ok := extractShellReadTarget(commandPreview); ok {
		return FactReadEntry{Target: target, RangeOrQuery: rng}, true
	}
	fallback := normalizeFactCommand(commandPreview)
	if fallback == "" {
		fallback = normalizeFactCommand(toolName)
	}
	if fallback == "" {
		return FactReadEntry{}, false
	}
	return FactReadEntry{Target: truncateUTF8(fallback, maxFactLedgerCommandPreview)}, true
}

func (l *ExecutionFactLedger) recordReadLocked(entry FactReadEntry) {
	if strings.TrimSpace(entry.Target) == "" {
		return
	}
	for i := range l.reads {
		if l.reads[i].Target == entry.Target && l.reads[i].RangeOrQuery == entry.RangeOrQuery {
			l.reads = slices.Delete(l.reads, i, i+1)
			break
		}
	}
	l.reads = append(l.reads, entry)
	if len(l.reads) > maxFactLedgerTrackedReadItems {
		l.reads = append([]FactReadEntry(nil), l.reads[len(l.reads)-maxFactLedgerTrackedReadItems:]...)
	}
}

func (l *ExecutionFactLedger) markReadsModifiedLocked(target string) {
	for i := range l.reads {
		if factPathsMatch(l.reads[i].Target, target) {
			l.reads[i].Modified = true
		}
	}
}

func (l *ExecutionFactLedger) markSnapshotChangesLocked(prevChanged, current []string) {
	for _, path := range prevChanged {
		l.markReadsModifiedLocked(path)
	}
	for _, path := range current {
		l.markReadsModifiedLocked(path)
	}
}

func writeFactActions(b *strings.Builder, actions []FactActionRecord) {
	b.WriteString("Recent Write & Verification Actions (latest 3):\n")
	if len(actions) == 0 {
		b.WriteString("- none\n")
		return
	}
	for _, action := range actions {
		b.WriteString("- ")
		b.WriteString(action.Summary)
		b.WriteString(" ")
		b.WriteString(formatFactActionStatus(action))
		b.WriteString("\n")
	}
}

func formatFactActionStatus(action FactActionRecord) string {
	if action.HasExitCode {
		if action.Succeeded {
			return fmt.Sprintf("exit=%d", action.ExitCode)
		}
		return fmt.Sprintf("exit=%d (failed)", action.ExitCode)
	}
	if action.Succeeded {
		return "succeeded"
	}
	return "failed"
}

func writeFactReads(b *strings.Builder, reads []FactReadEntry) {
	b.WriteString("Files Read At Current Snapshot (no need to re-read unchanged entries):\n")
	modified := collectModifiedReadTargets(reads)
	if len(modified) > 0 {
		b.WriteString("[MODIFIED SINCE LAST READ — re-read target lines before patching]: ")
		b.WriteString(strings.Join(modified, ", "))
		b.WriteString("\n")
	}
	listed := 0
	for i := len(reads) - 1; i >= 0; i-- {
		if reads[i].Modified {
			continue
		}
		b.WriteString("- ")
		b.WriteString(formatFactReadEntry(reads[i]))
		b.WriteString("\n")
		listed++
	}
	if listed == 0 && len(modified) == 0 {
		b.WriteString("- none\n")
	}
}

func collectModifiedReadTargets(reads []FactReadEntry) []string {
	modified := make([]string, 0)
	seen := make(map[string]struct{})
	for i := len(reads) - 1; i >= 0; i-- {
		if !reads[i].Modified {
			continue
		}
		normalized := normalizeFactPath(reads[i].Target)
		if _, exists := seen[normalized]; exists {
			continue
		}
		seen[normalized] = struct{}{}
		modified = append(modified, reads[i].Target)
	}
	return modified
}

func formatFactReadEntry(entry FactReadEntry) string {
	target := strings.TrimSpace(entry.Target)
	rng := strings.TrimSpace(entry.RangeOrQuery)
	if rng == "" {
		return target
	}
	if isReadableRangeLabel(rng) {
		return target + " (" + rng + ")"
	}
	return target + " [" + rng + "]"
}

func isReadableRangeLabel(rng string) bool {
	for _, prefix := range []string{"lines ", "line ", "from line ", "to line ", "first ", "through "} {
		if strings.HasPrefix(rng, prefix) {
			return true
		}
	}
	return false
}

func formatFactActionSummary(isWrite bool, target, toolName, commandPreview string) string {
	if isWrite {
		label := strings.TrimSpace(toolName)
		if label == "" {
			label = "Write"
		}
		if target == "" {
			return "WRITE " + label
		}
		return "WRITE " + label + " " + target
	}
	return "EXEC " + truncateUTF8(normalizeFactCommand(commandPreview), maxFactLedgerCommandPreview)
}

func extractJSONReadTarget(argsJSON []byte) (string, string, bool) {
	fields := decodeLedgerJSONObject(argsJSON)
	target := firstJSONString(fields, factPathKeys...)
	if target == "" {
		return "", "", false
	}
	return target, extractJSONLineRange(fields), true
}

func extractJSONPath(argsJSON []byte) string {
	return firstJSONString(decodeLedgerJSONObject(argsJSON), factPathKeys...)
}

func decodeLedgerJSONObject(raw []byte) map[string]any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var out map[string]any
	if err := decoder.Decode(&out); err != nil {
		return nil
	}
	return out
}

func firstJSONString(fields map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := lookupJSONField(fields, key); ok {
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				return strings.TrimSpace(text)
			}
		}
	}
	return ""
}

func lookupJSONField(fields map[string]any, key string) (any, bool) {
	if value, ok := fields[key]; ok {
		return value, true
	}
	for _, fieldKey := range slices.Sorted(maps.Keys(fields)) {
		if strings.EqualFold(fieldKey, key) {
			return fields[fieldKey], true
		}
	}
	return nil, false
}

func extractJSONLineRange(fields map[string]any) string {
	if start, ok := firstJSONInt(fields, "start_line", "StartLine", "line_start"); ok {
		if end, endOK := firstJSONInt(fields, "end_line", "EndLine", "line_end"); endOK {
			return fmt.Sprintf("lines %d-%d", start, end)
		}
		return fmt.Sprintf("from line %d", start)
	}
	if end, ok := firstJSONInt(fields, "end_line", "EndLine", "line_end"); ok {
		return fmt.Sprintf("to line %d", end)
	}
	offset, hasOffset := firstJSONInt(fields, "offset", "Offset")
	limit, hasLimit := firstJSONInt(fields, "limit", "Limit")
	if hasOffset && hasLimit && limit > 0 {
		return fmt.Sprintf("lines %d-%d", offset, offset+limit-1)
	}
	if hasOffset {
		return fmt.Sprintf("from line %d", offset)
	}
	if hasLimit && limit > 0 {
		return fmt.Sprintf("first %d lines", limit)
	}
	return ""
}

func firstJSONInt(fields map[string]any, keys ...string) (int, bool) {
	for _, key := range keys {
		value, ok := lookupJSONField(fields, key)
		if !ok {
			continue
		}
		if number, ok := jsonValueAsInt(value); ok {
			return number, true
		}
	}
	return 0, false
}

func jsonValueAsInt(value any) (int, bool) {
	switch typed := value.(type) {
	case json.Number:
		n, err := typed.Int64()
		return int(n), err == nil
	case float64:
		return int(typed), true
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(typed))
		return n, err == nil
	default:
		return 0, false
	}
}

func extractShellReadTarget(commandPreview string) (string, string, bool) {
	for _, segment := range splitShellSegments(commandPreview) {
		trimmed := strings.TrimSpace(segment)
		if trimmed == "" {
			continue
		}
		words := stripLeadingEnvWords(parseShellWords(trimmed))
		if len(words) == 0 {
			continue
		}
		values := wordValues(words)
		cmd := strings.ToLower(commandBaseName(values[0]))
		if target, rng, ok := extractKnownShellRead(cmd, values[1:], trimmed); ok {
			return target, rng, true
		}
	}
	normalized := normalizeFactCommand(commandPreview)
	if normalized == "" {
		return "", "", false
	}
	return truncateUTF8(normalized, maxFactLedgerCommandPreview), "", true
}

func extractKnownShellRead(cmd string, args []string, canonicalSegment string) (string, string, bool) {
	switch cmd {
	case "sed":
		return extractSedRead(args, canonicalSegment)
	case "head", "tail", "cat", "nl":
		target := lastShellPathArg(args)
		if target == "" {
			return "", "", false
		}
		return target, canonicalShellSegment(canonicalSegment), true
	case "go":
		if len(args) > 0 && strings.EqualFold(args[0], "doc") {
			normalized := normalizeFactCommand(canonicalSegment)
			return truncateUTF8(normalized, maxFactLedgerCommandPreview), "", true
		}
	}
	return "", "", false
}

func extractSedRead(args []string, canonicalSegment string) (string, string, bool) {
	if len(args) == 0 {
		return "", "", false
	}
	hasQuiet := false
	positional := make([]string, 0, 2)
	for _, arg := range args {
		if arg == "-n" || arg == "--quiet" || arg == "--silent" {
			hasQuiet = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		positional = append(positional, arg)
	}
	if !hasQuiet || len(positional) < 2 {
		return "", "", false
	}
	target := positional[1]
	rng := parseSedRange(positional[0])
	if rng == "" {
		rng = canonicalShellSegment(canonicalSegment)
	}
	return target, rng, true
}

func parseSedRange(script string) string {
	cleaned := strings.TrimSpace(script)
	cleaned = strings.TrimSuffix(cleaned, "p")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return ""
	}
	if startText, endText, ok := strings.Cut(cleaned, ","); ok {
		start, startErr := strconv.Atoi(strings.TrimSpace(startText))
		end, endErr := strconv.Atoi(strings.TrimSpace(endText))
		if startErr == nil && endErr == nil {
			return fmt.Sprintf("lines %d-%d", start, end)
		}
		return ""
	}
	if line, err := strconv.Atoi(cleaned); err == nil {
		return fmt.Sprintf("line %d", line)
	}
	return ""
}

func lastShellPathArg(args []string) string {
	target := ""
	expectNumeric := false
	for _, arg := range args {
		if arg == "" {
			continue
		}
		if expectNumeric {
			expectNumeric = false
			if _, err := strconv.Atoi(arg); err == nil {
				continue
			}
		}
		if arg == "-n" || arg == "-c" {
			expectNumeric = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		target = arg
	}
	return target
}

func canonicalShellSegment(segment string) string {
	if canonical := canonicalizeShellCommand(segment); canonical != "" {
		return canonical
	}
	return normalizeFactCommand(segment)
}

func normalizeFactCommand(raw string) string {
	return strings.Join(strings.Fields(strings.ToValidUTF8(raw, " ")), " ")
}

func normalizeFactPath(raw string) string {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.ReplaceAll(cleaned, "\\", "/")
	for strings.HasPrefix(cleaned, "./") {
		cleaned = strings.TrimPrefix(cleaned, "./")
	}
	cleaned = strings.TrimPrefix(cleaned, "/")
	return cleaned
}

func factPathsMatch(a, b string) bool {
	left := normalizeFactPath(a)
	right := normalizeFactPath(b)
	if left == "" || right == "" {
		return false
	}
	if left == right {
		return true
	}
	return strings.HasSuffix(left, "/"+right) || strings.HasSuffix(right, "/"+left)
}
