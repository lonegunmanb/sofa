package thinkingproxy

import (
	"bytes"
	"encoding/json"
	"maps"
	"sort"
	"strings"
)

const protocolAnthropic = "anthropic"

type anthropicMessage struct {
	raw     json.RawMessage
	obj     map[string]json.RawMessage
	role    string
	content json.RawMessage
	blocks  []anthropicBlock
	isArray bool
}

type anthropicBlock struct {
	raw  json.RawMessage
	obj  map[string]json.RawMessage
	kind string
	id   string
	name string
}

func parseAnthropicMessage(raw json.RawMessage) anthropicMessage {
	msg := anthropicMessage{raw: raw}
	obj, ok := decodeRawObject(raw)
	if !ok {
		return msg
	}
	msg.obj = obj
	msg.role = strings.TrimSpace(rawStringField(obj, "role"))
	msg.content = obj["content"]
	if blocksRaw, ok := decodeRawArray(msg.content); ok {
		msg.isArray = true
		for _, blockRaw := range blocksRaw {
			msg.blocks = append(msg.blocks, parseAnthropicBlock(blockRaw))
		}
	}
	return msg
}

func parseAnthropicBlock(raw json.RawMessage) anthropicBlock {
	block := anthropicBlock{raw: raw}
	obj, ok := decodeRawObject(raw)
	if !ok {
		return block
	}
	block.obj = obj
	block.kind = strings.TrimSpace(rawStringField(obj, "type"))
	switch block.kind {
	case "tool_use":
		block.id = strings.TrimSpace(rawStringField(obj, "id"))
	case "tool_result":
		block.id = strings.TrimSpace(rawStringField(obj, "tool_use_id"))
	}
	block.name = strings.TrimSpace(rawStringField(obj, "name"))
	return block
}

func repairAnthropicRequest(body []byte, cache *sessionCache) ([]byte, bool) {
	obj, ok := decodeRawObject(body)
	if !ok {
		return body, false
	}
	rawMessages, ok := decodeRawArray(obj["messages"])
	if !ok {
		return body, false
	}
	messages := make([]anthropicMessage, len(rawMessages))
	for i, raw := range rawMessages {
		messages[i] = parseAnthropicMessage(raw)
	}
	model := strings.TrimSpace(rawStringField(obj, "model"))
	if !anthropicRepairActive(obj, messages, cache, model) {
		return body, false
	}
	repaired, changed := applyAnthropicRepairs(messages, cache, model)
	if !changed {
		return body, false
	}
	obj["messages"] = marshalRawArray(repaired)
	return marshalRawObject(obj), true
}

func anthropicRepairActive(obj map[string]json.RawMessage, messages []anthropicMessage, cache *sessionCache, model string) bool {
	if thinking, ok := decodeRawObject(obj["thinking"]); ok {
		return strings.ToLower(strings.TrimSpace(rawStringField(thinking, "type"))) != "disabled"
	}
	if cache != nil && cache.hasObservedThinking(protocolAnthropic, model) {
		return true
	}
	for _, msg := range messages {
		if anthropicMessageHasAnyThinking(msg) {
			return true
		}
	}
	return false
}

func applyAnthropicRepairs(messages []anthropicMessage, cache *sessionCache, model string) ([]json.RawMessage, bool) {
	out := make([]json.RawMessage, 0, len(messages))
	changed := false
	folded := false
	for i := 0; i < len(messages); {
		msg := messages[i]
		if msg.role != "assistant" || anthropicMessageHasAnyThinking(msg) {
			out = append(out, msg.raw)
			i++
			continue
		}
		if cached := lookupCachedAnthropicBlocks(msg, cache, model); len(cached) > 0 {
			out = append(out, prependAnthropicBlocks(msg, cached))
			changed = true
			i++
			continue
		}
		if i+1 < len(messages) && isAnthropicSyntheticDrain(msg, cache, model) {
			if foldedMsg, ok := foldAnthropicSyntheticDrain(msg, messages[i+1]); ok {
				out = append(out, foldedMsg)
				changed = true
				folded = true
				i += 2
				continue
			}
		}
		out = append(out, msg.raw)
		i++
	}
	if !changed {
		return nil, false
	}
	if folded {
		out = coalesceAnthropicUserMessages(out)
	}
	return out, true
}

func anthropicMessageHasAnyThinking(msg anthropicMessage) bool {
	for _, block := range msg.blocks {
		if block.kind == "thinking" || block.kind == "redacted_thinking" {
			return true
		}
	}
	return false
}

