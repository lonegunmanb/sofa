package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/worker/daemon"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	nodeLogPrimaryBudgetBytes   = 16 << 20
	nodeLogMetadataBudgetBytes  = 1 << 20
	nodeLogReasoningBudgetBytes = 4 << 20
	logTruncationMarkerKind     = "log_truncated"
)

// nodeLogArchiveRecord mirrors the JSONL node log event schema read by the
// server from BlobStore shards.
type nodeLogArchiveRecord struct {
	Timestamp   time.Time                  `json:"timestamp"`
	RunID       string                     `json:"run_id"`
	NodeAddr    string                     `json:"node_addr"`
	Epoch       uint64                     `json:"epoch"`
	ProcessID   string                     `json:"process_id"`
	EventID     string                     `json:"event_id,omitempty"`
	Kind        string                     `json:"kind"`
	ToolCallID  string                     `json:"tool_call_id,omitempty"`
	ToolName    string                     `json:"tool_name,omitempty"`
	Text        string                     `json:"text,omitempty"`
	Error       string                     `json:"error,omitempty"`
	Usage       *harnessruntime.TokenUsage `json:"usage,omitempty"`
	SessionRole string                     `json:"session_role,omitempty"`
	Round       int                        `json:"round,omitempty"`
	SessionID   string                     `json:"session_id,omitempty"`
	Model       string                     `json:"model,omitempty"`
}

type nodeLogArchivePayload struct {
	EventID     string                     `json:"event_id"`
	Kind        string                     `json:"kind"`
	ToolCallID  string                     `json:"tool_call_id"`
	ToolName    string                     `json:"tool_name"`
	Text        string                     `json:"text"`
	Result      json.RawMessage            `json:"result"`
	Error       string                     `json:"error"`
	Usage       *harnessruntime.TokenUsage `json:"usage"`
	SessionRole string                     `json:"session_role"`
	Round       int                        `json:"round"`
	SessionID   string                     `json:"session_id"`
	Model       string                     `json:"model"`
}

type nodeLogArchiveSink struct {
	mu               sync.Mutex
	store            blob.Store
	key              string
	processID        string
	runID            string
	nodeAddr         string
	epoch            uint64
	clock            func() time.Time
	records          []nodeLogArchiveRecord
	lastByKind       map[string]int
	closed           bool
	primaryBytes     int
	metadataBytes    int
	reasoningBytes   int
	suppressed       int
	truncationMarked bool
	archiveErr       error
}

func newNodeLogArchiveSink(store blob.Store, clock func() time.Time, processID, runID, nodeAddr string, epoch uint64) *nodeLogArchiveSink {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &nodeLogArchiveSink{
		store:     store,
		key:       nodeLogBlobKey(runID, nodeAddr, epoch),
		processID: processID,
		runID:     runID,
		nodeAddr:  nodeAddr,
		epoch:     epoch,
		clock:     clock,
	}
}

func (s *nodeLogArchiveSink) Emit(_ context.Context, event executor.Event) error {
	if s == nil || s.store == nil {
		return nil
	}
	eventType := strings.TrimSpace(event.Type)
	if !strings.HasPrefix(eventType, "harness.") && eventType != QCVerdictSummaryKind && eventType != ReviseTriageResultKind {
		return nil
	}
	record, tail, ok := s.recordForEvent(event)
	if !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if tail {
		s.mergeStreamTailLocked(eventType, record.Text)
		return nil
	}
	s.appendRecordLocked(record)
	return nil
}

func (s *nodeLogArchiveSink) appendRecordLocked(record nodeLogArchiveRecord) {
	cost := estimatedRecordBytes(record)
	structural := isStructuralLogRecord(record)
	if isReasoningLogRecord(record) && record.Text != "" {
		if s.reasoningBytes+cost > nodeLogReasoningBudgetBytes {
			if record.Usage != nil {
				usageOnly := record
				usageOnly.Text = ""
				s.appendStructuralLocked(usageOnly, estimatedRecordBytes(usageOnly))
			}
			s.markSuppressedLocked(record)
			return
		}
		s.reasoningBytes += cost
	}
	if structural {
		s.appendStructuralLocked(record, cost)
		return
	}
	if s.primaryBytes+cost > nodeLogPrimaryBudgetBytes {
		s.markSuppressedLocked(record)
		return
	}
	s.primaryBytes += cost
	s.storeRecordLocked(record)
}

