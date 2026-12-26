package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

type payloadShape uint8

const (
	payloadJSONValue payloadShape = iota
	payloadJSONString
	payloadRawText
)

type pathElement struct {
	key        string
	emittedKey string
	index      int
	isIndex    bool
}

func (e pathElement) outputKey() string {
	if e.isIndex {
		return ""
	}
	if e.emittedKey != "" {
		return e.emittedKey
	}
	return e.key
}

type eventStream struct {
	scrubber  *secrets.StreamScrubber
	eventType string
	shape     payloadShape
	path      []pathElement
}

type flushedEvent struct {
	eventType string
	payload   json.RawMessage
}

// streamingTextKeys is the allowlist of true streaming text/output JSON fields.
// Classification is performed per string leaf using the leaf's owning field key
// (ignoring array indices and neutral envelope ancestors), so metadata leaves
// nested under an allowlisted container stay stateless while streaming fields
// beneath neutral envelopes still carry cross-event StreamScrubber holdback.
// Discrete metadata, enum, and identifier fields are scrubbed statelessly so
// clean values are never byte-rotated across events.
var streamingTextKeys = map[string]struct{}{
	"text":      {},
	"delta":     {},
	"content":   {},
	"output":    {},
	"stdout":    {},
	"stderr":    {},
	"message":   {},
	"chunk":     {},
	"reasoning": {},
	"thinking":  {},
}

// finiteSubtreeKeys are complete snapshot subtrees (for example harness
// tool-call arguments and results) whose descendant strings are finite and
// must never use cross-event holdback even when a nested field is named text.
var finiteSubtreeKeys = map[string]struct{}{
	"arguments": {},
	"result":    {},
}

func isFiniteHarnessSnapshotEvent(originalType string) bool {
	switch originalType {
	case "harness.assistant_message", "harness.assistant_reasoning":
		return true
	default:
		return false
	}
}

// streamingEventTypes is the allowlist of event types carrying incremental
// text deltas across consecutive Emit calls. Every other event is discrete and
// must be scrubbed in one shot so its trailing characters are never held back
// across unrelated events.
var streamingEventTypes = map[string]struct{}{
	"assistant_message_delta":   {},
	"assistant_reasoning_delta": {},
	"assistant_tool_call_delta": {},
	"tool_shell_output":         {},
	"tool_output":               {},
	"log":                       {},
}

func isStreamingEventType(eventType string) bool {
	name := strings.ToLower(strings.TrimSpace(eventType))
	name = strings.TrimPrefix(name, "harness.")
	_, ok := streamingEventTypes[name]
	return ok
}

// scrubbingEventSink is a task-scoped EventSink wrapper. It keeps one
// StreamScrubber per logical streaming text stream (event type + payload field
// path) so a secret split across consecutive Emit payloads is redacted before
// either fragment is forwarded, while JSON payloads stay valid JSON. Discrete
// events interleaved into a live stream are scrubbed independently with
// ScrubStrict and never flush or clear an open stream's ambiguous holdback;
// stream tails are emitted only when Finalize closes the sink.
type scrubbingEventSink struct {
	mu      sync.Mutex
	sink    executor.EventSink
	secrets *secrets.ResolvedSecrets
	streams map[string]*eventStream
	closed  bool
}

func newScrubbingEventSink(sink executor.EventSink, sec *secrets.ResolvedSecrets) *scrubbingEventSink {
	if sink == nil {
		return nil
	}
	return &scrubbingEventSink{sink: sink, secrets: sec}
}

// Finalize scrubs and emits any remaining buffered stream tails, then zeroes
// all held raw fragments and closes the sink. It is safe to call more than
// once; only the first call emits tails.
func (s *scrubbingEventSink) Finalize(ctx context.Context) error {
	if s == nil {
		return nil
	}
	tails := s.finishStreams()
	var firstErr error
	for _, tail := range tails {
		event := executor.Event{Type: tail.eventType, Payload: tail.payload}
		if err := s.sink.Emit(ctx, event); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *scrubbingEventSink) finishStreams() []flushedEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.flushStreamsLocked()
}

