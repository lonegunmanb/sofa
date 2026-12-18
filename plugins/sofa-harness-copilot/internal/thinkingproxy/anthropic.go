package thinkingproxy

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
)

type anthropicBlockInfo struct {
	raw          json.RawMessage
	fields       map[string]json.RawMessage
	blockType    string
	text         string
	toolUseID    string
	toolUseName  string
	toolResultID string
}

type anthropicMessage struct {
	raw         json.RawMessage
	ordered     []jsonField
	fields      map[string]json.RawMessage
	role        string
	contentText *string
	blocks      []anthropicBlockInfo
	modified    bool
}

func parseAnthropicMessages(rawItems []json.RawMessage) []anthropicMessage {
	messages := make([]anthropicMessage, len(rawItems))
	for i, raw := range rawItems {
		messages[i] = parseAnthropicMessage(raw)
	}
	return messages
}

func parseAnthropicMessage(raw json.RawMessage) anthropicMessage {
	msg := anthropicMessage{raw: raw}
	ordered, ok := parseOrderedObject(raw)
	if ok {
		msg.ordered = ordered
	}
	fields, ok := decodeObjectMap(raw)
	if !ok {
		return msg
	}
	msg.fields = fields
	msg.role = objectString(fields, "role")
	contentRaw, ok := fields["content"]
	if !ok || len(bytes.TrimSpace(contentRaw)) == 0 {
		return msg
	}
	if text, ok := rawString(contentRaw); ok {
		msg.contentText = &text
		return msg
	}
	rawBlocks, ok := decodeRawArray(contentRaw)
	if !ok {
		return msg
	}
	msg.blocks = make([]anthropicBlockInfo, len(rawBlocks))
	for i, blockRaw := range rawBlocks {
		msg.blocks[i] = parseAnthropicBlock(blockRaw)
	}
	return msg
}

func parseAnthropicBlock(raw json.RawMessage) anthropicBlockInfo {
	block := anthropicBlockInfo{raw: raw}
	fields, ok := decodeObjectMap(raw)
	if !ok {
		return block
	}
	block.fields = fields
	block.blockType = objectString(fields, "type")
	block.text = objectString(fields, "text")
	block.toolUseID = objectString(fields, "id")
	block.toolUseName = objectString(fields, "name")
	block.toolResultID = objectString(fields, "tool_use_id")
	return block
}

func repairAnthropicRequest(raw []byte, cache *sessionCache) ([]byte, bool) {
	fields, ok := parseOrderedObject(raw)
	if !ok {
		return raw, false
	}
	model := orderedString(fields, "model")
	if anthropicThinkingDisabled(fields) {
		return raw, false
	}
	messagesRaw, ok := orderedFieldRaw(fields, "messages")
	if !ok {
		return raw, false
	}
	rawMessages, ok := decodeRawArray(messagesRaw)
	if !ok {
		return raw, false
	}
	messages := parseAnthropicMessages(rawMessages)
	if !anthropicThinkingActive(fields, messages, cache, model) {
		return raw, false
	}
	changed := applyAnthropicTriggerA(messages, cache, model)
	if filtered, didChange := applyAnthropicTriggerB(messages, cache, model); didChange {
		messages = filtered
		changed = true
	}
	if !changed {
		return raw, false
	}
	coalesced := coalesceAnthropicMessages(messages)
	encodedMessages, err := encodeAnthropicMessages(coalesced)
	if err != nil {
		return raw, false
	}
	updated, ok := replaceOrderedField(fields, "messages", encodedMessages)
	if !ok {
		return raw, false
	}
	return updated, true
}

func anthropicThinkingDisabled(fields []jsonField) bool {
	raw, ok := orderedFieldRaw(fields, "thinking")
	if !ok {
		return false
	}
	thinkingFields, ok := decodeObjectMap(raw)
	if !ok {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(objectString(thinkingFields, "type")), "disabled")
}

