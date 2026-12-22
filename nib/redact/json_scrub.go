package redact

import (
	"encoding/json"
	"io"
	"sort"
	"strconv"
	"strings"
)

// ScrubJSONValueOnly scrubs every JSON string value (and object key) while
// preserving valid JSON structure. Scrubbing raw serialized JSON directly can
// corrupt quotes or escapes when a secret abuts a JSON delimiter, so this
// method decodes first, scrubs decoded strings, and re-encodes valid JSON. Empty
// or non-JSON input falls back to Scrub.
func (r *Redactor) ScrubJSONValueOnly(raw string) string {
	raw = strings.ToValidUTF8(raw, "\uFFFD")
	if strings.TrimSpace(raw) == "" {
		return r.Scrub(raw)
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return r.Scrub(raw)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return r.Scrub(raw)
	}
	encoded, err := json.Marshal(scrubJSONValue(r, value))
	if err != nil {
		return r.Scrub(raw)
	}
	return string(encoded)
}

func scrubJSONValue(r *Redactor, value any) any {
	switch typed := value.(type) {
	case string:
		return r.Scrub(typed)
	case []any:
		for i := range typed {
			typed[i] = scrubJSONValue(r, typed[i])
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
			scrubbedKey := uniqueJSONKey(r.Scrub(key), used)
			used[scrubbedKey] = struct{}{}
			scrubbed[scrubbedKey] = scrubJSONValue(r, typed[key])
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
