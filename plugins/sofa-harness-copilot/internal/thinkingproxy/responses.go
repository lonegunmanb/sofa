package thinkingproxy

import (
	"bytes"
	"encoding/json"
	"strings"
)

var backgroundDrainReaders = map[string]struct{}{
	"read_bash":        {},
	"read_powershell":  {},
	"read_shell":       {},
	"read_async_shell": {},
	"shell_output":     {},
	"read_agent":       {},
}

func isBackgroundDrainReader(name string) bool {
	_, ok := backgroundDrainReaders[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

type responsesItemKind int

const (
	responsesDelimiter responsesItemKind = iota
	responsesReasoning
	responsesAssistantMessage
	responsesFunctionCall
	responsesBuiltinCall
)

type responsesInputItem struct {
	raw      json.RawMessage
	fields   map[string]json.RawMessage
	itemType string
	kind     responsesItemKind
	callID   string
	name     string
	prose    string
}

type responsesGroup struct {
	start int
	end   int
}

func parseResponsesItems(rawItems []json.RawMessage) []responsesInputItem {
	items := make([]responsesInputItem, len(rawItems))
	for i, raw := range rawItems {
		items[i] = parseResponsesItem(raw)
	}
	return items
}

func parseResponsesItem(raw json.RawMessage) responsesInputItem {
	item := responsesInputItem{raw: raw, kind: responsesDelimiter}
	fields, ok := decodeObjectMap(raw)
	if !ok {
		return item
	}
	item.fields = fields
	item.itemType = objectString(fields, "type")
	role := objectString(fields, "role")
	switch {
	case item.itemType == "reasoning":
		item.kind = responsesReasoning
	case (item.itemType == "message" || item.itemType == "") && role == "assistant":
		item.kind = responsesAssistantMessage
		item.prose = responsesMessageProse(fields["content"])
	case item.itemType == "function_call":
		item.kind = responsesFunctionCall
		item.callID = objectString(fields, "call_id")
		if item.callID == "" {
			item.callID = objectString(fields, "id")
		}
		item.name = objectString(fields, "name")
	case isResponsesBuiltinCallType(item.itemType):
		item.kind = responsesBuiltinCall
	}
	return item
}

func isResponsesBuiltinCallType(itemType string) bool {
	if itemType == "" || itemType == "function_call" {
		return false
	}
	switch itemType {
	case "web_search_call", "mcp_call", "custom_tool_call", "local_shell_call":
		return true
	default:
		return strings.HasSuffix(itemType, "_call")
	}
}

func responsesMessageProse(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if text, ok := rawString(raw); ok {
		return text
	}
	parts, ok := decodeRawArray(raw)
	if !ok {
		return ""
	}
	var texts []string
	for _, part := range parts {
		fields, ok := decodeObjectMap(part)
		if !ok {
			continue
		}
		if text := objectString(fields, "text"); strings.TrimSpace(text) != "" {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "\n")
}

func splitResponsesGroups(items []responsesInputItem, cache *sessionCache, model string) []responsesGroup {
	groups := make([]responsesGroup, 0, 8)
	for i := 0; i < len(items); {
		if !isResponsesGroupable(items[i].kind) {
			i++
			continue
		}
		end := i + 1
		for end < len(items) && isResponsesGroupable(items[end].kind) {
			end++
		}
		splitAt := findResponsesDrainSplit(items, i, end, cache, model)
		if splitAt > i && splitAt < end {
			groups = append(groups, responsesGroup{start: i, end: splitAt}, responsesGroup{start: splitAt, end: end})
		} else {
			groups = append(groups, responsesGroup{start: i, end: end})
		}
		i = end
	}
	return groups
}

func isResponsesGroupable(kind responsesItemKind) bool {
	return kind == responsesReasoning || kind == responsesAssistantMessage ||
		kind == responsesFunctionCall || kind == responsesBuiltinCall
}

func findResponsesDrainSplit(items []responsesInputItem, start, end int, cache *sessionCache, model string) int {
	for k := end - 2; k >= start; k-- {
		if items[k].kind != responsesAssistantMessage || strings.TrimSpace(items[k].prose) != "" {
			continue
		}
		if responsesSuffixIsUncachedDrains(items[k+1:end], cache, model) {
			return k + 1
		}
	}
	return end
}

func responsesSuffixIsUncachedDrains(items []responsesInputItem, cache *sessionCache, model string) bool {
	if len(items) == 0 {
		return false
	}
	for _, item := range items {
		if item.kind != responsesFunctionCall || item.callID == "" || !isBackgroundDrainReader(item.name) {
			return false
		}
		if cache.hasEntry(apiResponses, model, []string{item.callID}) {
			return false
		}
	}
	return true
}

type responsesGroupSummary struct {
	functionCalls  []responsesInputItem
	builtinCalls   []responsesInputItem
	proseEmpty     bool
	hasReasoning   bool
	hasToolCalls   bool
	syntheticDrain bool
}

func summarizeResponsesGroup(items []responsesInputItem, group responsesGroup) responsesGroupSummary {
	summary := responsesGroupSummary{proseEmpty: true}
	for i := group.start; i < group.end; i++ {
		item := items[i]
		switch item.kind {
		case responsesReasoning:
			summary.hasReasoning = true
		case responsesAssistantMessage:
			if strings.TrimSpace(item.prose) != "" {
				summary.proseEmpty = false
			}
		case responsesFunctionCall:
			summary.functionCalls = append(summary.functionCalls, item)
		case responsesBuiltinCall:
			summary.builtinCalls = append(summary.builtinCalls, item)
		}
	}
	summary.hasToolCalls = len(summary.functionCalls) > 0 || len(summary.builtinCalls) > 0
	summary.syntheticDrain = !summary.hasReasoning && summary.proseEmpty &&
		len(summary.functionCalls) > 0 && len(summary.builtinCalls) == 0 &&
		allBackgroundDrainCalls(summary.functionCalls)
	return summary
}

func allBackgroundDrainCalls(calls []responsesInputItem) bool {
	if len(calls) == 0 {
		return false
	}
	for _, call := range calls {
		if !isBackgroundDrainReader(call.name) {
			return false
		}
	}
	return true
}

func repairResponsesRequest(raw []byte, cache *sessionCache) ([]byte, bool) {
	fields, ok := parseOrderedObject(raw)
	if !ok {
		return raw, false
	}
	model := orderedString(fields, "model")
	if responsesEffortDisabled(fields) {
		return raw, false
	}
	inputRaw, ok := orderedFieldRaw(fields, "input")
	if !ok {
		return raw, false
	}
	rawItems, ok := decodeRawArray(inputRaw)
	if !ok {
		return raw, false
	}
	items := parseResponsesItems(rawItems)
	groups := splitResponsesGroups(items, cache, model)
	if !responsesThinkingActive(fields, items, groups, cache, model) {
		return raw, false
	}
	reasoningIDs := collectResponsesReasoningIDs(items)
	out, changed := applyResponsesRepairs(items, groups, cache, model, reasoningIDs)
	if !changed {
		return raw, false
	}
	newInput, err := encodeRawArray(out)
	if err != nil {
		return raw, false
	}
	updated, ok := replaceOrderedField(fields, "input", newInput)
	if !ok {
		return raw, false
	}
	return updated, true
}

func responsesEffortDisabled(fields []jsonField) bool {
	reasoningRaw, ok := orderedFieldRaw(fields, "reasoning")
	if !ok {
		return false
	}
	reasoningFields, ok := decodeObjectMap(reasoningRaw)
	if !ok {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(objectString(reasoningFields, "effort")), "none")
}

func responsesEffortActive(fields []jsonField) bool {
	reasoningRaw, ok := orderedFieldRaw(fields, "reasoning")
	if !ok {
		return false
	}
	_, ok = decodeObjectMap(reasoningRaw)
	return ok
}

func responsesThinkingActive(fields []jsonField, items []responsesInputItem, groups []responsesGroup, cache *sessionCache, model string) bool {
	if responsesEffortActive(fields) || cache.hasObserved(apiResponses, model) {
		return true
	}
	for _, item := range items {
		if item.kind == responsesReasoning {
			return true
		}
	}
	for _, group := range groups {
		if summarizeResponsesGroup(items, group).syntheticDrain {
			return true
		}
	}
	return false
}

func collectResponsesReasoningIDs(items []responsesInputItem) map[string]struct{} {
	ids := make(map[string]struct{})
	for _, item := range items {
		if item.kind != responsesReasoning {
			continue
		}
		if id := objectString(item.fields, "id"); id != "" {
			ids[id] = struct{}{}
		}
	}
	return ids
}

func applyResponsesRepairs(items []responsesInputItem, groups []responsesGroup, cache *sessionCache, model string, reasoningIDs map[string]struct{}) ([]json.RawMessage, bool) {
	groupByStart := make(map[int]responsesGroup, len(groups))
	for _, group := range groups {
		groupByStart[group.start] = group
	}
	out := make([]json.RawMessage, 0, len(items))
	changed := false
	for i := 0; i < len(items); {
		group, ok := groupByStart[i]
		if !ok {
			out = append(out, items[i].raw)
			i++
			continue
		}
		result, next, didChange := repairResponsesGroup(items, group, cache, model, reasoningIDs)
		out = append(out, result...)
		changed = changed || didChange
		i = next
	}
	return out, changed
}

func repairResponsesGroup(items []responsesInputItem, group responsesGroup, cache *sessionCache, model string, reasoningIDs map[string]struct{}) ([]json.RawMessage, int, bool) {
	original := rawSlice(items, group.start, group.end)
	summary := summarizeResponsesGroup(items, group)
	if !summary.hasToolCalls || summary.hasReasoning {
		return original, group.end, false
	}
	callIDs := responsesCallIDs(summary.functionCalls)
	if cache.hasNegative(apiResponses, model, callIDs) {
		return original, group.end, false
	}
	if cached := lookupResponsesReasoning(cache, model, summary.functionCalls, reasoningIDs); len(cached) > 0 {
		return append(cached, original...), group.end, true
	}
	if summary.syntheticDrain {
		if folded, consume, ok := foldResponsesSyntheticDrain(items, group, summary.functionCalls); ok {
			return []json.RawMessage{folded}, consume, true
		}
		return original, group.end, false
	}
	if fallback, ok := responsesRule3Fallback(items, group, cache, model); ok {
		return append([]json.RawMessage{fallback}, original...), group.end, true
	}
	return original, group.end, false
}

func rawSlice(items []responsesInputItem, start, end int) []json.RawMessage {
	out := make([]json.RawMessage, 0, end-start)
	for i := start; i < end; i++ {
		out = append(out, items[i].raw)
	}
	return out
}

func responsesCallIDs(calls []responsesInputItem) []string {
	ids := make([]string, 0, len(calls))
	for _, call := range calls {
		if call.callID != "" {
			ids = append(ids, call.callID)
		}
	}
	return ids
}

func lookupResponsesReasoning(cache *sessionCache, model string, calls []responsesInputItem, existingIDs map[string]struct{}) []json.RawMessage {
	var cached []json.RawMessage
	for _, call := range calls {
		items, negative, found := cache.lookupResponses(model, call.callID)
		if !found || negative {
			continue
		}
		cached = append(cached, items...)
	}
	cached = dedupRawMessages(cached)
	out := make([]json.RawMessage, 0, len(cached))
	for _, item := range cached {
		id := rawReasoningID(item)
		if id != "" {
			if _, exists := existingIDs[id]; exists {
				continue
			}
			existingIDs[id] = struct{}{}
		}
		out = append(out, item)
	}
	return out
}

func rawReasoningID(raw json.RawMessage) string {
	fields, ok := decodeObjectMap(raw)
	if !ok {
		return ""
	}
	return objectString(fields, "id")
}

func foldResponsesSyntheticDrain(items []responsesInputItem, group responsesGroup, calls []responsesInputItem) (json.RawMessage, int, bool) {
	outputEnd := group.end
	for outputEnd < len(items) && items[outputEnd].itemType == "function_call_output" {
		outputEnd++
	}
	outputs := items[group.end:outputEnd]
	if len(outputs) != len(calls) || len(outputs) == 0 {
		return nil, group.end, false
	}
	byCall := make(map[string]responsesInputItem, len(outputs))
	for _, output := range outputs {
		callID := objectString(output.fields, "call_id")
		if callID == "" {
			return nil, group.end, false
		}
		if _, dup := byCall[callID]; dup {
			return nil, group.end, false
		}
		byCall[callID] = output
	}
	texts := make([]string, 0, len(calls))
	for _, call := range calls {
		output, ok := byCall[call.callID]
		if !ok {
			return nil, group.end, false
		}
		texts = append(texts, formattedToolOutput(output.fields["output"]))
	}
	folded, err := buildResponsesUserMessage(strings.Join(texts, "\n"))
	if err != nil {
		return nil, group.end, false
	}
	return folded, outputEnd, true
}

type responsesUserContentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type responsesUserMessage struct {
	Role    string                     `json:"role"`
	Content []responsesUserContentPart `json:"content"`
}

func buildResponsesUserMessage(text string) (json.RawMessage, error) {
	if strings.TrimSpace(text) == "" {
		text = "(empty)"
	}
	return json.Marshal(responsesUserMessage{
		Role:    "user",
		Content: []responsesUserContentPart{{Type: "input_text", Text: text}},
	})
}

func formattedToolOutput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "(empty)"
	}
	if text, ok := rawString(raw); ok {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			return "(empty)"
		}
		return trimmed
	}
	if parts, ok := decodeRawArray(raw); ok {
		var texts []string
		for _, part := range parts {
			if text, ok := rawString(part); ok {
				if trimmed := strings.TrimSpace(text); trimmed != "" {
					texts = append(texts, trimmed)
				}
				continue
			}
			fields, ok := decodeObjectMap(part)
			if !ok {
				continue
			}
			if trimmed := strings.TrimSpace(objectString(fields, "text")); trimmed != "" {
				texts = append(texts, trimmed)
			}
		}
		if joined := strings.Join(texts, "\n"); strings.TrimSpace(joined) != "" {
			return joined
		}
		return "(empty)"
	}
	fields, ok := decodeObjectMap(raw)
	if ok {
		if trimmed := strings.TrimSpace(objectString(fields, "text")); trimmed != "" {
			return trimmed
		}
	}
	return "(empty)"
}

