package domain

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

const (
	maxStatusAnnotations     = 32
	maxStatusAnnotationKey   = 64
	maxStatusAnnotationsJSON = 8192
)

// ReportReadiness applies a fenced readiness update to the active attempt.
// Only the exact active (Generation, Attempt, LeaseID) of a RUNNING task
// without an active E-Stop fence may update readiness. StatusAnnotations use
// full replacement semantics and are validated with pure ASCII byte checks.
func ReportReadiness(st *State, req *tasktypes.ReportReadinessReq, now time.Time) (ReportReadinessVerdict, *tasktypes.ReportReadinessResp, error) {
	if st == nil || req == nil || st.Task == nil {
		return ReadinessRejected, &tasktypes.ReportReadinessResp{Reason: "task does not exist"}, nil
	}
	rec := st.Task
	if rec.TaskID != req.TaskID {
		return ReadinessRejected, &tasktypes.ReportReadinessResp{Reason: "task identity mismatch"}, nil
	}
	if verdict, reason := requireActiveFence(rec, req.Generation, req.Attempt, req.LeaseID); verdict != "" {
		return ReadinessStale, &tasktypes.ReportReadinessResp{Reason: reason}, nil
	}
	if rec.Status != model.TaskStatusRunning {
		return ReadinessRejected, &tasktypes.ReportReadinessResp{Reason: "task is not running"}, nil
	}
	if rec.EstopGeneration > 0 {
		return ReadinessStale, &tasktypes.ReportReadinessResp{Reason: "attempt fenced by global emergency stop"}, nil
	}
	annotations, reason := normalizeStatusAnnotations(req.Annotations)
	if reason != "" {
		return ReadinessRejected, &tasktypes.ReportReadinessResp{Reason: reason}, nil
	}
	message := strings.TrimSpace(req.Message)
	if rec.Ready == req.Ready {
		rec.ReadinessMessage = message
		rec.StatusAnnotations = annotations
		rec.UpdatedAt = now.UTC()
		return ReadinessAccepted, &tasktypes.ReportReadinessResp{Accepted: true, Changed: false, Ready: req.Ready}, nil
	}
	return appendReadinessFlip(st, rec, req.Ready, message, annotations, now)
}

func appendReadinessFlip(
	st *State,
	rec *TaskRecord,
	ready bool,
	message string,
	annotations map[string]string,
	now time.Time,
) (ReportReadinessVerdict, *tasktypes.ReportReadinessResp, error) {
	if len(st.PendingEvents) >= tasktypes.MaxPendingOutboxEvents {
		return ReadinessRejected, &tasktypes.ReportReadinessResp{Reason: tasktypes.ErrOutboxBackpressure.Error()}, tasktypes.ErrOutboxBackpressure
	}
	changedAt := now.UTC()
	payload, err := json.Marshal(tasktypes.ReadinessChangedPayload{
		TaskID:            rec.TaskID,
		Generation:        rec.Generation,
		Attempt:           rec.Attempt,
		Owner:             rec.Spec.Owner,
		Ready:             ready,
		ReadinessMessage:  message,
		StatusAnnotations: annotations,
		ChangedAt:         changedAt,
	})
	if err != nil {
		return ReadinessRejected, &tasktypes.ReportReadinessResp{Reason: err.Error()}, err
	}
	st.NextEventSeq++
	event := ReadinessChangedEvent(rec, st.NextEventSeq, payload, changedAt)
	if err := AppendEvent(st, event, tasktypes.MaxPendingOutboxEvents); err != nil {
		st.NextEventSeq--
		return ReadinessRejected, &tasktypes.ReportReadinessResp{Reason: err.Error()}, err
	}
	rec.Ready = ready
	rec.ReadinessMessage = message
	rec.StatusAnnotations = annotations
	rec.UpdatedAt = changedAt
	return ReadinessAccepted, &tasktypes.ReportReadinessResp{Accepted: true, Changed: true, Ready: ready}, nil
}

func normalizeStatusAnnotations(in map[string]string) (map[string]string, string) {
	if len(in) == 0 {
		return nil, ""
	}
	if len(in) > maxStatusAnnotations {
		return nil, fmt.Sprintf("status_annotations exceeds %d keys", maxStatusAnnotations)
	}
	out := make(map[string]string, len(in))
	for _, key := range slices.Sorted(maps.Keys(in)) {
		value := in[key]
		if !validStatusAnnotationKey(key) {
			return nil, fmt.Sprintf("status_annotations key %q is invalid", key)
		}
		if !utf8.ValidString(value) {
			return nil, fmt.Sprintf("status_annotations value for %q is not valid UTF-8", key)
		}
		out[key] = value
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Sprintf("status_annotations: %v", err)
	}
	if len(data) > maxStatusAnnotationsJSON {
		return nil, fmt.Sprintf("status_annotations exceeds %d JSON bytes", maxStatusAnnotationsJSON)
	}
	return out, ""
}

func validStatusAnnotationKey(key string) bool {
	if len(key) == 0 || len(key) > maxStatusAnnotationKey {
		return false
	}
	if !isStatusAnnotationLeadByte(key[0]) {
		return false
	}
	for index := 1; index < len(key); index++ {
		if !isStatusAnnotationKeyByte(key[index]) {
			return false
		}
	}
	return true
}

func isStatusAnnotationLeadByte(value byte) bool {
	return (value >= 'A' && value <= 'Z') || (value >= 'a' && value <= 'z') || (value >= '0' && value <= '9')
}

func isStatusAnnotationKeyByte(value byte) bool {
	return isStatusAnnotationLeadByte(value) || value == '.' || value == '_' || value == ':' || value == '/' || value == '-'
}