func (s *nodeLogArchiveSink) appendStructuralLocked(record nodeLogArchiveRecord, cost int) {
	if s.metadataBytes+cost > nodeLogMetadataBudgetBytes {
		s.markSuppressedLocked(record)
		return
	}
	s.metadataBytes += cost
	s.storeRecordLocked(record)
}

func (s *nodeLogArchiveSink) storeRecordLocked(record nodeLogArchiveRecord) {
	if s.lastByKind == nil {
		s.lastByKind = make(map[string]int)
	}
	s.records = append(s.records, record)
	s.lastByKind[record.Kind] = len(s.records) - 1
}

func (s *nodeLogArchiveSink) markSuppressedLocked(record nodeLogArchiveRecord) {
	s.suppressed++
	if s.truncationMarked {
		return
	}
	s.truncationMarked = true
	s.storeRecordLocked(s.truncationRecordLocked(fmt.Sprintf(
		"streaming log text truncated at %d bytes; structural events continue within the %d byte metadata allowance",
		nodeLogPrimaryBudgetBytes, nodeLogMetadataBudgetBytes)))
	s.lastByKind[record.Kind] = -1
}

func (s *nodeLogArchiveSink) truncationRecordLocked(text string) nodeLogArchiveRecord {
	return nodeLogArchiveRecord{
		Timestamp: s.clock().UTC(),
		RunID:     s.runID,
		NodeAddr:  s.nodeAddr,
		Epoch:     s.epoch,
		ProcessID: s.processID,
		Kind:      logTruncationMarkerKind,
		Text:      text,
	}
}

func estimatedRecordBytes(record nodeLogArchiveRecord) int {
	line, err := json.Marshal(record)
	if err != nil {
		return len(record.Text) + len(record.Error) + 256
	}
	return len(line) + 1
}

func isReasoningLogRecord(record nodeLogArchiveRecord) bool {
	return strings.Contains(strings.ToLower(record.Kind), "reasoning")
}

func isStructuralLogRecord(record nodeLogArchiveRecord) bool {
	if record.Usage != nil || record.Kind == logTruncationMarkerKind {
		return true
	}
	switch record.Kind {
	case "assistant_message", "assistant_usage",
		"tool_execution_start", "tool_execution_complete",
		"tool_start", "tool_output", "tool_complete", "tool_shell_output",
		"gatekeeper_start", "gatekeeper_result", "gatekeeper_failure",
		"compaction_completed", "session_warning", "session_idle",
		"subagent_started", "subagent_completed", "subagent_failed",
		"human_interjection", "board_message", ReviseTriageResultKind:
		return true
	default:
		return false
	}
}

// mergeStreamTailLocked folds a scrubbing sink's synthetic streaming tail
// frame back into the last full record for that event type so archived NDJSON
// frames retain the original envelope instead of duplicating metadata-less
// delta records.
func (s *nodeLogArchiveSink) mergeStreamTailLocked(eventType, tailText string) {
	if tailText == "" || len(s.records) == 0 {
		return
	}
	kind := strings.TrimPrefix(eventType, "harness.")
	index, ok := s.lastByKind[kind]
	if !ok || index < 0 || index >= len(s.records) {
		return
	}
	record := &s.records[index]
	oldCost := estimatedRecordBytes(*record)
	record.Text += tailText
	newCost := estimatedRecordBytes(*record)
	delta := newCost - oldCost
	if delta <= 0 {
		return
	}
	switch {
	case isReasoningLogRecord(*record):
		if s.reasoningBytes+delta > nodeLogReasoningBudgetBytes {
			record.Text = record.Text[:len(record.Text)-len(tailText)]
			s.markSuppressedLocked(*record)
			return
		}
		s.reasoningBytes += delta
	case isStructuralLogRecord(*record):
		if s.metadataBytes+delta > nodeLogMetadataBudgetBytes {
			record.Text = record.Text[:len(record.Text)-len(tailText)]
			s.markSuppressedLocked(*record)
			return
		}
		s.metadataBytes += delta
	default:
		if s.primaryBytes+delta > nodeLogPrimaryBudgetBytes {
			record.Text = record.Text[:len(record.Text)-len(tailText)]
			s.markSuppressedLocked(*record)
			return
		}
		s.primaryBytes += delta
	}
}