func responsesRule3Fallback(items []responsesInputItem, group responsesGroup, cache *sessionCache, model string) (json.RawMessage, bool) {
	for i := group.start - 1; i >= 0; i-- {
		if items[i].kind == responsesReasoning && reasoningHasPlainText(items[i].raw) {
			return cloneReasoningForFallback(items[i].raw)
		}
	}
	for i := group.end; i < len(items); i++ {
		if items[i].kind == responsesReasoning && reasoningHasPlainText(items[i].raw) {
			return cloneReasoningForFallback(items[i].raw)
		}
	}
	if raw, ok := cache.fallbackResponsesReasoning(model); ok {
		return cloneReasoningForFallback(raw)
	}
	return nil, false
}

func reasoningHasPlainText(raw json.RawMessage) bool {
	fields, ok := decodeObjectMap(raw)
	if !ok || objectString(fields, "type") != "reasoning" {
		return false
	}
	contentRaw, ok := objectRaw(fields, "content")
	if !ok {
		return false
	}
	parts, ok := decodeRawArray(contentRaw)
	if !ok || len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		partFields, ok := decodeObjectMap(part)
		if !ok || objectString(partFields, "type") != "reasoning_text" {
			continue
		}
		if text := objectString(partFields, "text"); strings.TrimSpace(text) != "" {
			return true
		}
	}
	return false
}