// flushStreamsLocked drains every buffered stream scrubber into its final
// tail at sink finalization. Callers must hold s.mu.
func (s *scrubbingEventSink) flushStreamsLocked() []flushedEvent {
	if len(s.streams) == 0 {
		return nil
	}
	keys := make([]string, 0, len(s.streams))
	for key := range s.streams {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	tails := make([]flushedEvent, 0, len(keys))
	for _, key := range keys {
		record := s.streams[key]
		tail := record.scrubber.Flush()
		record.scrubber.Clear()
		payload, ok := s.encodeTailPayload(record, tail)
		if !ok {
			continue
		}
		tails = append(tails, flushedEvent{eventType: record.eventType, payload: payload})
	}
	clear(s.streams)
	s.streams = nil
	return tails
}

func (s *scrubbingEventSink) encodeTailPayload(record *eventStream, tail string) (json.RawMessage, bool) {
	if tail == "" {
		return nil, false
	}
	switch record.shape {
	case payloadRawText:
		return json.RawMessage(tail), true
	case payloadJSONString:
		encoded, err := json.Marshal(tail)
		if err != nil {
			return nil, false
		}
		return encoded, true
	default:
		encoded, err := json.Marshal(buildTailValue(s.currentTailPath(record.path), tail))
		if err != nil {
			return nil, false
		}
		return encoded, true
	}
}

func (s *scrubbingEventSink) currentTailPath(path []pathElement) []pathElement {
	if s == nil || s.secrets == nil {
		return path
	}
	current := make([]pathElement, len(path))
	for index, element := range path {
		current[index] = element
		if !element.isIndex {
			current[index].emittedKey = s.secrets.ScrubStrict(element.key)
		}
	}
	return current
}

func buildTailValue(path []pathElement, tail string) any {
	var node any = tail
	for index := len(path) - 1; index >= 0; index-- {
		node = wrapTailElement(path[index], node)
	}
	return node
}

const maxTailSliceIndex = 1 << 16

func wrapTailElement(element pathElement, node any) any {
	if !element.isIndex {
		return map[string]any{element.outputKey(): node}
	}
	idx := min(max(element.index, 0), maxTailSliceIndex)
	values := make([]any, idx+1)
	values[idx] = node
	return values
}

func (s *scrubbingEventSink) Emit(ctx context.Context, event executor.Event) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	if s.secrets != nil {
		originalType := event.Type
		if !isQCVerdictSummaryEvent(originalType) {
			event.Type = s.secrets.ScrubStrict(event.Type)
		}
		event.Payload = s.scrubPayload(originalType, event.Type, event.Payload)
	}
	s.mu.Unlock()
	return s.sink.Emit(ctx, event)
}

