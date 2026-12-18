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
	key     string
	index   int
	isIndex bool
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

// scrubbingEventSink is a task-scoped EventSink wrapper. It keeps one
// StreamScrubber per logical stream (event type + payload field path) so a
// secret split across consecutive Emit payloads is redacted before either
// fragment is forwarded, while JSON payloads stay valid JSON.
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
		payload, ok := encodeTailPayload(record, tail)
		if !ok {
			continue
		}
		tails = append(tails, flushedEvent{eventType: record.eventType, payload: payload})
	}
	clear(s.streams)
	s.streams = nil
	return tails
}

func encodeTailPayload(record *eventStream, tail string) (json.RawMessage, bool) {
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
		encoded, err := json.Marshal(buildTailValue(record.path, tail))
		if err != nil {
			return nil, false
		}
		return encoded, true
	}
}

func buildTailValue(path []pathElement, tail string) any {
	var node any = tail
	for index := len(path) - 1; index >= 0; index-- {
		node = wrapTailElement(path[index], node)
	}
	return node
}

func wrapTailElement(element pathElement, node any) any {
	if !element.isIndex {
		return map[string]any{element.key: node}
	}
	values := make([]any, element.index+1)
	values[element.index] = node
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
		event.Type = s.secrets.ScrubStrict(event.Type)
		event.Payload = s.scrubPayload(originalType, event.Type, event.Payload)
	}
	s.mu.Unlock()
	return s.sink.Emit(ctx, event)
}

func (s *scrubbingEventSink) scrubPayload(originalType, eventType string, raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	if !json.Valid(raw) {
		return s.scrubRawText(eventType, raw)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return s.scrubRawText(eventType, raw)
	}
	if text, ok := value.(string); ok {
		return s.scrubJSONTextPayload(eventType, raw, text)
	}
	if isSuccessfulOutcomePayload(originalType, value) {
		return s.scrubFiniteJSONPayload(eventType, raw, value)
	}
	scrubbed, changed := s.scrubJSONValue(eventType, nil, value, true)
	if !changed {
		return raw
	}
	return s.marshalScrubbedPayload(eventType, raw, scrubbed)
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
	return s.marshalScrubbedPayload(eventType, raw, scrubbed)
}

func (s *scrubbingEventSink) marshalScrubbedPayload(eventType string, raw json.RawMessage, value any) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		return s.scrubRawText(eventType, raw)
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

func (s *scrubbingEventSink) scrubJSONTextPayload(eventType string, raw json.RawMessage, text string) json.RawMessage {
	scrubbed, changed := s.scrubJSONString(eventType, payloadJSONString, nil, text)
	if !changed {
		return raw
	}
	encoded, err := json.Marshal(scrubbed)
	if err != nil {
		return s.scrubRawText(eventType, raw)
	}
	return encoded
}

func (s *scrubbingEventSink) scrubRawText(eventType string, raw json.RawMessage) json.RawMessage {
	emitted := s.stream(eventType, payloadRawText, nil).Write(raw)
	if emitted == string(raw) {
		return raw
	}
	if emitted == "" {
		return nil
	}
	return json.RawMessage(emitted)
}

func (s *scrubbingEventSink) scrubJSONValue(eventType string, path []pathElement, value any, scrubKeys bool) (any, bool) {
	switch typed := value.(type) {
	case string:
		return s.scrubJSONString(eventType, payloadJSONValue, path, typed)
	case []any:
		return s.scrubJSONArray(eventType, path, typed, scrubKeys)
	case map[string]any:
		return s.scrubJSONMap(eventType, path, typed, scrubKeys)
	default:
		return value, false
	}
}

func (s *scrubbingEventSink) scrubJSONString(eventType string, shape payloadShape, path []pathElement, text string) (string, bool) {
	if text == "" {
		return text, false
	}
	emitted := s.stream(eventType, shape, path).Write([]byte(text))
	if emitted == text {
		return text, false
	}
	return emitted, true
}

func (s *scrubbingEventSink) scrubJSONArray(eventType string, path []pathElement, values []any, scrubKeys bool) (any, bool) {
	changed := false
	for index := range values {
		next, itemChanged := s.scrubJSONValue(
			eventType,
			appendPathElement(path, pathElement{index: index, isIndex: true}),
			values[index],
			scrubKeys,
		)
		if itemChanged {
			values[index] = next
			changed = true
		}
	}
	return values, changed
}

func (s *scrubbingEventSink) scrubJSONMap(eventType string, path []pathElement, input map[string]any, scrubKeys bool) (any, bool) {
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
			appendPathElement(path, pathElement{key: scrubbedKey}),
			input[key],
			scrubKeys,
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