func anthropicThinkingEnabled(fields []jsonField) bool {
	raw, ok := orderedFieldRaw(fields, "thinking")
	if !ok {
		return false
	}
	_, ok = decodeObjectMap(raw)
	return ok
}

func anthropicThinkingActive(fields []jsonField, messages []anthropicMessage, cache *sessionCache, model string) bool {
	if anthropicThinkingEnabled(fields) || cache.hasObserved(apiAnthropic, model) {
		return true
	}
	for _, msg := range messages {
		if messageHasThinkingBlock(msg) {
			return true
		}
	}
	return false
}

func messageHasThinkingBlock(msg anthropicMessage) bool {
	for _, block := range msg.blocks {
		if block.blockType == "thinking" || block.blockType == "redacted_thinking" {
			return true
		}
	}
	return false
}

func messageHasLeadingThinkingBlock(msg anthropicMessage) bool {
	if len(msg.blocks) == 0 {
		return false
	}
	switch msg.blocks[0].blockType {
	case "thinking", "redacted_thinking":
		return true
	default:
		return false
	}
}

func applyAnthropicTriggerA(messages []anthropicMessage, cache *sessionCache, model string) bool {
	changed := false
	for i := range messages {
		if messages[i].role != "assistant" || messageHasLeadingThinkingBlock(messages[i]) {
			continue
		}
		toolUseIDs := anthropicToolUseIDs(messages[i])
		if len(toolUseIDs) == 0 || cache.hasNegative(apiAnthropic, model, toolUseIDs) {
			continue
		}
		cached := lookupAnthropicThinking(cache, model, toolUseIDs)
		if len(cached) == 0 {
			continue
		}
		messages[i].blocks = prependAnthropicBlocks(messages[i], cached)
		messages[i].contentText = nil
		messages[i].modified = true
		changed = true
	}
	return changed
}

func anthropicToolUseIDs(msg anthropicMessage) []string {
	var ids []string
	for _, block := range msg.blocks {
		if block.blockType == "tool_use" && block.toolUseID != "" {
			ids = append(ids, block.toolUseID)
		}
	}
	return dedupStrings(ids)
}

func lookupAnthropicThinking(cache *sessionCache, model string, toolUseIDs []string) []json.RawMessage {
	var cached []json.RawMessage
	for _, id := range toolUseIDs {
		blocks, negative, found := cache.lookupAnthropic(model, id)
		if !found || negative {
			continue
		}
		cached = append(cached, blocks...)
	}
	return dedupRawMessages(cached)
}

func prependAnthropicBlocks(msg anthropicMessage, prefix []json.RawMessage) []anthropicBlockInfo {
	existing := make([]json.RawMessage, 0, len(msg.blocks)+1)
	if msg.contentText != nil {
		existing = append(existing, mustJSON(anthropicTextBlock{Type: "text", Text: *msg.contentText}))
	} else {
		for _, block := range msg.blocks {
			existing = append(existing, block.raw)
		}
	}
	out := make([]anthropicBlockInfo, 0, len(prefix)+len(existing))
	for _, blockRaw := range prefix {
		out = append(out, parseAnthropicBlock(blockRaw))
	}
	for _, blockRaw := range existing {
		out = append(out, parseAnthropicBlock(blockRaw))
	}
	return out
}

func applyAnthropicTriggerB(messages []anthropicMessage, cache *sessionCache, model string) ([]anthropicMessage, bool) {
	deleted := make([]bool, len(messages))
	changed := false
	for i := 0; i < len(messages); i++ {
		if !isAnthropicSyntheticDrain(messages[i], cache, model) {
			continue
		}
		end := i + 1
		for end < len(messages) && messages[end].role == "user" {
			end++
		}
		if end == i+1 {
			continue
		}
		if !convertAnthropicSyntheticResults(messages[i], messages[i+1:end]) {
			continue
		}
		deleted[i] = true
		changed = true
	}
	if !changed {
		return messages, false
	}
	out := make([]anthropicMessage, 0, len(messages))
	for i, msg := range messages {
		if !deleted[i] {
			out = append(out, msg)
		}
	}
	return out, true
}