func cloneReasoningForFallback(raw json.RawMessage) (json.RawMessage, bool) {
	fields, ok := decodeObjectMap(raw)
	if !ok {
		return nil, false
	}
	contentRaw, ok := objectRaw(fields, "content")
	if !ok {
		return nil, false
	}
	summaryRaw, ok := objectRaw(fields, "summary")
	if !ok {
		summaryRaw = json.RawMessage("[]")
	}
	ordered := []jsonField{
		{Key: "type", Value: json.RawMessage(`"reasoning"`)},
		{Key: "summary", Value: summaryRaw},
		{Key: "content", Value: contentRaw},
	}
	cloned, err := marshalOrderedObject(ordered)
	if err != nil {
		return nil, false
	}
	return cloned, true
}

func orderedFieldRaw(fields []jsonField, key string) (json.RawMessage, bool) {
	for i := len(fields) - 1; i >= 0; i-- {
		if fields[i].Key == key {
			trimmed := bytes.TrimSpace(fields[i].Value)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				return nil, false
			}
			return fields[i].Value, true
		}
	}
	return nil, false
}

func orderedString(fields []jsonField, key string) string {
	raw, ok := orderedFieldRaw(fields, key)
	if !ok {
		return ""
	}
	value, ok := rawString(raw)
	if !ok {
		return ""
	}
	return value
}