func anthropicToolUseIDs(msg anthropicMessage) []string {
	var ids []string
	for _, block := range msg.blocks {
		if block.kind == "tool_use" && block.id != "" {
			ids = append(ids, block.id)
		}
	}
	return ids
}

func lookupCachedAnthropicBlocks(msg anthropicMessage, cache *sessionCache, model string) []json.RawMessage {
	if cache == nil || !msg.isArray {
		return nil
	}
	var blocks []json.RawMessage
	seen := make(map[string]struct{})
	for _, id := range anthropicToolUseIDs(msg) {
		turn, ok := cache.lookupTurnForModel(protocolAnthropic, model, id)
		if !ok || turn.Negative || len(turn.Blocks) == 0 {
			continue
		}
		for _, block := range turn.Blocks {
			key := string(block)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			blocks = append(blocks, cloneRaw(block))
		}
	}
	return blocks
}

func prependAnthropicBlocks(msg anthropicMessage, blocks []json.RawMessage) json.RawMessage {
	obj := maps.Clone(msg.obj)
	merged := make([]json.RawMessage, 0, len(blocks)+len(msg.blocks))
	merged = append(merged, blocks...)
	for _, block := range msg.blocks {
		merged = append(merged, block.raw)
	}
	obj["content"] = marshalRawArray(merged)
	return marshalRawObject(obj)
}

func isAnthropicSyntheticDrain(msg anthropicMessage, cache *sessionCache, model string) bool {
	if msg.role != "assistant" || !msg.isArray || anthropicMessageHasAnyThinking(msg) {
		return false
	}
	if cache != nil {
		for _, id := range anthropicToolUseIDs(msg) {
			if _, ok := cache.lookupTurnForModel(protocolAnthropic, model, id); ok {
				return false
			}
		}
	}
	toolCount := 0
	seenIDs := make(map[string]struct{})
	for _, block := range msg.blocks {
		switch block.kind {
		case "tool_use":
			if block.id == "" || !isDrainReader(block.name) {
				return false
			}
			if _, dup := seenIDs[block.id]; dup {
				return false
			}
			seenIDs[block.id] = struct{}{}
			toolCount++
		case "text":
			if strings.TrimSpace(blockText(block.raw)) != "" {
				return false
			}
		default:
			return false
		}
	}
	return toolCount > 0
}

func foldAnthropicSyntheticDrain(drainMsg, resultMsg anthropicMessage) (json.RawMessage, bool) {
	if resultMsg.role != "user" || !resultMsg.isArray {
		return nil, false
	}
	wanted := make(map[string]struct{}, len(drainMsg.blocks))
	for _, id := range anthropicToolUseIDs(drainMsg) {
		if _, dup := wanted[id]; dup {
			return nil, false
		}
		wanted[id] = struct{}{}
	}
	if len(wanted) == 0 {
		return nil, false
	}
	matched := make(map[string]struct{})
	converted := make([]json.RawMessage, 0, len(resultMsg.blocks))
	for _, block := range resultMsg.blocks {
		if block.kind == "tool_result" {
			if _, ok := wanted[block.id]; ok {
				if _, dup := matched[block.id]; dup {
					return nil, false
				}
				matched[block.id] = struct{}{}
				converted = append(converted, convertAnthropicToolResult(block))
				continue
			}
		}
		converted = append(converted, block.raw)
	}
	if len(matched) != len(wanted) {
		return nil, false
	}
	converted = orderAnthropicToolResultsFirst(converted)
	obj := maps.Clone(resultMsg.obj)
	obj["content"] = marshalRawArray(converted)
	return marshalRawObject(obj), true
}

func convertAnthropicToolResult(block anthropicBlock) json.RawMessage {
	text := formatNonEmptyOutput(block.obj["content"])
	return makeTextBlock("text", text)
}

func orderAnthropicToolResultsFirst(blocks []json.RawMessage) []json.RawMessage {
	toolResults := make([]json.RawMessage, 0, len(blocks))
	others := make([]json.RawMessage, 0, len(blocks))
	for _, raw := range blocks {
		if parseAnthropicBlock(raw).kind == "tool_result" {
			toolResults = append(toolResults, raw)
			continue
		}
		others = append(others, raw)
	}
	return append(toolResults, others...)
}