func (s *nodeLogArchiveSink) recordForEvent(event executor.Event) (nodeLogArchiveRecord, bool, bool) {
	var payload nodeLogArchivePayload
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return nodeLogArchiveRecord{}, false, false
	}
	kind := strings.TrimSpace(payload.Kind)
	if kind == "" && isStreamTailPayload(payload) {
		return nodeLogArchiveRecord{Text: extractStreamTailText(event.Payload, payload.Text)}, true, true
	}
	if kind == "" {
		kind = strings.TrimPrefix(strings.TrimSpace(event.Type), "harness.")
	}
	text := payload.Text
	if text == "" && kind == QCVerdictSummaryKind && len(payload.Result) > 0 {
		text = strings.TrimSpace(string(payload.Result))
	}
	ts := event.CreatedAt
	if ts.IsZero() {
		ts = s.clock()
	}
	return nodeLogArchiveRecord{
		Timestamp:   ts.UTC(),
		RunID:       s.runID,
		NodeAddr:    s.nodeAddr,
		Epoch:       s.epoch,
		ProcessID:   s.processID,
		EventID:     payload.EventID,
		Kind:        kind,
		ToolCallID:  payload.ToolCallID,
		ToolName:    payload.ToolName,
		Text:        text,
		Error:       payload.Error,
		Usage:       payload.Usage,
		SessionRole: payload.SessionRole,
		Round:       payload.Round,
		SessionID:   payload.SessionID,
		Model:       payload.Model,
	}, false, true
}

func isStreamTailPayload(payload nodeLogArchivePayload) bool {
	return payload.EventID == "" &&
		payload.ToolCallID == "" &&
		payload.ToolName == "" &&
		payload.Error == "" &&
		payload.Usage == nil &&
		payload.SessionRole == "" &&
		payload.Round == 0 &&
		payload.SessionID == "" &&
		payload.Model == ""
}

func extractStreamTailText(raw json.RawMessage, decoded string) string {
	if decoded != "" {
		return decoded
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	var builder strings.Builder
	appendStreamTailText(&builder, value)
	return builder.String()
}

func appendStreamTailText(builder *strings.Builder, value any) {
	switch typed := value.(type) {
	case string:
		builder.WriteString(typed)
	case []any:
		for _, item := range typed {
			appendStreamTailText(builder, item)
		}
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			appendStreamTailText(builder, typed[key])
		}
	}
}

func (s *nodeLogArchiveSink) Finalize(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		err := s.archiveErr
		s.mu.Unlock()
		return err
	}
	s.closed = true
	if s.suppressed > 0 {
		s.storeRecordLocked(s.truncationRecordLocked(fmt.Sprintf(
			"log truncated: suppressed %d log events after the streaming cap was reached", s.suppressed)))
	}
	records := append([]nodeLogArchiveRecord(nil), s.records...)
	store := s.store
	key := s.key
	s.records = nil
	s.lastByKind = nil
	s.mu.Unlock()
	if store == nil || len(records) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, record := range records {
		line, err := json.Marshal(record)
		if err != nil {
			continue
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if buf.Len() == 0 {
		return nil
	}
	payload := buf.Bytes()
	report := (daemon.RetryPolicy{}).ArchiveSpool(ctx, store, key, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(payload)), nil
	})
	if !report.OK() {
		s.mu.Lock()
		s.archiveErr = report.Err
		s.mu.Unlock()
		return report.Err
	}
	return nil
}

// nodeLogBlobKey builds the same BlobStore-safe key used by node log readers.
func nodeLogBlobKey(runID, nodeAddr string, epoch uint64) string {
	return fmt.Sprintf("runs/%s/logs/%s/e%d.jsonl",
		sanitizeNodeLogSegment(runID, "run"),
		sanitizeNodeLogNodeKey(nodeAddr),
		epoch,
	)
}

func sanitizeNodeLogSegment(raw, fallback string) string {
	var b strings.Builder
	prevSep := false
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
			prevSep = false
			continue
		}
		if !prevSep && b.Len() > 0 {
			b.WriteByte('-')
			prevSep = true
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return fallback
	}
	return out
}

func sanitizeNodeLogNodeKey(nodeAddr string) string {
	sum := sha256.Sum256([]byte(nodeAddr))
	shortHash := hex.EncodeToString(sum[:4])

	var b strings.Builder
	prevUnderscore := false
	for _, r := range nodeAddr {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
			prevUnderscore = false
			continue
		}
		if !prevUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	prefix := strings.Trim(b.String(), "_-")
	if prefix == "" {
		prefix = "node"
	}
	if len(prefix) > 64 {
		prefix = strings.TrimRight(prefix[:64], "_-")
		if prefix == "" {
			prefix = "node"
		}
	}
	return prefix + "_" + shortHash
}