func replaceOrderedField(fields []jsonField, key string, value json.RawMessage) ([]byte, bool) {
	replaced := false
	updated := make([]jsonField, len(fields))
	copy(updated, fields)
	for i := range updated {
		if updated[i].Key == key {
			updated[i].Value = value
			replaced = true
		}
	}
	if !replaced {
		updated = append(updated, jsonField{Key: key, Value: value})
	}
	out, err := marshalOrderedObject(updated)
	if err != nil {
		return nil, false
	}
	return out, true
}

type observedResponsesItem struct {
	itemType         string
	id               string
	callID           string
	name             string
	raw              json.RawMessage
	outputIndex      *int
	summary          json.RawMessage
	content          json.RawMessage
	encryptedContent string
	deltas           strings.Builder
}

type responsesObserver struct {
	cache        *sessionCache
	model        string
	items        []*observedResponsesItem
	byIndex      map[int]*observedResponsesItem
	byID         map[string]*observedResponsesItem
	pendingByID  map[string]*strings.Builder
	pendingByIdx map[int]*strings.Builder
	sawCompleted bool
	finished     bool
}

func newResponsesObserver(cache *sessionCache, model string) *responsesObserver {
	return &responsesObserver{
		cache:        cache,
		model:        model,
		byIndex:      make(map[int]*observedResponsesItem),
		byID:         make(map[string]*observedResponsesItem),
		pendingByID:  make(map[string]*strings.Builder),
		pendingByIdx: make(map[int]*strings.Builder),
	}
}