func (s *scrubbingEventSink) scrubPayload(originalType, eventType string, raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	streaming := isStreamingEventType(originalType) && !isFiniteHarnessSnapshotEvent(originalType)
	if !json.Valid(raw) {
		return s.scrubRawText(eventType, raw, streaming)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return s.scrubRawText(eventType, raw, streaming)
	}
	if text, ok := value.(string); ok {
		return s.scrubJSONTextPayload(eventType, raw, text, streaming)
	}
	if isQCVerdictSummaryPayload(originalType, value) {
		return s.scrubQCVerdictSummaryPayload(eventType, raw, value)
	}
	if isSuccessfulOutcomePayload(originalType, value) {
		return s.scrubFiniteJSONPayload(eventType, raw, value)
	}
	scrubbed, changed := s.scrubJSONValue(eventType, nil, value, true, !streaming)
	if !changed {
		return raw
	}
	return s.marshalScrubbedPayload(eventType, raw, scrubbed, streaming)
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

// scrubQCVerdictSummaryPayload preserves the finite verdict schema keys, the enum decision and
// issue severity while redacting only the free-text fields during redaction.
func (s *scrubbingEventSink) scrubQCVerdictSummaryPayload(
	eventType string,
	raw json.RawMessage,
	value any,
) json.RawMessage {
	payload, ok := value.(map[string]any)
	if !ok {
		return s.scrubFiniteJSONPayload(eventType, raw, value)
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
		if scrubbed := s.secrets.ScrubStrict(text); scrubbed != text {
			payload[key] = scrubbed
			changed = true
		}
	}
	if result, ok := payload["result"].(map[string]any); ok {
		if s.scrubQCVerdictSummaryResult(result) {
			changed = true
		}
	}
	if !changed {
		return raw
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return raw
	}
	return encoded
}

func (s *scrubbingEventSink) scrubQCVerdictSummaryResult(result map[string]any) bool {
	changed := false
	if summary, ok := result["summary"].(string); ok {
		if scrubbed := s.secrets.ScrubStrict(summary); scrubbed != summary {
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
			if scrubbed := s.secrets.ScrubStrict(value); scrubbed != value {
				issue[field] = scrubbed
				changed = true
			}
		}
	}
	return changed
}

func isSuccessfulOutcomePayload(originalType string, value any) bool {
	if originalType != "sofa.worker.outcome" {
		return false
	}
	payload, ok := value.(map[string]any)
	if !ok {
		return false
	}
	status, ok := payload["status"].(string)
	return ok && status == string(model.TaskStatusSucceeded)
}

// scrubFiniteJSONPayload scrubs complete structured payloads such as
// successful worker outcomes. These payloads are finite (not incremental
// streams), so strings are scrubbed in one shot to preserve every suffix
// while schema keys remain untouched.
func (s *scrubbingEventSink) scrubFiniteJSONPayload(eventType string, raw json.RawMessage, value any) json.RawMessage {
	scrubbed, changed := s.scrubFiniteJSONValue(value)
	if !changed {
		return raw
	}
	return s.marshalScrubbedPayload(eventType, raw, scrubbed, false)
}

func (s *scrubbingEventSink) marshalScrubbedPayload(eventType string, raw json.RawMessage, value any, streaming bool) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		return s.scrubRawText(eventType, raw, streaming)
	}
	return encoded
}

func (s *scrubbingEventSink) scrubFiniteJSONValue(value any) (any, bool) {
	switch typed := value.(type) {
	case string:
		scrubbed := s.secrets.ScrubStrict(typed)
		return scrubbed, scrubbed != typed
	case []any:
		changed := false
		for index := range typed {
			next, itemChanged := s.scrubFiniteJSONValue(typed[index])
			if itemChanged {
				typed[index] = next
				changed = true
			}
		}
		return typed, changed
	case map[string]any:
		return s.scrubFiniteJSONMap(typed)
	default:
		return value, false
	}
}

