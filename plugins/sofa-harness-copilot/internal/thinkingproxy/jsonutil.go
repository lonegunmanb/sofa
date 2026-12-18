package thinkingproxy

import (
	"bytes"
	"encoding/json"
	"strings"
)

func decodeRawObject(raw []byte) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &object); err != nil {
		return nil, false
	}
	return object, true
}

func decodeRawArray(raw json.RawMessage) ([]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, false
	}
	return items, true
}

func rawStringField(object map[string]json.RawMessage, key string) string {
	raw, ok := object[key]
	if !ok {
		return ""
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
}

func rawIntField(object map[string]json.RawMessage, key string) (int, bool) {
	raw, ok := object[key]
	if !ok {
		return 0, false
	}
	var value int
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, false
	}
	return value, true
}

func compactRaw(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err != nil {
		return string(trimmed)
	}
	return buf.String()
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

func blockText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err == nil {
			return text
		}
		return ""
	}
	if trimmed[0] == '{' {
		object, ok := decodeRawObject(trimmed)
		if !ok {
			return ""
		}
		if text := rawStringField(object, "text"); text != "" {
			return text
		}
		if text := rawStringField(object, "thinking"); text != "" {
			return text
		}
		if content, ok := object["content"]; ok {
			return formatOutputText(content)
		}
	}
	return ""
}

func hasNonEmptyTextContent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	switch trimmed[0] {
	case '"':
		var text string
		return json.Unmarshal(trimmed, &text) == nil && strings.TrimSpace(text) != ""
	case '[':
		items, ok := decodeRawArray(trimmed)
		if !ok {
			return false
		}
		for _, item := range items {
			if strings.TrimSpace(blockText(item)) != "" {
				return true
			}
		}
		return false
	case '{':
		return strings.TrimSpace(blockText(trimmed)) != ""
	default:
		return false
	}
}

func formatOutputText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err == nil {
			return text
		}
		return ""
	case '[':
		items, ok := decodeRawArray(trimmed)
		if !ok {
			return compactRaw(trimmed)
		}
		var parts []string
		for _, item := range items {
			part := blockText(item)
			if strings.TrimSpace(part) == "" {
				continue
			}
			parts = append(parts, part)
		}
		return strings.Join(parts, "\n")
	case '{':
		return compactRaw(trimmed)
	default:
		return compactRaw(trimmed)
	}
}

func formatNonEmptyOutput(raw json.RawMessage) string {
	text := formatOutputText(raw)
	if strings.TrimSpace(text) == "" {
		return "(empty)"
	}
	return text
}

func makeTextBlock(blockType, text string) json.RawMessage {
	raw, _ := json.Marshal(struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{
		Type: blockType,
		Text: text,
	})
	return raw
}

func makeResponsesUserMessage(text string) json.RawMessage {
	raw, _ := json.Marshal(struct {
		Role    string            `json:"role"`
		Content []json.RawMessage `json:"content"`
	}{
		Role:    "user",
		Content: []json.RawMessage{makeTextBlock("input_text", text)},
	})
	return raw
}