func (o *responsesObserver) ObserveSSE(data []byte) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
		return
	}
	fields, ok := decodeObjectMap(trimmed)
	if !ok {
		return
	}
	switch objectString(fields, "type") {
	case "response.output_item.done":
		itemRaw, ok := objectRaw(fields, "item")
		if !ok {
			return
		}
		idx, hasIdx := objectInt(fields, "output_index")
		if hasIdx {
			o.upsertItem(itemRaw, &idx)
		} else {
			o.upsertItem(itemRaw, nil)
		}
	case "response.completed":
		o.sawCompleted = true
		responseRaw := data
		if wrapped, ok := objectRaw(fields, "response"); ok {
			responseRaw = wrapped
		}
		o.observeResponseObject(responseRaw)
	case "response.reasoning_text.delta":
		o.observeDelta(fields)
	}
}

func (o *responsesObserver) ObserveJSON(body []byte) {
	o.sawCompleted = true
	o.observeResponseObject(body)
}

func (o *responsesObserver) observeResponseObject(raw []byte) {
	fields, ok := decodeObjectMap(raw)
	if !ok {
		return
	}
	if o.model == "" {
		o.model = objectString(fields, "model")
	}
	outputRaw, ok := objectRaw(fields, "output")
	if !ok {
		return
	}
	items, ok := decodeRawArray(outputRaw)
	if !ok {
		return
	}
	for i, itemRaw := range items {
		idx := i
		o.upsertItem(itemRaw, &idx)
	}
}

