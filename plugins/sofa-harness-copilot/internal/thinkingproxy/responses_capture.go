package thinkingproxy

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
)

type capturedResponsesItem struct {
	outputIndex int
	hasIndex    bool
	itemID      string
	itemType    string
	raw         json.RawMessage
}

type responsesCapture struct {
	cache         *sessionCache
	model         string
	items         []*capturedResponsesItem
	byIndex       map[int]*capturedResponsesItem
	byID          map[string]*capturedResponsesItem
	deltasByIndex map[int]string
	deltasByID    map[string]string
	committed     bool
}

func newResponsesCapture(cache *sessionCache, model string) *responsesCapture {
	return &responsesCapture{
		cache:         cache,
		model:         strings.TrimSpace(model),
		byIndex:       make(map[int]*capturedResponsesItem),
		byID:          make(map[string]*capturedResponsesItem),
		deltasByIndex: make(map[int]string),
		deltasByID:    make(map[string]string),
	}
}

func (c *responsesCapture) onEvent(event string, data []byte) {
	obj, ok := decodeRawObject(data)
	if !ok {
		return
	}
	eventType := strings.TrimSpace(event)
	if eventType == "" || eventType == "message" {
		eventType = strings.TrimSpace(rawStringField(obj, "type"))
	}
	switch eventType {
	case "response.output_item.done":
		c.captureDoneItem(obj)
	case "response.reasoning_text.delta":
		c.captureDelta(obj)
	case "response.completed":
		c.captureCompleted(obj)
	case "response.created":
		c.captureResponseMeta(obj)
	}
}

func (c *responsesCapture) onJSON(body []byte) {
	obj, ok := decodeRawObject(body)
	if !ok {
		return
	}
	c.setResponseModel(rawStringField(obj, "model"))
	outputs, ok := decodeRawArray(obj["output"])
	if !ok {
		return
	}
	for index, item := range outputs {
		c.addItem(index, true, item)
	}
	c.commitWithStatus(responseStatusCompleted(obj))
}

func (c *responsesCapture) finish() {}

func (c *responsesCapture) captureDoneItem(obj map[string]json.RawMessage) {
	index, hasIndex := rawIntField(obj, "output_index")
	itemRaw, ok := obj["item"]
	if !ok {
		return
	}
	c.addItem(index, hasIndex, itemRaw)
}

func (c *responsesCapture) captureDelta(obj map[string]json.RawMessage) {
	delta := rawStringField(obj, "delta")
	if delta == "" {
		return
	}
	index, hasIndex := rawIntField(obj, "output_index")
	itemID := strings.TrimSpace(rawStringField(obj, "item_id"))
	if hasIndex {
		c.deltasByIndex[index] += delta
	}
	if itemID != "" {
		c.deltasByID[itemID] += delta
	}
	if !hasIndex && itemID == "" {
		c.deltasByIndex[0] += delta
	}
}

func (c *responsesCapture) captureCompleted(obj map[string]json.RawMessage) {
	respRaw, ok := obj["response"]
	if !ok {
		return
	}
	respObj, ok := decodeRawObject(respRaw)
	if !ok {
		return
	}
	c.setResponseModel(rawStringField(respObj, "model"))
	if outputs, ok := decodeRawArray(respObj["output"]); ok {
		for index, item := range outputs {
			c.addItem(index, true, item)
		}
	}
	c.commitWithStatus(responseStatusCompleted(respObj))
}

func (c *responsesCapture) captureResponseMeta(obj map[string]json.RawMessage) {
	respRaw, ok := obj["response"]
	if !ok {
		return
	}
	respObj, ok := decodeRawObject(respRaw)
	if !ok {
		return
	}
	c.setResponseModel(rawStringField(respObj, "model"))
}

func (c *responsesCapture) setResponseModel(model string) {
	model = strings.TrimSpace(model)
	if model == "" || c.model != "" {
		return
	}
	c.model = model
}

func responseStatusCompleted(obj map[string]json.RawMessage) bool {
	status := strings.TrimSpace(rawStringField(obj, "status"))
	return status == "" || strings.EqualFold(status, "completed")
}

func (c *responsesCapture) addItem(outputIndex int, hasIndex bool, raw json.RawMessage) {
	obj, ok := decodeRawObject(raw)
	if !ok {
		return
	}
	itemID := strings.TrimSpace(rawStringField(obj, "id"))
	itemType := strings.TrimSpace(rawStringField(obj, "type"))
	var existing *capturedResponsesItem
	if hasIndex {
		existing = c.byIndex[outputIndex]
	}
	if existing == nil && itemID != "" {
		existing = c.byID[itemID]
	}
	if existing != nil {
		if hasIndex {
			existing.outputIndex = outputIndex
			existing.hasIndex = true
		}
		mergeCapturedResponsesItem(existing, raw, itemID, itemType)
		c.registerItem(existing)
		return
	}
	item := &capturedResponsesItem{
		outputIndex: outputIndex,
		hasIndex:    hasIndex,
		itemID:      itemID,
		itemType:    itemType,
		raw:         cloneRaw(raw),
	}
	c.items = append(c.items, item)
	c.registerItem(item)
}

