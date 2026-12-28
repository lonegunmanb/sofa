package server

import (
	"bytes"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
)

const (
	defaultStageMaxTasks         = 512
	defaultStageMaxStagesPerTask = 64
	maxStageIDBytes              = 64
	maxStageSummaryBytes         = 512
	maxStageMetricKeyBytes       = 64
	maxStageMetricsPerEntry      = 16
)

type stageBucket struct {
	generation uint64
	attempt    uint64
	leaseID    string
	stages     []client.TaskStageEntry
	current    string
	updatedAt  time.Time
}

// TaskStageAggregator is a bounded, concurrency-safe read-only projection of
// nib.task.stage task events. It never mutates actor state.
type TaskStageAggregator struct {
	mu               sync.Mutex
	maxTasks         int
	maxStagesPerTask int
	tasks            map[string]*stageBucket
	order            []string
}

// NewTaskStageAggregator constructs a bounded stage aggregator. Non-positive
// limits select the defaults (512 tasks, 64 stages per task).
func NewTaskStageAggregator(maxTasks, maxStagesPerTask int) *TaskStageAggregator {
	if maxTasks <= 0 {
		maxTasks = defaultStageMaxTasks
	}
	if maxStagesPerTask <= 0 {
		maxStagesPerTask = defaultStageMaxStagesPerTask
	}
	return &TaskStageAggregator{
		maxTasks:         maxTasks,
		maxStagesPerTask: maxStagesPerTask,
		tasks:            make(map[string]*stageBucket),
	}
}