func (s *scrubbingEventSink) scrubFiniteJSONMap(input map[string]any) (any, bool) {
	keys := make([]string, 0, len(input))
	for key := range input {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	output := make(map[string]any, len(input))
	changed := false
	for _, key := range keys {
		next, valueChanged := s.scrubFiniteJSONValue(input[key])
		if valueChanged {
			changed = true
		}
		output[key] = next
	}
	if !changed {
		return input, false
	}
	return output, true
}

func (s *scrubbingEventSink) scrubJSONTextPayload(eventType string, raw json.RawMessage, text string, streaming bool) json.RawMessage {
	scrubbed, changed := s.scrubJSONString(eventType, payloadJSONString, nil, text, !streaming)
	if !changed {
		return raw
	}
	encoded, err := json.Marshal(scrubbed)
	if err != nil {
		return s.scrubRawText(eventType, raw, streaming)
	}
	return encoded
}

func (s *scrubbingEventSink) scrubRawText(eventType string, raw json.RawMessage, streaming bool) json.RawMessage {
	if !streaming {
		scrubbed := s.secrets.ScrubStrict(string(raw))
		if scrubbed == string(raw) {
			return raw
		}
		if scrubbed == "" {
			return nil
		}
		return json.RawMessage(scrubbed)
	}
	emitted := s.stream(eventType, payloadRawText, nil).Write(raw)
	if emitted == string(raw) {
		return raw
	}
	if emitted == "" {
		return nil
	}
	return json.RawMessage(emitted)
}

func (s *scrubbingEventSink) scrubJSONValue(
	eventType string,
	path []pathElement,
	value any,
	scrubKeys bool,
	finiteSnapshot bool,
) (any, bool) {
	switch typed := value.(type) {
	case string:
		return s.scrubJSONString(eventType, payloadJSONValue, path, typed, finiteSnapshot)
	case []any:
		return s.scrubJSONArray(eventType, path, typed, scrubKeys, finiteSnapshot)
	case map[string]any:
		return s.scrubJSONMap(eventType, path, typed, scrubKeys, finiteSnapshot)
	default:
		return value, false
	}
}

func (s *scrubbingEventSink) scrubJSONString(
	eventType string,
	shape payloadShape,
	path []pathElement,
	text string,
	finiteSnapshot bool,
) (string, bool) {
	if text == "" {
		return text, false
	}
	if !isStreamingTextField(shape, path, finiteSnapshot) {
		scrubbed := s.secrets.ScrubStrict(text)
		return scrubbed, scrubbed != text
	}
	emitted := s.stream(eventType, shape, path).Write([]byte(text))
	if emitted == text {
		return text, false
	}
	return emitted, true
}

func isStreamingTextField(shape payloadShape, path []pathElement, finiteSnapshot bool) bool {
	if finiteSnapshot {
		return false
	}
	if shape == payloadJSONString {
		return true
	}
	for _, element := range path {
		if element.isIndex {
			continue
		}
		if _, finite := finiteSubtreeKeys[strings.ToLower(element.key)]; finite {
			return false
		}
	}
	for index := len(path) - 1; index >= 0; index-- {
		if path[index].isIndex {
			continue
		}
		_, streaming := streamingTextKeys[strings.ToLower(path[index].key)]
		return streaming
	}
	return false
}

func (s *scrubbingEventSink) scrubJSONArray(
	eventType string,
	path []pathElement,
	values []any,
	scrubKeys bool,
	finiteSnapshot bool,
) (any, bool) {
	changed := false
	for index := range values {
		next, itemChanged := s.scrubJSONValue(
			eventType,
			appendPathElement(path, pathElement{index: index, isIndex: true}),
			values[index],
			scrubKeys,
			finiteSnapshot,
		)
		if itemChanged {
			values[index] = next
			changed = true
		}
	}
	return values, changed
}

func (s *scrubbingEventSink) scrubJSONMap(
	eventType string,
	path []pathElement,
	input map[string]any,
	scrubKeys bool,
	finiteSnapshot bool,
) (any, bool) {
	keys := make([]string, 0, len(input))
	for key := range input {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	output := make(map[string]any, len(input))
	changed := false
	for _, key := range keys {
		scrubbedKey := key
		if scrubKeys {
			scrubbedKey = s.secrets.ScrubStrict(key)
		}
		next, valueChanged := s.scrubJSONValue(
			eventType,
			appendPathElement(path, pathElement{key: key, emittedKey: scrubbedKey}),
			input[key],
			scrubKeys,
			finiteSnapshot,
		)
		if scrubbedKey != key || valueChanged {
			changed = true
		}
		output[scrubbedKey] = next
	}
	if !changed {
		return input, false
	}
	return output, true
}

func appendPathElement(path []pathElement, element pathElement) []pathElement {
	next := make([]pathElement, len(path)+1)
	copy(next, path)
	next[len(path)] = element
	return next
}

func (s *scrubbingEventSink) stream(eventType string, shape payloadShape, path []pathElement) *secrets.StreamScrubber {
	if s.streams == nil {
		s.streams = make(map[string]*eventStream)
	}
	key := eventStreamKey(eventType, path)
	record, ok := s.streams[key]
	if !ok {
		record = &eventStream{
			scrubber:  s.secrets.StrictStream(),
			eventType: eventType,
			shape:     shape,
			path:      path,
		}
		s.streams[key] = record
	} else {
		record.path = path
	}
	record.shape = shape
	return record.scrubber
}

func eventStreamKey(eventType string, path []pathElement) string {
	var builder strings.Builder
	builder.WriteString(strconv.Quote(eventType))
	builder.WriteByte('|')
	for _, element := range path {
		if element.isIndex {
			builder.WriteByte('#')
			builder.WriteString(strconv.Itoa(element.index))
		} else {
			builder.WriteString(strconv.Quote(element.key))
		}
		builder.WriteByte('|')
	}
	return builder.String()
}