func (o *responsesObserver) upsertItem(raw json.RawMessage, idx *int) {
	fields, ok := decodeObjectMap(raw)
	if !ok {
		return
	}
	itemType := objectString(fields, "type")
	id := objectString(fields, "id")
	target := o.findTarget(id, idx)
	if target == nil {
		target = &observedResponsesItem{}
		o.items = append(o.items, target)
	}
	target.itemType = firstNonEmpty(itemType, target.itemType)
	target.id = firstNonEmpty(id, target.id)
	target.callID = firstNonEmpty(objectString(fields, "call_id"), target.callID)
	target.name = firstNonEmpty(objectString(fields, "name"), target.name)
	target.encryptedContent = firstNonEmpty(objectString(fields, "encrypted_content"), target.encryptedContent)
	if summary, ok := objectRaw(fields, "summary"); ok {
		if target.summary == nil || !isJSONEmptyArray(target.summary) {
			target.summary = summary
		}
	}
	if content, ok := objectRaw(fields, "content"); ok {
		if target.content == nil || !isJSONEmptyArray(target.content) {
			target.content = content
		}
	}
	o.updateIndexes(target, idx)
	if len(raw) > 0 {
		target.raw = preferReasoningRaw(target.raw, raw, target.itemType)
	}
	o.attachPendingDeltas(target)
}

func (o *responsesObserver) findTarget(id string, idx *int) *observedResponsesItem {
	if id != "" {
		if target := o.byID[id]; target != nil {
			return target
		}
	}
	if idx != nil {
		if target := o.byIndex[*idx]; target != nil {
			return target
		}
	}
	return nil
}

func (o *responsesObserver) updateIndexes(target *observedResponsesItem, idx *int) {
	if target.id != "" {
		o.byID[target.id] = target
	}
	if idx != nil {
		if target.outputIndex != nil && *target.outputIndex != *idx && o.byIndex[*target.outputIndex] == target {
			delete(o.byIndex, *target.outputIndex)
		}
		target.outputIndex = idx
		o.byIndex[*idx] = target
	}
}

func preferReasoningRaw(existing, incoming json.RawMessage, itemType string) json.RawMessage {
	if len(existing) == 0 {
		return incoming
	}
	if itemType != "reasoning" {
		return existing
	}
	return preferReasoningPayload(existing, incoming)
}

func preferReasoningPayload(existing, incoming json.RawMessage) json.RawMessage {
	existingHasText := reasoningHasPlainText(existing)
	incomingHasText := reasoningHasPlainText(incoming)
	if incomingHasText && !existingHasText {
		return incoming
	}
	if existingHasText {
		return existing
	}
	if len(bytes.TrimSpace(existing)) == 2 && rawHasNonEmptyContent(incoming) {
		return incoming
	}
	return existing
}

func rawHasNonEmptyContent(raw json.RawMessage) bool {
	fields, ok := decodeObjectMap(raw)
	if !ok {
		return false
	}
	if content, ok := objectRaw(fields, "content"); ok && !isJSONEmptyArray(content) {
		return true
	}
	if summary, ok := objectRaw(fields, "summary"); ok && !isJSONEmptyArray(summary) {
		return true
	}
	return objectString(fields, "encrypted_content") != ""
}

func (o *responsesObserver) observeDelta(fields map[string]json.RawMessage) {
	delta := objectString(fields, "delta")
	if delta == "" {
		return
	}
	itemID := objectString(fields, "item_id")
	idx, hasIdx := objectInt(fields, "output_index")
	var idxPtr *int
	if hasIdx {
		idxPtr = &idx
	}
	if target := o.findTarget(itemID, idxPtr); target != nil {
		target.deltas.WriteString(delta)
		return
	}
	if itemID != "" {
		if o.pendingByID[itemID] == nil {
			o.pendingByID[itemID] = &strings.Builder{}
		}
		o.pendingByID[itemID].WriteString(delta)
		return
	}
	if idxPtr != nil {
		if o.pendingByIdx[*idxPtr] == nil {
			o.pendingByIdx[*idxPtr] = &strings.Builder{}
		}
		o.pendingByIdx[*idxPtr].WriteString(delta)
	}
}