func isAnthropicSyntheticDrain(msg anthropicMessage, cache *sessionCache, model string) bool {
	if msg.role != "assistant" || messageHasThinkingBlock(msg) {
		return false
	}
	if strings.TrimSpace(anthropicMessageProse(msg)) != "" {
		return false
	}
	var ids []string
	var toolCount int
	for _, block := range msg.blocks {
		if block.blockType != "tool_use" {
			continue
		}
		toolCount++
		if block.toolUseID == "" || !isBackgroundDrainReader(block.toolUseName) {
			return false
		}
		ids = append(ids, block.toolUseID)
	}
	if toolCount == 0 {
		return false
	}
	return !cache.hasEntry(apiAnthropic, model, ids)
}

func anthropicMessageProse(msg anthropicMessage) string {
	if msg.contentText != nil {
		return *msg.contentText
	}
	var texts []string
	for _, block := range msg.blocks {
		if block.blockType == "text" {
			texts = append(texts, block.text)
		}
	}
	return strings.Join(texts, "\n")
}

func convertAnthropicSyntheticResults(assistant anthropicMessage, following []anthropicMessage) bool {
	wanted := make(map[string]struct{})
	for _, block := range assistant.blocks {
		if block.blockType == "tool_use" && block.toolUseID != "" {
			wanted[block.toolUseID] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return false
	}
	seen := make(map[string]struct{})
	var targets [][2]int
	for mi := range following {
		for bi, block := range following[mi].blocks {
			if block.blockType != "tool_result" {
				continue
			}
			if _, ok := wanted[block.toolResultID]; !ok {
				return false
			}
			if _, dup := seen[block.toolResultID]; dup {
				return false
			}
			seen[block.toolResultID] = struct{}{}
			targets = append(targets, [2]int{mi, bi})
		}
	}
	if len(seen) != len(wanted) || len(targets) != len(wanted) {
		return false
	}
	for _, target := range targets {
		mi, bi := target[0], target[1]
		block := following[mi].blocks[bi]
		replacement := parseAnthropicBlock(mustJSON(anthropicTextBlock{
			Type: "text",
			Text: formattedToolOutput(block.fields["content"]),
		}))
		following[mi].blocks[bi] = replacement
		following[mi].modified = true
		following[mi].contentText = nil
	}
	return true
}

type anthropicTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func coalesceAnthropicMessages(messages []anthropicMessage) []anthropicMessage {
	out := make([]anthropicMessage, 0, len(messages))
	for _, msg := range messages {
		if msg.role == "user" && len(out) > 0 && out[len(out)-1].role == "user" {
			merged := mergeAnthropicUserMessages(out[len(out)-1], msg)
			out[len(out)-1] = merged
			continue
		}
		out = append(out, msg)
	}
	return out
}

func mergeAnthropicUserMessages(first, second anthropicMessage) anthropicMessage {
	blocks := anthropicMessageBlocks(first)
	blocks = append(blocks, anthropicMessageBlocks(second)...)
	blocks = orderAnthropicToolResultsFirst(blocks)
	first.blocks = make([]anthropicBlockInfo, len(blocks))
	for i, blockRaw := range blocks {
		first.blocks[i] = parseAnthropicBlock(blockRaw)
	}
	first.contentText = nil
	first.modified = true
	return first
}

func anthropicMessageBlocks(msg anthropicMessage) []json.RawMessage {
	if msg.contentText != nil {
		return []json.RawMessage{mustJSON(anthropicTextBlock{Type: "text", Text: *msg.contentText})}
	}
	out := make([]json.RawMessage, 0, len(msg.blocks))
	for _, block := range msg.blocks {
		out = append(out, block.raw)
	}
	return out
}

func orderAnthropicToolResultsFirst(blocks []json.RawMessage) []json.RawMessage {
	toolResults := make([]json.RawMessage, 0, len(blocks))
	others := make([]json.RawMessage, 0, len(blocks))
	for _, blockRaw := range blocks {
		fields, ok := decodeObjectMap(blockRaw)
		if ok && objectString(fields, "type") == "tool_result" {
			toolResults = append(toolResults, blockRaw)
			continue
		}
		others = append(others, blockRaw)
	}
	return append(toolResults, others...)
}

func encodeAnthropicMessages(messages []anthropicMessage) (json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(messages))
	for _, msg := range messages {
		raw, err := encodeAnthropicMessage(msg)
		if err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return encodeRawArray(out)
}

func encodeAnthropicMessage(msg anthropicMessage) (json.RawMessage, error) {
	if !msg.modified {
		return msg.raw, nil
	}
	blocks := anthropicMessageBlocks(msg)
	if msg.role == "user" {
		blocks = orderAnthropicToolResultsFirst(blocks)
	}
	contentRaw, err := encodeRawArray(blocks)
	if err != nil {
		return nil, err
	}
	ordered := msg.ordered
	if len(ordered) == 0 {
		ordered = []jsonField{{Key: "role", Value: mustJSON(msg.role)}}
	}
	replaced := false
	for i := range ordered {
		if ordered[i].Key == "content" {
			ordered[i].Value = contentRaw
			replaced = true
		}
	}
	if !replaced {
		ordered = append(ordered, jsonField{Key: "content", Value: contentRaw})
	}
	out, err := marshalOrderedObject(ordered)
	if err != nil {
		return nil, err
	}
	return out, nil
}

type anthropicStreamBlock struct {
	blockType string
	thinking  strings.Builder
	signature strings.Builder
	data      string
	toolUseID string
	stopped   bool
}

type anthropicObserver struct {
	cache          *sessionCache
	model          string
	blocks         map[int]*anthropicStreamBlock
	order          []int
	toolUseIDs     []string
	sawMessageStop bool
	jsonMode       bool
	jsonThinking   []json.RawMessage
	finished       bool
}

func newAnthropicObserver(cache *sessionCache, model string) *anthropicObserver {
	return &anthropicObserver{
		cache:  cache,
		model:  model,
		blocks: make(map[int]*anthropicStreamBlock),
	}
}

func (o *anthropicObserver) ObserveSSE(data []byte) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
		return
	}
	fields, ok := decodeObjectMap(trimmed)
	if !ok {
		return
	}
	switch objectString(fields, "type") {
	case "message_start":
		o.observeMessageStart(fields)
	case "content_block_start":
		o.observeBlockStart(fields)
	case "content_block_delta":
		o.observeBlockDelta(fields)
	case "content_block_stop":
		if idx, ok := objectInt(fields, "index"); ok {
			if block := o.blocks[idx]; block != nil {
				block.stopped = true
			}
		}
	case "message_stop":
		o.sawMessageStop = true
	}
}