// Observe folds one accepted task event into the read-only stage projection.
// Any strictly newer generation or attempt clears stale stages immediately,
// including for non-stage lifecycle events; non-stage events never allocate a
// bucket. Malformed stage payloads are silently ignored.
func (a *TaskStageAggregator) Observe(ev task.TaskEvent) {
	if a == nil {
		return
	}
	taskID := strings.TrimSpace(ev.TaskID)
	if taskID == "" {
		return
	}
	ev.TaskID = taskID
	ev.Type = strings.TrimSpace(ev.Type)
	var payload client.TaskStageEvent
	stageValid := false
	if ev.Type == client.TaskEventStage {
		payload, stageValid = decodeStagePayload(ev.Payload)
		if !jsonTimeEncodable(ev.CreatedAt) {
			stageValid = false
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	bucket, exists := a.tasks[taskID]
	if !exists {
		if !stageValid {
			return
		}
		bucket = &stageBucket{
			generation: ev.Generation,
			attempt:    ev.Attempt,
			leaseID:    strings.TrimSpace(ev.LeaseID),
		}
		a.tasks[taskID] = bucket
		a.order = append(a.order, taskID)
		a.evictTasksLocked()
	} else if stageAttemptNewer(bucket, ev) {
		clearStageBucket(bucket)
		bucket.generation = ev.Generation
		bucket.attempt = ev.Attempt
		bucket.leaseID = strings.TrimSpace(ev.LeaseID)
		a.touchTaskLocked(taskID)
	}
	if !stageValid {
		return
	}
	if !acceptStageFence(bucket, ev) {
		return
	}
	a.applyStageLocked(bucket, ev, payload)
	a.touchTaskLocked(taskID)
}

// Snapshot returns a deep copy of the stage timeline for taskID. generation 0
// selects the latest retained generation.
func (a *TaskStageAggregator) Snapshot(taskID string, generation uint64) (client.TaskStageSnapshot, bool) {
	if a == nil {
		return client.TaskStageSnapshot{}, false
	}
	taskID = strings.TrimSpace(taskID)
	a.mu.Lock()
	defer a.mu.Unlock()
	bucket, ok := a.tasks[taskID]
	if !ok || len(bucket.stages) == 0 {
		return client.TaskStageSnapshot{}, false
	}
	if generation != 0 && generation != bucket.generation {
		return client.TaskStageSnapshot{}, false
	}
	stages := make([]client.TaskStageEntry, len(bucket.stages))
	for i := range bucket.stages {
		stages[i] = cloneStageEntry(bucket.stages[i])
	}
	return client.TaskStageSnapshot{
		TaskID:       taskID,
		Generation:   bucket.generation,
		Attempt:      bucket.attempt,
		CurrentStage: bucket.current,
		Stages:       stages,
		UpdatedAt:    bucket.updatedAt,
	}, true
}

// SnapshotJSON encodes Snapshot as JSON for the topology StageSnapshotProvider.
func (a *TaskStageAggregator) SnapshotJSON(taskID string, generation uint64) json.RawMessage {
	snapshot, ok := a.Snapshot(taskID, generation)
	if !ok {
		return nil
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return nil
	}
	return raw
}

func stageAttemptNewer(bucket *stageBucket, ev task.TaskEvent) bool {
	if ev.Generation > bucket.generation {
		return true
	}
	return ev.Generation == bucket.generation && ev.Attempt > bucket.attempt
}

func clearStageBucket(bucket *stageBucket) {
	bucket.stages = nil
	bucket.current = ""
	bucket.updatedAt = time.Time{}
}

func acceptStageFence(bucket *stageBucket, ev task.TaskEvent) bool {
	if ev.Generation < bucket.generation {
		return false
	}
	if ev.Generation > bucket.generation {
		clearStageBucket(bucket)
		bucket.generation = ev.Generation
		bucket.attempt = ev.Attempt
		bucket.leaseID = strings.TrimSpace(ev.LeaseID)
		return true
	}
	if ev.Attempt < bucket.attempt {
		return false
	}
	if ev.Attempt > bucket.attempt {
		clearStageBucket(bucket)
		bucket.attempt = ev.Attempt
		bucket.leaseID = strings.TrimSpace(ev.LeaseID)
	}
	leaseID := strings.TrimSpace(ev.LeaseID)
	if bucket.leaseID == "" {
		bucket.leaseID = leaseID
		return true
	}
	return leaseID != "" && leaseID == bucket.leaseID
}

func decodeStagePayload(raw json.RawMessage) (client.TaskStageEvent, bool) {
	var payload client.TaskStageEvent
	if err := json.Unmarshal(raw, &payload); err != nil {
		return client.TaskStageEvent{}, false
	}
	if !validStageID(payload.StageID) || !validStageStatus(payload.Status) || !stageTimesEncodable(payload) {
		return client.TaskStageEvent{}, false
	}
	if !utf8.Valid(raw) && !normalizeMalformedStageStrings(raw, &payload) {
		return client.TaskStageEvent{}, false
	}
	return payload, true
}

func stageTimesEncodable(payload client.TaskStageEvent) bool {
	return jsonTimeEncodable(payload.StartedAt) && jsonTimeEncodable(payload.FinishedAt)
}

func jsonTimeEncodable(value time.Time) bool {
	if value.IsZero() {
		return true
	}
	_, err := json.Marshal(value)
	return err == nil
}

// normalizeMalformedStageStrings re-derives summary and metrics from raw JSON.
// encoding/json replaces malformed UTF-8 bytes one-for-one with U+FFFD, which
// would let an invalid metric key collide with a valid U+FFFD key and would
// inflate invalid summary runs before byte-bounded truncation.
func normalizeMalformedStageStrings(raw []byte, payload *client.TaskStageEvent) bool {
	seenSummary, seenMetrics := false, false
	valid := true
	visitTopLevelJSONMembers(raw, func(key string, value []byte) {
		switch key {
		case "summary":
			seenSummary = true
			decoded, ok := decodeRawJSONString(value)
			if !ok {
				valid = false
				return
			}
			payload.Summary = decoded
		case "metrics":
			seenMetrics = true
			metrics, ok := decodeRawJSONMetrics(value)
			if !ok {
				valid = false
				return
			}
			payload.Metrics = metrics
		}
	})
	if !valid {
		return false
	}
	if !seenSummary {
		payload.Summary = ""
	}
	if !seenMetrics {
		payload.Metrics = nil
	}
	return true
}

func visitTopLevelJSONMembers(src []byte, visit func(key string, value []byte)) {
	pos := skipJSONWhitespace(src, 0)
	if pos >= len(src) || src[pos] != '{' {
		return
	}
	pos = skipJSONWhitespace(src, pos+1)
	if pos < len(src) && src[pos] == '}' {
		return
	}
	for pos < len(src) {
		pos = skipJSONWhitespace(src, pos)
		keyEnd := scanJSONStringEnd(src, pos)
		key, ok := decodeRawJSONString(src[pos:keyEnd])
		if !ok {
			return
		}
		pos = skipJSONWhitespace(src, keyEnd)
		if pos >= len(src) || src[pos] != ':' {
			return
		}
		pos = skipJSONWhitespace(src, pos+1)
		valueEnd := scanJSONValueEnd(src, pos)
		visit(key, src[pos:valueEnd])
		pos = skipJSONWhitespace(src, valueEnd)
		if pos < len(src) && src[pos] == ',' {
			pos++
			continue
		}
		return
	}
}

func skipJSONWhitespace(src []byte, pos int) int {
	for pos < len(src) {
		switch src[pos] {
		case ' ', '\t', '\n', '\r':
			pos++
		default:
			return pos
		}
	}
	return pos
}

func scanJSONStringEnd(src []byte, start int) int {
	for pos := start + 1; pos < len(src); {
		switch src[pos] {
		case '\\':
			if pos+1 < len(src) && src[pos+1] == 'u' {
				pos += 6
			} else {
				pos += 2
			}
		case '"':
			return pos + 1
		default:
			pos++
		}
	}
	return len(src)
}

func scanJSONValueEnd(src []byte, pos int) int {
	pos = skipJSONWhitespace(src, pos)
	if pos >= len(src) {
		return pos
	}
	switch src[pos] {
	case '"':
		return scanJSONStringEnd(src, pos)
	case '{':
		return scanJSONObjectEnd(src, pos)
	case '[':
		return scanJSONArrayEnd(src, pos)
	default:
		for pos < len(src) {
			switch src[pos] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return pos
			}
			pos++
		}
		return pos
	}
}

func scanJSONObjectEnd(src []byte, pos int) int {
	pos = skipJSONWhitespace(src, pos+1)
	if pos < len(src) && src[pos] == '}' {
		return pos + 1
	}
	for pos < len(src) {
		pos = skipJSONWhitespace(src, pos)
		pos = scanJSONStringEnd(src, pos)
		pos = skipJSONWhitespace(src, pos)
		if pos >= len(src) || src[pos] != ':' {
			return len(src)
		}
		pos = scanJSONValueEnd(src, skipJSONWhitespace(src, pos+1))
		pos = skipJSONWhitespace(src, pos)
		if pos < len(src) && src[pos] == ',' {
			pos++
			continue
		}
		if pos < len(src) && src[pos] == '}' {
			return pos + 1
		}
		return len(src)
	}
	return len(src)
}

func scanJSONArrayEnd(src []byte, pos int) int {
	pos = skipJSONWhitespace(src, pos+1)
	if pos < len(src) && src[pos] == ']' {
		return pos + 1
	}
	for pos < len(src) {
		pos = scanJSONValueEnd(src, pos)
		pos = skipJSONWhitespace(src, pos)
		if pos < len(src) && src[pos] == ',' {
			pos++
			continue
		}
		if pos < len(src) && src[pos] == ']' {
			return pos + 1
		}
		return len(src)
	}
	return len(src)
}

func decodeRawJSONString(raw []byte) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return "", true
	}
	if len(trimmed) < 2 || trimmed[0] != '"' || trimmed[len(trimmed)-1] != '"' {
		return "", false
	}
	content := trimmed[1 : len(trimmed)-1]
	out := make([]byte, 0, len(content))
	for i := 0; i < len(content); i++ {
		if content[i] != '\\' {
			out = append(out, content[i])
			continue
		}
		var ok bool
		out, i, ok = appendJSONEscape(out, content, i+1)
		if !ok {
			return "", false
		}
	}
	return string(out), true
}