func mergeCapturedResponsesItem(existing *capturedResponsesItem, raw json.RawMessage, itemID, itemType string) {
	if existing.itemID == "" {
		existing.itemID = itemID
	}
	if existing.itemType == "" {
		existing.itemType = itemType
	}
	if existing.itemType == "reasoning" || itemType == "reasoning" {
		existing.raw = mergeCapturedReasoningRaw(existing.raw, raw)
	}
}

func mergeCapturedReasoningRaw(existingRaw, incomingRaw json.RawMessage) json.RawMessage {
	existingObj, existingOK := decodeRawObject(existingRaw)
	incomingObj, incomingOK := decodeRawObject(incomingRaw)
	if !incomingOK {
		return existingRaw
	}
	if !existingOK {
		return cloneRaw(incomingRaw)
	}
	merged := make(map[string]json.RawMessage, len(existingObj)+len(incomingObj))
	for key, value := range existingObj {
		merged[key] = value
	}
	for key, value := range incomingObj {
		if key == "content" && reasoningItemHasContent(existingObj) && !reasoningItemHasContent(incomingObj) {
			continue
		}
		merged[key] = value
	}
	return marshalRawObject(merged)
}

func (c *responsesCapture) registerItem(item *capturedResponsesItem) {
	if item.hasIndex {
		c.byIndex[item.outputIndex] = item
	}
	if item.itemID != "" {
		c.byID[item.itemID] = item
	}
}

func (c *responsesCapture) commit() {
	c.commitWithStatus(true)
}

func (c *responsesCapture) commitWithStatus(completed bool) {
	if c.committed {
		return
	}
	c.committed = true
	reasoningItems, callIDs := c.collectCommittedItems()
	if c.cache == nil {
		return
	}
	if len(reasoningItems) > 0 {
		c.cache.rememberModelReasoning(protocolResponses, c.model, reasoningItems)
	}
	if len(callIDs) == 0 {
		return
	}
	negative := len(reasoningItems) == 0
	if negative && !completed {
		return
	}
	c.cache.rememberTurn(protocolResponses, c.model, callIDs, reasoningItems, negative)
}

func (c *responsesCapture) collectCommittedItems() ([]json.RawMessage, []string) {
	items := append([]*capturedResponsesItem(nil), c.items...)
	slices.SortStableFunc(items, compareCapturedResponsesItems)
	var reasoningItems []json.RawMessage
	var callIDs []string
	for _, item := range items {
		switch item.itemType {
		case "reasoning":
			raw := cloneRaw(item.raw)
			if text := c.deltaTextFor(item); strings.TrimSpace(text) != "" {
				raw = backfillReasoningItem(raw, text)
			}
			reasoningItems = append(reasoningItems, raw)
		case "function_call":
			obj, ok := decodeRawObject(item.raw)
			if !ok {
				continue
			}
			if callID := strings.TrimSpace(rawStringField(obj, "call_id")); callID != "" {
				callIDs = append(callIDs, callID)
			}
		}
	}
	return reasoningItems, callIDs
}

func compareCapturedResponsesItems(a, b *capturedResponsesItem) int {
	switch {
	case a.hasIndex && b.hasIndex:
		return cmp.Compare(a.outputIndex, b.outputIndex)
	case a.hasIndex:
		return -1
	case b.hasIndex:
		return 1
	default:
		return 0
	}
}

func (c *responsesCapture) deltaTextFor(item *capturedResponsesItem) string {
	if item.hasIndex {
		if text := c.deltasByIndex[item.outputIndex]; text != "" {
			return text
		}
	}
	if item.itemID != "" {
		return c.deltasByID[item.itemID]
	}
	return ""
}

func backfillReasoningItem(raw json.RawMessage, text string) json.RawMessage {
	obj, ok := decodeRawObject(raw)
	if !ok {
		return raw
	}
	if reasoningItemHasContent(obj) {
		return raw
	}
	contentRaw, err := json.Marshal([]json.RawMessage{makeTextBlock("reasoning_text", text)})
	if err != nil {
		return raw
	}
	obj["content"] = contentRaw
	return marshalRawObject(obj)
}