func coalesceAnthropicUserMessages(messages []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(messages))
	for i := 0; i < len(messages); {
		msg := parseAnthropicMessage(messages[i])
		if msg.role != "user" {
			out = append(out, messages[i])
			i++
			continue
		}
		runEnd := i + 1
		for runEnd < len(messages) && parseAnthropicMessage(messages[runEnd]).role == "user" {
			runEnd++
		}
		if runEnd == i+1 {
			out = append(out, messages[i])
			i++
			continue
		}
		if merged, ok := mergeAnthropicUserRun(messages[i:runEnd]); ok {
			out = append(out, merged)
		} else {
			out = append(out, messages[i:runEnd]...)
		}
		i = runEnd
	}
	return out
}

func mergeAnthropicUserRun(run []json.RawMessage) (json.RawMessage, bool) {
	var blocks []json.RawMessage
	var base map[string]json.RawMessage
	for _, raw := range run {
		msg := parseAnthropicMessage(raw)
		if base == nil {
			base = maps.Clone(msg.obj)
		}
		content, ok := anthropicContentBlocks(msg)
		if !ok {
			return nil, false
		}
		blocks = append(blocks, content...)
	}
	if base == nil {
		return nil, false
	}
	blocks = orderAnthropicToolResultsFirst(blocks)
	base["content"] = marshalRawArray(blocks)
	return marshalRawObject(base), true
}

func anthropicContentBlocks(msg anthropicMessage) ([]json.RawMessage, bool) {
	if msg.isArray {
		out := make([]json.RawMessage, 0, len(msg.blocks))
		for _, block := range msg.blocks {
			out = append(out, block.raw)
		}
		return out, true
	}
	trimmed := bytes.TrimSpace(msg.content)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, true
	}
	if trimmed[0] != '"' {
		return nil, false
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err != nil {
		return nil, false
	}
	return []json.RawMessage{makeTextBlock("text", text)}, true
}

type anthropicStreamBlock struct {
	kind      string
	thinking  strings.Builder
	signature strings.Builder
	data      string
	toolUseID string
	raw       json.RawMessage
}

type anthropicCapture struct {
	cache     *sessionCache
	model     string
	blocks    map[int]*anthropicStreamBlock
	order     []int
	committed bool
}

func newAnthropicCapture(cache *sessionCache, model string) *anthropicCapture {
	return &anthropicCapture{
		cache:  cache,
		model:  strings.TrimSpace(model),
		blocks: make(map[int]*anthropicStreamBlock),
	}
}

func (c *anthropicCapture) onEvent(event string, data []byte) {
	obj, ok := decodeRawObject(data)
	if !ok {
		return
	}
	eventType := strings.TrimSpace(event)
	if eventType == "" || eventType == "message" {
		eventType = strings.TrimSpace(rawStringField(obj, "type"))
	}
	switch eventType {
	case "message_start":
		c.captureMessageStart(obj)
	case "content_block_start":
		c.captureBlockStart(obj)
	case "content_block_delta":
		c.captureBlockDelta(obj)
	case "message_stop":
		c.commitStream()
	}
}

func (c *anthropicCapture) onJSON(body []byte) {
	obj, ok := decodeRawObject(body)
	if !ok {
		return
	}
	c.setResponseModel(rawStringField(obj, "model"))
	contentRaw, ok := decodeRawArray(obj["content"])
	if !ok {
		return
	}
	c.commitContentBlocks(contentRaw)
}

func (c *anthropicCapture) finish() {}

func (c *anthropicCapture) captureMessageStart(obj map[string]json.RawMessage) {
	msgRaw, ok := obj["message"]
	if !ok {
		return
	}
	msgObj, ok := decodeRawObject(msgRaw)
	if !ok {
		return
	}
	c.setResponseModel(rawStringField(msgObj, "model"))
}

func (c *anthropicCapture) setResponseModel(model string) {
	model = strings.TrimSpace(model)
	if model == "" || c.model != "" {
		return
	}
	c.model = model
}

func (c *anthropicCapture) captureBlockStart(obj map[string]json.RawMessage) {
	index, ok := rawIntField(obj, "index")
	if !ok {
		return
	}
	blockRaw, ok := obj["content_block"]
	if !ok {
		return
	}
	blockObj, ok := decodeRawObject(blockRaw)
	if !ok {
		return
	}
	kind := strings.TrimSpace(rawStringField(blockObj, "type"))
	block := &anthropicStreamBlock{
		kind:      kind,
		toolUseID: strings.TrimSpace(rawStringField(blockObj, "id")),
		data:      rawStringField(blockObj, "data"),
		raw:       cloneRaw(blockRaw),
	}
	block.thinking.WriteString(rawStringField(blockObj, "thinking"))
	block.signature.WriteString(rawStringField(blockObj, "signature"))
	if _, exists := c.blocks[index]; !exists {
		c.order = append(c.order, index)
	}
	c.blocks[index] = block
}