func (o *responsesObserver) attachPendingDeltas(target *observedResponsesItem) {
	if target.id != "" {
		if pending := o.pendingByID[target.id]; pending != nil {
			target.deltas.WriteString(pending.String())
			delete(o.pendingByID, target.id)
		}
	}
	if target.outputIndex != nil {
		if pending := o.pendingByIdx[*target.outputIndex]; pending != nil {
			target.deltas.WriteString(pending.String())
			delete(o.pendingByIdx, *target.outputIndex)
		}
	}
}

func (o *responsesObserver) Finish() {
	if o.finished {
		return
	}
	o.finished = true
	var reasoning []json.RawMessage
	var callIDs []string
	for _, item := range o.items {
		o.attachPendingDeltas(item)
		switch item.itemType {
		case "reasoning":
			if raw, ok := finalizedReasoningItem(item); ok {
				reasoning = append(reasoning, raw)
			}
		case "function_call":
			if item.callID != "" {
				callIDs = append(callIDs, item.callID)
			}
		}
	}
	reasoning = dedupReasoningItems(reasoning)
	callIDs = dedupStrings(callIDs)
	if len(reasoning) > 0 {
		o.cache.addResponses(o.model, callIDs, reasoning)
		return
	}
	if o.sawCompleted && len(callIDs) > 0 {
		o.cache.addResponses(o.model, callIDs, nil)
	}
}

func finalizedReasoningItem(item *observedResponsesItem) (json.RawMessage, bool) {
	raw := item.raw
	if len(raw) == 0 {
		raw = buildObservedReasoningRaw(item)
	}
	if item.deltas.Len() > 0 && !reasoningHasPlainText(raw) {
		contentRaw := mustJSON([]struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{{Type: "reasoning_text", Text: item.deltas.String()}})
		if updated, ok := replaceObjectField(raw, "content", contentRaw); ok {
			raw = updated
		} else {
			item.content = contentRaw
			raw = buildObservedReasoningRaw(item)
		}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, false
	}
	return raw, true
}

func buildObservedReasoningRaw(item *observedResponsesItem) json.RawMessage {
	fields := []jsonField{{Key: "type", Value: json.RawMessage(`"reasoning"`)}}
	if item.id != "" {
		fields = append(fields, jsonField{Key: "id", Value: mustJSON(item.id)})
	}
	summary := item.summary
	if len(summary) == 0 || bytes.Equal(bytes.TrimSpace(summary), []byte("null")) {
		summary = json.RawMessage("[]")
	}
	fields = append(fields, jsonField{Key: "summary", Value: summary})
	if len(item.content) > 0 {
		fields = append(fields, jsonField{Key: "content", Value: item.content})
	}
	if item.encryptedContent != "" {
		fields = append(fields, jsonField{Key: "encrypted_content", Value: mustJSON(item.encryptedContent)})
	}
	out, _ := marshalOrderedObject(fields)
	return out
}

func dedupReasoningItems(items []json.RawMessage) []json.RawMessage {
	seenIDs := make(map[string]struct{})
	seenRaw := make(map[string]struct{})
	out := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		if id := rawReasoningID(item); id != "" {
			if _, ok := seenIDs[id]; ok {
				continue
			}
			seenIDs[id] = struct{}{}
		}
		key := string(item)
		if _, ok := seenRaw[key]; ok {
			continue
		}
		seenRaw[key] = struct{}{}
		out = append(out, item)
	}
	return out
}

func isJSONEmptyArray(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return bytes.Equal(trimmed, []byte("[]")) || bytes.Equal(trimmed, []byte("null")) || len(trimmed) == 0
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