func (o *anthropicObserver) ObserveJSON(body []byte) {
	o.jsonMode = true
	fields, ok := decodeObjectMap(body)
	if !ok {
		return
	}
	if o.model == "" {
		o.model = objectString(fields, "model")
	}
	contentRaw, ok := objectRaw(fields, "content")
	if !ok {
		return
	}
	rawBlocks, ok := decodeRawArray(contentRaw)
	if !ok {
		return
	}
	for _, rawBlock := range rawBlocks {
		blockFields, ok := decodeObjectMap(rawBlock)
		if !ok {
			continue
		}
		switch objectString(blockFields, "type") {
		case "thinking":
			if objectString(blockFields, "signature") != "" {
				o.jsonThinking = append(o.jsonThinking, append(json.RawMessage(nil), rawBlock...))
			}
		case "redacted_thinking":
			if objectString(blockFields, "data") != "" {
				o.jsonThinking = append(o.jsonThinking, append(json.RawMessage(nil), rawBlock...))
			}
		case "tool_use":
			o.addToolUseID(objectString(blockFields, "id"))
		}
	}
}

func (o *anthropicObserver) observeMessageStart(fields map[string]json.RawMessage) {
	messageRaw, ok := objectRaw(fields, "message")
	if !ok || o.model != "" {
		return
	}
	messageFields, ok := decodeObjectMap(messageRaw)
	if ok {
		o.model = objectString(messageFields, "model")
	}
}