func appendJSONEscape(out []byte, content []byte, pos int) ([]byte, int, bool) {
	if pos >= len(content) {
		return out, pos, false
	}
	switch content[pos] {
	case '"', '\\', '/':
		return append(out, content[pos]), pos, true
	case 'b':
		return append(out, '\b'), pos, true
	case 'f':
		return append(out, '\f'), pos, true
	case 'n':
		return append(out, '\n'), pos, true
	case 'r':
		return append(out, '\r'), pos, true
	case 't':
		return append(out, '\t'), pos, true
	case 'u':
		return appendJSONUnicodeEscape(out, content, pos)
	default:
		return out, pos, false
	}
}

func appendJSONUnicodeEscape(out []byte, content []byte, pos int) ([]byte, int, bool) {
	if pos+4 >= len(content) {
		return out, pos, false
	}
	first, ok := parseJSONHex4(content[pos+1 : pos+5])
	if !ok {
		return out, pos, false
	}
	last := pos + 4
	if first >= 0xD800 && first <= 0xDBFF {
		if last+6 < len(content) && content[last+1] == '\\' && content[last+2] == 'u' {
			second, ok := parseJSONHex4(content[last+3 : last+7])
			if ok && second >= 0xDC00 && second <= 0xDFFF {
				return utf8.AppendRune(out, utf16.DecodeRune(first, second)), last + 6, true
			}
		}
		return utf8.AppendRune(out, utf8.RuneError), last, true
	}
	if first >= 0xDC00 && first <= 0xDFFF {
		return utf8.AppendRune(out, utf8.RuneError), last, true
	}
	return utf8.AppendRune(out, first), last, true
}

