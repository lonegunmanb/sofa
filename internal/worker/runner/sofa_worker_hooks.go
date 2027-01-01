package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/brand"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

// SofaTaskBlobStoreFunc resolves an authorized per-task blob store for one sofa
// run/node assignment.
type SofaTaskBlobStoreFunc func(ctx context.Context, runID, nodeAddr string, epoch uint64) (blob.Store, error)

// ApplySofaWorkerOptions wires sofa's run/node-specific worker hooks into opts.
func ApplySofaWorkerOptions(opts *nibworker.Options, taskBlobStore SofaTaskBlobStoreFunc) {
	if opts == nil {
		return
	}
	opts.TaskBlobStoreForTask = func(ctx context.Context, task executor.AssignedTask) (blob.Store, error) {
		if taskBlobStore == nil {
			return nil, nil
		}
		runID, nodeAddr, epoch := sofaAssignmentRouting(task)
		if runID == "" || nodeAddr == "" {
			return nil, nil
		}
		return taskBlobStore(ctx, runID, nodeAddr, epoch)
	}
	opts.TaskEventArchiverFactory = func(
		store blob.Store, clock func() time.Time, task executor.AssignedTask,
	) nibworker.TaskEventArchiver {
		if store == nil {
			return nil
		}
		runID, nodeAddr, epoch := sofaAssignmentRouting(task)
		if runID == "" || nodeAddr == "" {
			return nil
		}
		return newNodeLogArchiveSink(store, clock, task.ProcessID, runID, nodeAddr, epoch)
	}
	opts.CheckpointKeyFunc = func(task executor.AssignedTask, seq uint64) string {
		runID, nodeAddr, epoch := sofaAssignmentRouting(task)
		if runID == "" || nodeAddr == "" {
			return ""
		}
		return checkpointBlobKey(runID, nodeAddr, epoch, seq)
	}
	opts.CheckpointMarkerValidator = validateSofaCheckpointMarker
	opts.EventPayloadScrubber = scrubSofaEventPayload
	opts.OutcomeEventType = brand.DefaultSofa().EventTopicPrefix + ".worker.outcome"
	opts.EventTypeAllowlist = append(opts.EventTypeAllowlist,
		harnessQCVerdictSummaryType,
		qcVerdictSummaryKind,
		"harness."+ReviseTriageResultKind,
		ReviseTriageResultKind,
	)
}

// sofaAssignmentRouting mirrors the generic task event routing: it prefers the
// task payload's run_id/node_addr/epoch and falls back to Owner.ID/Owner.SubID.
func sofaAssignmentRouting(task executor.AssignedTask) (runID, nodeAddr string, epoch uint64) {
	var meta struct {
		RunID    string `json:"run_id"`
		NodeAddr string `json:"node_addr"`
		Epoch    uint64 `json:"epoch"`
	}
	_ = json.Unmarshal(task.Spec.Payload, &meta)
	runID = strings.TrimSpace(meta.RunID)
	nodeAddr = strings.TrimSpace(meta.NodeAddr)
	if runID == "" {
		runID = strings.TrimSpace(task.Spec.Owner.ID)
	}
	if nodeAddr == "" {
		nodeAddr = strings.TrimSpace(task.Spec.Owner.SubID)
	}
	return runID, nodeAddr, meta.Epoch
}

func validateSofaCheckpointMarker(key string, data []byte) error {
	if !strings.HasSuffix(strings.TrimSpace(key), checkpoint.GatekeeperMarkerSuffix) {
		return fmt.Errorf("checkpoint marker key must end with %s", checkpoint.GatekeeperMarkerSuffix)
	}
	if _, ok := checkpoint.DecodeGatekeeperVerification(data); !ok {
		return errors.New("checkpoint marker must encode a verified gatekeeper marker")
	}
	return nil
}

const (
	harnessQCVerdictSummaryType = "harness.qc_verdict_summary"
	qcVerdictSummaryKind        = "qc_verdict_summary"
)

func isQCVerdictSummaryEvent(eventType string) bool {
	return eventType == harnessQCVerdictSummaryType || eventType == qcVerdictSummaryKind
}

func isQCVerdictSummaryPayload(originalType string, value any) bool {
	if isQCVerdictSummaryEvent(originalType) {
		return true
	}
	payload, ok := value.(map[string]any)
	if !ok {
		return false
	}
	kind, _ := payload["kind"].(string)
	return kind == qcVerdictSummaryKind
}

