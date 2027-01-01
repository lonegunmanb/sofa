package sdk

import (
	"encoding/json"
	"io"
	"sort"
	"strconv"
	"strings"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Scrubber replaces registered secret values in a string.
type Scrubber interface {
	Scrub(string) string
}

// ScrubberFunc adapts a function to Scrubber.
type ScrubberFunc func(string) string

// Scrub calls f.
func (f ScrubberFunc) Scrub(s string) string {
	return f(s)
}

// SessionEvent field classifications. Every string or bytes field declared on
// harnessv2.SessionEvent must appear in exactly one of these maps; the
// TestScrubSessionEventCoversAllFields protoreflect guard enforces this.
var (
	plainTextFields = map[string]struct{}{
		"text":          {},
		"error_message": {},
	}
	jsonPayloadFields = map[string]struct{}{
		"arguments_json":     {},
		"result_json":        {},
		"raw_sdk_event_json": {},
	}
	safeMetadataFields = map[string]struct{}{
		"event_id":      {},
		"message_id":    {},
		"tool_call_id":  {},
		"tool_name":     {},
		"subagent_name": {},
	}
)

var streamingDeltaKinds = map[harnessv2.SessionEventKind]struct{}{
	harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA:   {},
	harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA: {},
	harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_TOOL_CALL_DELTA: {},
	harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT:         {},
}

// ScrubSessionEvent scrubs every secret-bearing field of ev in place. Plain
// text is scrubbed in full before any truncation; JSON payloads go through
// JSON-aware value-only scrubbing so valid JSON stays valid. A nil scrubber or
// nil event is a no-op. A non-positive maxFieldBytes disables truncation, and
// streaming delta kinds keep their text intact so token streaming is not cut.
func ScrubSessionEvent(scrubber Scrubber, ev *harnessv2.SessionEvent, maxFieldBytes int) {
	if scrubber == nil || ev == nil {
		return
	}
	streaming := isStreamingDeltaKind(ev.GetKind())
	message := ev.ProtoReflect()
	fields := message.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		field := fields.Get(i)
		name := string(field.Name())
		switch {
		case hasField(plainTextFields, name):
			value := strings.ToValidUTF8(scrubber.Scrub(message.Get(field).String()), "\uFFFD")
			if maxFieldBytes > 0 && (name != "text" || !streaming) {
				value = truncateUTF8(value, maxFieldBytes)
			}
			message.Set(field, protoreflect.ValueOfString(value))
		case hasField(jsonPayloadFields, name):
			raw := string(message.Get(field).Bytes())
			if raw == "" {
				continue
			}
			scrubbed := ScrubJSONValueOnly(scrubber, raw)
			message.Set(field, protoreflect.ValueOfBytes([]byte(scrubbed)))
		}
	}
}

func hasField(set map[string]struct{}, name string) bool {
	_, ok := set[name]
	return ok
}

func classifiedSessionEventField(name string) bool {
	return hasField(plainTextFields, name) ||
		hasField(jsonPayloadFields, name) ||
		hasField(safeMetadataFields, name)
}

// unclassifiedSessionEventFields returns every string or bytes field declared
// by desc that is absent from all three classification maps.
func unclassifiedSessionEventFields(desc protoreflect.MessageDescriptor) []string {
	var missing []string
	fields := desc.Fields()
	for i := 0; i < fields.Len(); i++ {
		field := fields.Get(i)
		kind := field.Kind()
		if kind != protoreflect.StringKind && kind != protoreflect.BytesKind {
			continue
		}
		if name := string(field.Name()); !classifiedSessionEventField(name) {
			missing = append(missing, name)
		}
	}
	return missing
}

func isStreamingDeltaKind(kind harnessv2.SessionEventKind) bool {
	_, ok := streamingDeltaKinds[kind]
	return ok
}

const truncationSuffix = "..."

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(truncationSuffix) {
		return s[:utf8PrefixCut(s, maxBytes)]
	}
	cut := utf8PrefixCut(s, maxBytes-len(truncationSuffix))
	return s[:cut] + truncationSuffix
}

func utf8PrefixCut(s string, limit int) int {
	if limit >= len(s) {
		return len(s)
	}
	if limit <= 0 {
		return 0
	}
	if s[limit]&0xC0 != 0x80 {
		return limit
	}
	cut := limit
	for k := 0; k < 3 && cut > 0 && s[cut]&0xC0 == 0x80; k++ {
		cut--
	}
	if cut > 0 && s[cut]&0xC0 == 0x80 {
		return 0
	}
	return cut
}

// ScrubJSONValueOnly scrubs every JSON string value and object key while
// preserving valid JSON. Empty or non-JSON input falls back to Scrub.
func ScrubJSONValueOnly(scrubber Scrubber, raw string) string {
	if scrubber == nil {
		return raw
	}
	raw = strings.ToValidUTF8(raw, "\uFFFD")
	if strings.TrimSpace(raw) == "" {
		return scrubber.Scrub(raw)
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return scrubber.Scrub(raw)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return scrubber.Scrub(raw)
	}
	encoded, err := json.Marshal(scrubJSONValue(scrubber, value))
	if err != nil {
		return scrubber.Scrub(raw)
	}
	return string(encoded)
}

func scrubJSONValue(scrubber Scrubber, value any) any {
	switch typed := value.(type) {
	case string:
		return scrubber.Scrub(typed)
	case []any:
		for i := range typed {
			typed[i] = scrubJSONValue(scrubber, typed[i])
		}
		return typed
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		scrubbed := make(map[string]any, len(typed))
		used := make(map[string]struct{}, len(typed))
		for _, key := range keys {
			scrubbedKey := uniqueJSONKey(scrubber.Scrub(key), used)
			used[scrubbedKey] = struct{}{}
			scrubbed[scrubbedKey] = scrubJSONValue(scrubber, typed[key])
		}
		return scrubbed
	default:
		return value
	}
}

func uniqueJSONKey(key string, used map[string]struct{}) string {
	if _, exists := used[key]; !exists {
		return key
	}
	for suffix := 2; ; suffix++ {
		candidate := key + "#" + strconv.Itoa(suffix)
		if _, exists := used[candidate]; !exists {
			return candidate
		}
	}
}