func (o *anthropicObserver) observeBlockStart(fields map[string]json.RawMessage) {
	idx, ok := objectInt(fields, "index")
	if !ok {
		return
	}
	blockRaw, ok := objectRaw(fields, "content_block")
	if !ok {
		return
	}
	blockFields, ok := decodeObjectMap(blockRaw)
	if !ok {
		return
	}
	block := &anthropicStreamBlock{blockType: objectString(blockFields, "type")}
	switch block.blockType {
	case "thinking":
		block.thinking.WriteString(objectString(blockFields, "thinking"))
		block.signature.WriteString(objectString(blockFields, "signature"))
	case "redacted_thinking":
		block.data = objectString(blockFields, "data")
	case "tool_use":
		block.toolUseID = objectString(blockFields, "id")
		o.addToolUseID(block.toolUseID)
	}
	if _, exists := o.blocks[idx]; !exists {
		o.order = append(o.order, idx)
	}
	o.blocks[idx] = block
}

func (o *anthropicObserver) observeBlockDelta(fields map[string]json.RawMessage) {
	idx, ok := objectInt(fields, "index")
	if !ok {
		return
	}
	block := o.blocks[idx]
	if block == nil {
		return
	}
	deltaRaw, ok := objectRaw(fields, "delta")
	if !ok {
		return
	}
	deltaFields, ok := decodeObjectMap(deltaRaw)
	if !ok {
		return
	}
	switch objectString(deltaFields, "type") {
	case "thinking_delta":
		block.thinking.WriteString(objectString(deltaFields, "thinking"))
	case "signature_delta":
		block.signature.WriteString(objectString(deltaFields, "signature"))
	}
}

func (o *anthropicObserver) addToolUseID(id string) {
	if id != "" {
		o.toolUseIDs = append(o.toolUseIDs, id)
	}
}

func (o *anthropicObserver) Finish() {
	if o.finished {
		return
	}
	o.finished = true
	toolUseIDs := dedupStrings(o.toolUseIDs)
	if o.jsonMode {
		if len(o.jsonThinking) > 0 {
			o.cache.addAnthropic(o.model, toolUseIDs, o.jsonThinking)
		} else if len(toolUseIDs) > 0 {
			o.cache.addAnthropic(o.model, toolUseIDs, nil)
		}
		return
	}
	thinking := o.finalizeStreamBlocks()
	if len(thinking) > 0 {
		o.cache.addAnthropic(o.model, toolUseIDs, thinking)
		return
	}
	if o.sawMessageStop && len(toolUseIDs) > 0 {
		o.cache.addAnthropic(o.model, toolUseIDs, nil)
	}
}

func (o *anthropicObserver) finalizeStreamBlocks() []json.RawMessage {
	indices := append([]int(nil), o.order...)
	sort.Ints(indices)
	var thinking []json.RawMessage
	for _, idx := range indices {
		block := o.blocks[idx]
		if block == nil || (!block.stopped && !o.sawMessageStop) {
			continue
		}
		if block.blockType == "thinking" && block.signature.Len() > 0 {
			thinking = append(thinking, mustJSON(struct {
				Type      string `json:"type"`
				Thinking  string `json:"thinking"`
				Signature string `json:"signature"`
			}{Type: "thinking", Thinking: block.thinking.String(), Signature: block.signature.String()}))
		}
		if block.blockType == "redacted_thinking" && block.data != "" {
			thinking = append(thinking, mustJSON(struct {
				Type string `json:"type"`
				Data string `json:"data"`
			}{Type: "redacted_thinking", Data: block.data}))
		}
	}
	return dedupRawMessages(thinking)
}