// scrubSofaEventPayload preserves the finite QC verdict schema keys, enum
// decision and issue severity while redacting only free-text fields.
func scrubSofaEventPayload(
	originalType string,
	raw json.RawMessage,
	scrubStrict func(string) string,
) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return raw, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return raw, false
	}
	if !isQCVerdictSummaryPayload(originalType, value) {
		return raw, false
	}
	payload, ok := value.(map[string]any)
	if !ok {
		return scrubFiniteVerdictValue(raw, value, scrubStrict)
	}
	changed := false
	for key, rawValue := range payload {
		if key == "kind" || key == "session_role" || key == "result" {
			continue
		}
		text, ok := rawValue.(string)
		if !ok {
			continue
		}
		if scrubbed := scrubStrict(text); scrubbed != text {
			payload[key] = scrubbed
			changed = true
		}
	}
	if result, ok := payload["result"].(map[string]any); ok {
		if scrubQCVerdictSummaryResult(result, scrubStrict) {
			changed = true
		}
	}
	if !changed {
		return raw, true
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return raw, true
	}
	return encoded, true
}

func scrubFiniteVerdictValue(
	raw json.RawMessage, value any, scrubStrict func(string) string,
) (json.RawMessage, bool) {
	scrubbed, changed := scrubFiniteVerdictStrings(value, scrubStrict)
	if !changed {
		return raw, true
	}
	encoded, err := json.Marshal(scrubbed)
	if err != nil {
		return raw, true
	}
	return encoded, true
}

func scrubFiniteVerdictStrings(value any, scrubStrict func(string) string) (any, bool) {
	switch typed := value.(type) {
	case string:
		scrubbed := scrubStrict(typed)
		return scrubbed, scrubbed != typed
	case []any:
		changed := false
		for index := range typed {
			next, itemChanged := scrubFiniteVerdictStrings(typed[index], scrubStrict)
			if itemChanged {
				typed[index] = next
				changed = true
			}
		}
		return typed, changed
	case map[string]any:
		changed := false
		for key, item := range typed {
			next, itemChanged := scrubFiniteVerdictStrings(item, scrubStrict)
			if itemChanged {
				typed[key] = next
				changed = true
			}
		}
		return typed, changed
	default:
		return value, false
	}
}

func scrubQCVerdictSummaryResult(result map[string]any, scrubStrict func(string) string) bool {
	changed := false
	if summary, ok := result["summary"].(string); ok {
		if scrubbed := scrubStrict(summary); scrubbed != summary {
			result["summary"] = scrubbed
			changed = true
		}
	}
	issues, ok := result["issues"].([]any)
	if !ok {
		return changed
	}
	for _, rawIssue := range issues {
		issue, ok := rawIssue.(map[string]any)
		if !ok {
			continue
		}
		for _, field := range []string{"message", "path"} {
			value, ok := issue[field].(string)
			if !ok {
				continue
			}
			if scrubbed := scrubStrict(value); scrubbed != value {
				issue[field] = scrubbed
				changed = true
			}
		}
	}
	return changed
}

// checkpointBlobKey builds the canonical task-scoped checkpoint object key.
func checkpointBlobKey(runID, nodeAddr string, epoch, seq uint64) string {
	return "runs/" + sanitizeCheckpointRunSegment(runID) +
		"/checkpoints/" + sanitizeCheckpointNodeSegment(nodeAddr) +
		"/seq-" + leftPad6(seq) + "-e" + formatUint(epoch) + "-artifacts.zip"
}

func leftPad6(v uint64) string {
	const digits = "00000000000000000000"
	s := formatUint(v)
	if len(s) >= 6 {
		return s
	}
	return digits[:6-len(s)] + s
}

func formatUint(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func sanitizeCheckpointRunSegment(runID string) string {
	var b strings.Builder
	for _, r := range runID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
			continue
		}
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "run"
	}
	return out
}

func sanitizeCheckpointNodeSegment(nodeAddr string) string {
	var b strings.Builder
	for _, r := range nodeAddr {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
			continue
		}
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "_") {
			b.WriteByte('_')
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
	sum := sha256.Sum256([]byte(nodeAddr))
	return prefix + "_" + hex.EncodeToString(sum[:4])
}