func (c *anthropicCapture) captureBlockDelta(obj map[string]json.RawMessage) {
	index, ok := rawIntField(obj, "index")
	if !ok {
		return
	}
	block := c.blocks[index]
	if block == nil {
		return
	}
	deltaRaw, ok := obj["delta"]
	if !ok {
		return
	}
	deltaObj, ok := decodeRawObject(deltaRaw)
	if !ok {
		return
	}
	switch strings.TrimSpace(rawStringField(deltaObj, "type")) {
	case "thinking_delta":
		block.thinking.WriteString(rawStringField(deltaObj, "thinking"))
	case "signature_delta":
		block.signature.WriteString(rawStringField(deltaObj, "signature"))
	}
}

func (c *anthropicCapture) commitStream() {
	if c.committed {
		return
	}
	c.committed = true
	indices := append([]int(nil), c.order...)
	sort.Ints(indices)
	var validBlocks []json.RawMessage
	var toolUseIDs []string
	rawThinkingCount := 0
	for _, index := range indices {
		block := c.blocks[index]
		if block == nil {
			continue
		}
		switch block.kind {
		case "thinking":
			rawThinkingCount++
			if signature := block.signature.String(); strings.TrimSpace(signature) != "" {
				validBlocks = append(validBlocks, makeAnthropicThinkingBlock(block.thinking.String(), signature))
			}
		case "redacted_thinking":
			rawThinkingCount++
			data := block.data
			if strings.TrimSpace(data) == "" {
				continue
			}
			if raw, ok := redactedThinkingBlockRaw(data); ok {
				validBlocks = append(validBlocks, raw)
			}
		case "tool_use":
			if block.toolUseID != "" {
				toolUseIDs = append(toolUseIDs, block.toolUseID)
			}
		}
	}
	c.record(toolUseIDs, validBlocks, rawThinkingCount)
}

func (c *anthropicCapture) commitContentBlocks(contentRaw []json.RawMessage) {
	var validBlocks []json.RawMessage
	var toolUseIDs []string
	rawThinkingCount := 0
	for _, raw := range contentRaw {
		block := parseAnthropicBlock(raw)
		switch block.kind {
		case "thinking":
			rawThinkingCount++
			if strings.TrimSpace(rawStringField(block.obj, "signature")) != "" {
				validBlocks = append(validBlocks, cloneRaw(raw))
			}
		case "redacted_thinking":
			rawThinkingCount++
			if strings.TrimSpace(rawStringField(block.obj, "data")) != "" {
				validBlocks = append(validBlocks, cloneRaw(raw))
			}
		case "tool_use":
			if block.id != "" {
				toolUseIDs = append(toolUseIDs, block.id)
			}
		}
	}
	c.record(toolUseIDs, validBlocks, rawThinkingCount)
}

func (c *anthropicCapture) record(toolUseIDs []string, validBlocks []json.RawMessage, rawThinkingCount int) {
	if c.cache == nil {
		return
	}
	if len(validBlocks) > 0 && len(toolUseIDs) == 0 {
		c.cache.setModelObserved(protocolAnthropic, c.model)
	}
	if len(toolUseIDs) > 0 {
		negative := len(validBlocks) == 0 && rawThinkingCount == 0
		c.cache.rememberTurn(protocolAnthropic, c.model, toolUseIDs, validBlocks, negative)
	}
}

func makeAnthropicThinkingBlock(thinking, signature string) json.RawMessage {
	raw, _ := json.Marshal(struct {
		Type      string `json:"type"`
		Thinking  string `json:"thinking"`
		Signature string `json:"signature"`
	}{
		Type:      "thinking",
		Thinking:  thinking,
		Signature: signature,
	})
	return raw
}

func redactedThinkingBlockRaw(data string) (json.RawMessage, bool) {
	if strings.TrimSpace(data) == "" {
		return nil, false
	}
	raw, err := json.Marshal(struct {
		Type string `json:"type"`
		Data string `json:"data"`
	}{
		Type: "redacted_thinking",
		Data: data,
	})
	if err != nil {
		return nil, false
	}
	return raw, true
}