func parseJSONHex4(b []byte) (rune, bool) {
	if len(b) != 4 {
		return 0, false
	}
	var value rune
	for _, c := range b {
		value <<= 4
		switch {
		case c >= '0' && c <= '9':
			value |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			value |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			value |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	return value, true
}

func decodeRawJSONMetrics(raw []byte) (map[string]float64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	metrics := make(map[string]float64)
	valid := true
	visitTopLevelJSONMembers(trimmed, func(key string, value []byte) {
		if !utf8.ValidString(key) {
			return
		}
		var number float64
		if err := json.Unmarshal(value, &number); err != nil {
			valid = false
			return
		}
		metrics[key] = number
	})
	if !valid {
		return nil, false
	}
	if len(metrics) == 0 {
		return nil, true
	}
	return metrics, true
}

func validStageID(stageID string) bool {
	if len(stageID) == 0 || len(stageID) > maxStageIDBytes || strings.TrimSpace(stageID) != stageID {
		return false
	}
	for i := 0; i < len(stageID); i++ {
		if !isStageIDByte(stageID[i]) {
			return false
		}
	}
	return true
}

func isStageIDByte(b byte) bool {
	switch {
	case b >= 'A' && b <= 'Z', b >= 'a' && b <= 'z', b >= '0' && b <= '9':
		return true
	case b == '.', b == '_', b == ':', b == '-':
		return true
	default:
		return false
	}
}

func validStageStatus(status string) bool {
	switch status {
	case client.StageStatusRunning, client.StageStatusSucceeded, client.StageStatusFailed, client.StageStatusSkipped:
		return true
	default:
		return false
	}
}

func (a *TaskStageAggregator) applyStageLocked(bucket *stageBucket, ev task.TaskEvent, payload client.TaskStageEvent) {
	summary := sanitizeStageSummary(payload.Summary)
	metrics := sanitizeStageMetrics(payload.Metrics)
	idx := findStageEntry(bucket.stages, payload.StageID, payload.Iteration)
	if idx >= 0 {
		mergeStageEntry(&bucket.stages[idx], ev.CreatedAt, payload, summary, metrics)
	} else {
		bucket.stages = append(bucket.stages, newStageEntry(ev.CreatedAt, payload, summary, metrics))
		if excess := len(bucket.stages) - a.maxStagesPerTask; excess > 0 {
			bucket.stages = trimOldestStages(bucket.stages, excess)
		}
	}
	bucket.current = recomputeCurrentStage(bucket.stages)
	bucket.updatedAt = ev.CreatedAt
}

func findStageEntry(stages []client.TaskStageEntry, stageID string, iteration uint32) int {
	for i := range stages {
		if stages[i].StageID == stageID && stages[i].Iteration == iteration {
			return i
		}
	}
	return -1
}

func newStageEntry(createdAt time.Time, payload client.TaskStageEvent, summary string, metrics map[string]float64) client.TaskStageEntry {
	startedAt := payload.StartedAt
	if startedAt.IsZero() {
		startedAt = createdAt
	}
	return client.TaskStageEntry{
		StageID:    payload.StageID,
		Iteration:  payload.Iteration,
		Status:     payload.Status,
		Summary:    summary,
		StartedAt:  startedAt,
		FinishedAt: payload.FinishedAt,
		Metrics:    metrics,
		UpdatedAt:  createdAt,
	}
}

func mergeStageEntry(entry *client.TaskStageEntry, updatedAt time.Time, payload client.TaskStageEvent, summary string, metrics map[string]float64) {
	if entry.StartedAt.IsZero() && !payload.StartedAt.IsZero() {
		entry.StartedAt = payload.StartedAt
	}
	entry.Status = payload.Status
	entry.UpdatedAt = updatedAt
	if summary != "" {
		entry.Summary = summary
	}
	if !payload.FinishedAt.IsZero() {
		entry.FinishedAt = payload.FinishedAt
	}
	if len(metrics) > 0 {
		entry.Metrics = metrics
	}
}

func trimOldestStages(stages []client.TaskStageEntry, excess int) []client.TaskStageEntry {
	newLen := len(stages) - excess
	copy(stages, stages[excess:])
	clear(stages[newLen:])
	return stages[:newLen]
}

func recomputeCurrentStage(stages []client.TaskStageEntry) string {
	if len(stages) == 0 {
		return ""
	}
	current := ""
	for i := range stages {
		if stages[i].Status == client.StageStatusRunning {
			current = stages[i].StageID
		}
	}
	if current != "" {
		return current
	}
	return stages[len(stages)-1].StageID
}

func cloneStageEntry(entry client.TaskStageEntry) client.TaskStageEntry {
	clone := entry
	if entry.Metrics != nil {
		clone.Metrics = make(map[string]float64, len(entry.Metrics))
		for key, value := range entry.Metrics {
			clone.Metrics[key] = value
		}
	}
	return clone
}

func (a *TaskStageAggregator) evictTasksLocked() {
	for len(a.order) > a.maxTasks {
		oldest := a.order[0]
		a.order = a.order[1:]
		delete(a.tasks, oldest)
	}
}

func (a *TaskStageAggregator) touchTaskLocked(taskID string) {
	for i, id := range a.order {
		if id == taskID {
			copy(a.order[i:], a.order[i+1:])
			a.order[len(a.order)-1] = taskID
			return
		}
	}
	a.order = append(a.order, taskID)
}

func sanitizeStageSummary(raw string) string {
	if raw == "" {
		return ""
	}
	valid := strings.ToValidUTF8(raw, "\uFFFD")
	if len(valid) <= maxStageSummaryBytes {
		return valid
	}
	cut := maxStageSummaryBytes
	for cut > 0 && !utf8.RuneStart(valid[cut]) {
		cut--
	}
	return valid[:cut]
}

func sanitizeStageMetrics(in map[string]float64) map[string]float64 {
	if len(in) == 0 {
		return nil
	}
	keys := make([]string, 0, len(in))
	for key, value := range in {
		if key == "" || len(key) > maxStageMetricKeyBytes || !utf8.ValidString(key) {
			continue
		}
		if math.IsNaN(value) || math.IsInf(value, 0) {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil
	}
	slices.Sort(keys)
	if len(keys) > maxStageMetricsPerEntry {
		keys = keys[:maxStageMetricsPerEntry]
	}
	sanitized := make(map[string]float64, len(keys))
	for _, key := range keys {
		sanitized[key] = in[key]
	}
	return sanitized
}
