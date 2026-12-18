package thinkingproxy

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
)

const protocolResponses = "responses"

var drainReaderNames = map[string]struct{}{
	"read_bash":        {},
	"read_powershell":  {},
	"read_shell":       {},
	"read_async_shell": {},
	"shell_output":     {},
	"read_agent":       {},
}

func isDrainReader(name string) bool {
	_, ok := drainReaderNames[strings.TrimSpace(name)]
	return ok
}

type responsesItemKind int

const (
	rItemBoundary responsesItemKind = iota
	rItemReasoning
	rItemAssistant
	rItemFunctionCall
	rItemCallOutput
	rItemAssistantSide
)

type responsesItemInfo struct {
	raw      json.RawMessage
	obj      map[string]json.RawMessage
	kind     responsesItemKind
	role     string
	itemType string
	callID   string
	name     string
}

type responsesGroup struct {
	start int
	end   int
}

type responsesGroupPlan struct {
	prepend     []json.RawMessage
	fold        bool
	foldMessage json.RawMessage
	consumeEnd  int
}

func classifyResponsesItem(raw json.RawMessage) responsesItemInfo {
	info := responsesItemInfo{raw: raw, kind: rItemBoundary}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return info
	}
	obj, ok := decodeRawObject(trimmed)
	if !ok {
		return info
	}
	info.obj = obj
	info.itemType = strings.TrimSpace(rawStringField(obj, "type"))
	info.role = strings.TrimSpace(rawStringField(obj, "role"))
	info.callID = strings.TrimSpace(rawStringField(obj, "call_id"))
	info.name = strings.TrimSpace(rawStringField(obj, "name"))
	info.kind = resolveResponsesKind(&info)
	return info
}

func resolveResponsesKind(info *responsesItemInfo) responsesItemKind {
	switch {
	case info.itemType == "reasoning":
		return rItemReasoning
	case isCallOutputType(info.itemType):
		return rItemCallOutput
	case info.itemType == "function_call":
		return rItemFunctionCall
	case isUserRole(info.role):
		return rItemBoundary
	case info.itemType == "message" || info.itemType == "":
		if info.role == "assistant" {
			return rItemAssistant
		}
		return rItemBoundary
	default:
		return rItemAssistantSide
	}
}

func isCallOutputType(itemType string) bool {
	return itemType == "function_call_output" || strings.HasSuffix(itemType, "_call_output")
}

func isUserRole(role string) bool {
	return role == "user" || role == "system" || role == "developer"
}

func parseResponsesItems(raw []json.RawMessage) []responsesItemInfo {
	items := make([]responsesItemInfo, len(raw))
	for i, entry := range raw {
		items[i] = classifyResponsesItem(entry)
	}
	return items
}

func repairResponsesRequest(body []byte, cache *sessionCache) ([]byte, bool) {
	obj, ok := decodeRawObject(body)
	if !ok {
		return body, false
	}
	inputRaw, ok := obj["input"]
	if !ok {
		return body, false
	}
	rawItems, ok := decodeRawArray(inputRaw)
	if !ok {
		return body, false
	}
	items := parseResponsesItems(rawItems)
	model := strings.TrimSpace(rawStringField(obj, "model"))
	groups := buildResponsesGroupsForModel(items, cache, model)
	if !responsesRepairActive(obj, items, groups, cache, model) {
		return body, false
	}
	repairedItems, changed := applyResponsesRepairs(items, groups, cache, model)
	if !changed {
		return body, false
	}
	obj["input"] = marshalRawArray(repairedItems)
	return marshalRawObject(obj), true
}

func responsesRepairActive(obj map[string]json.RawMessage, items []responsesItemInfo, groups []responsesGroup, cache *sessionCache, model string) bool {
	effort := responsesReasoningEffort(obj)
	if effort == "none" {
		return false
	}
	if effort != "" {
		return true
	}
	if cache != nil && cache.hasObservedThinking(protocolResponses, model) {
		return true
	}
	for _, item := range items {
		if item.kind == rItemReasoning {
			return true
		}
	}
	for _, group := range groups {
		if _, _, ok := groupSyntheticDrainFold(items, group, cache, model); ok {
			return true
		}
	}
	return false
}

func responsesReasoningEffort(obj map[string]json.RawMessage) string {
	raw, ok := obj["reasoning"]
	if !ok {
		return ""
	}
	reasoning, ok := decodeRawObject(raw)
	if !ok {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(rawStringField(reasoning, "effort")))
}

func buildResponsesGroups(items []responsesItemInfo, cache *sessionCache) []responsesGroup {
	return buildResponsesGroupsForModel(items, cache, "")
}

func buildResponsesGroupsForModel(items []responsesItemInfo, cache *sessionCache, model string) []responsesGroup {
	var groups []responsesGroup
	for i := 0; i < len(items); {
		if isResponsesDelimiter(items[i]) {
			i++
			continue
		}
		start := i
		for i < len(items) && !isResponsesDelimiter(items[i]) {
			i++
		}
		end := i
		split := splitResponsesDrainTail(items, start, end, cache, model)
		if split > start {
			groups = append(groups, responsesGroup{start: start, end: split})
		}
		if split < end {
			groups = append(groups, responsesGroup{start: split, end: end})
		}
	}
	return groups
}

func isResponsesDelimiter(info responsesItemInfo) bool {
	return info.kind == rItemBoundary || info.kind == rItemCallOutput
}

func splitResponsesDrainTail(items []responsesItemInfo, start, end int, cache *sessionCache, model string) int {
	tailStart := end
	for k := end - 1; k > start; k-- {
		if !isUncachedDrainCall(items[k], cache, model) {
			break
		}
		tailStart = k
	}
	if tailStart == end || tailStart <= start {
		return end
	}
	if items[tailStart-1].kind != rItemAssistant || !isIdleAssistantMessage(items[tailStart-1]) {
		return end
	}
	return tailStart
}

func isUncachedDrainCall(info responsesItemInfo, cache *sessionCache, model string) bool {
	if info.kind != rItemFunctionCall || !isDrainReader(info.name) {
		return false
	}
	if info.callID != "" && cache != nil {
		if _, ok := cache.lookupTurnForModel(protocolResponses, model, info.callID); ok {
			return false
		}
	}
	return true
}

func isIdleAssistantMessage(info responsesItemInfo) bool {
	return info.kind == rItemAssistant && !hasNonEmptyTextContent(info.obj["content"])
}

func applyResponsesRepairs(items []responsesItemInfo, groups []responsesGroup, cache *sessionCache, model string) ([]json.RawMessage, bool) {
	groupByStart := make(map[int]responsesGroup, len(groups))
	for _, group := range groups {
		groupByStart[group.start] = group
	}
	seenIDs := collectResponsesItemIDs(items)
	out := make([]json.RawMessage, 0, len(items))
	changed := false
	for i := 0; i < len(items); {
		group, ok := groupByStart[i]
		if !ok {
			out = append(out, items[i].raw)
			i++
			continue
		}
		plan := planResponsesGroup(items, group, cache, model, seenIDs)
		if plan.fold {
			out = append(out, plan.foldMessage)
			i = plan.consumeEnd
			changed = true
			continue
		}
		if len(plan.prepend) > 0 {
			for _, added := range plan.prepend {
				out = append(out, added)
				recordResponsesID(seenIDs, added)
			}
			changed = true
		}
		for k := group.start; k < group.end; k++ {
			out = append(out, items[k].raw)
		}
		i = group.end
	}
	if !changed {
		return nil, false
	}
	return out, true
}

func planResponsesGroup(items []responsesItemInfo, group responsesGroup, cache *sessionCache, model string, seenIDs map[string]struct{}) responsesGroupPlan {
	if groupHasReasoning(items, group) {
		return responsesGroupPlan{}
	}
	cached := lookupCachedReasoningBlocks(items, group, cache, model)
	if len(cached) > 0 {
		filtered := filterBlocksBySeenIDs(cached, seenIDs)
		if len(filtered) == 0 {
			return responsesGroupPlan{}
		}
		return responsesGroupPlan{prepend: filtered}
	}
	if text, consumeEnd, ok := groupSyntheticDrainFold(items, group, cache, model); ok {
		return responsesGroupPlan{
			fold:        true,
			foldMessage: makeResponsesUserMessage(text),
			consumeEnd:  consumeEnd,
		}
	}
	if groupIsSyntheticDrainShape(items, group) {
		return responsesGroupPlan{}
	}
	if groupHasToolCall(items, group) && !groupHasAnyCacheEntry(items, group, cache, model) {
		if clone := findRule3Reasoning(items, group, cache, model); clone != nil {
			return responsesGroupPlan{prepend: []json.RawMessage{clone}}
		}
	}
	return responsesGroupPlan{}
}

func groupHasReasoning(items []responsesItemInfo, group responsesGroup) bool {
	for i := group.start; i < group.end; i++ {
		if items[i].kind == rItemReasoning {
			return true
		}
	}
	return false
}

func groupHasNonEmptyProse(items []responsesItemInfo, group responsesGroup) bool {
	for i := group.start; i < group.end; i++ {
		if items[i].kind == rItemAssistant && hasNonEmptyTextContent(items[i].obj["content"]) {
			return true
		}
	}
	return false
}

func groupHasToolCall(items []responsesItemInfo, group responsesGroup) bool {
	for i := group.start; i < group.end; i++ {
		if items[i].kind == rItemFunctionCall || items[i].kind == rItemAssistantSide {
			return true
		}
	}
	return false
}

func groupFunctionCalls(items []responsesItemInfo, group responsesGroup) []responsesItemInfo {
	var calls []responsesItemInfo
	for i := group.start; i < group.end; i++ {
		if items[i].kind == rItemFunctionCall {
			calls = append(calls, items[i])
		}
	}
	return calls
}

func groupHasAnyCacheEntry(items []responsesItemInfo, group responsesGroup, cache *sessionCache, model string) bool {
	if cache == nil {
		return false
	}
	for _, call := range groupFunctionCalls(items, group) {
		if call.callID == "" {
			continue
		}
		if _, ok := cache.lookupTurnForModel(protocolResponses, model, call.callID); ok {
			return true
		}
	}
	return false
}

func lookupCachedReasoningBlocks(items []responsesItemInfo, group responsesGroup, cache *sessionCache, model string) []json.RawMessage {
	if cache == nil {
		return nil
	}
	var blocks []json.RawMessage
	seen := make(map[string]struct{})
	for _, call := range groupFunctionCalls(items, group) {
		if call.callID == "" {
			continue
		}
		turn, ok := cache.lookupTurnForModel(protocolResponses, model, call.callID)
		if !ok || turn.Negative || len(turn.Blocks) == 0 {
			continue
		}
		for _, block := range turn.Blocks {
			key := string(block)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			blocks = append(blocks, block)
		}
	}
	return blocks
}

func filterBlocksBySeenIDs(blocks []json.RawMessage, seenIDs map[string]struct{}) []json.RawMessage {
	var out []json.RawMessage
	for _, block := range blocks {
		obj, ok := decodeRawObject(block)
		if !ok {
			continue
		}
		id := strings.TrimSpace(rawStringField(obj, "id"))
		if id != "" {
			if _, dup := seenIDs[id]; dup {
				continue
			}
		}
		out = append(out, cloneRaw(block))
	}
	return out
}

func collectResponsesItemIDs(items []responsesItemInfo) map[string]struct{} {
	ids := make(map[string]struct{})
	for _, item := range items {
		if item.obj == nil {
			continue
		}
		if id := strings.TrimSpace(rawStringField(item.obj, "id")); id != "" {
			ids[id] = struct{}{}
		}
	}
	return ids
}

func recordResponsesID(ids map[string]struct{}, raw json.RawMessage) {
	obj, ok := decodeRawObject(raw)
	if !ok {
		return
	}
	if id := strings.TrimSpace(rawStringField(obj, "id")); id != "" {
		ids[id] = struct{}{}
	}
}

func groupIsSyntheticDrainShape(items []responsesItemInfo, group responsesGroup) bool {
	if groupHasReasoning(items, group) || groupHasNonEmptyProse(items, group) {
		return false
	}
	calls := 0
	for i := group.start; i < group.end; i++ {
		item := items[i]
		if item.kind == rItemAssistant {
			continue
		}
		if item.kind != rItemFunctionCall || !isDrainReader(item.name) {
			return false
		}
		calls++
	}
	return calls > 0
}

func groupSyntheticDrainFold(items []responsesItemInfo, group responsesGroup, cache *sessionCache, model string) (string, int, bool) {
	if groupHasReasoning(items, group) || groupHasNonEmptyProse(items, group) {
		return "", 0, false
	}
	var callIDs []string
	seen := make(map[string]struct{})
	for i := group.start; i < group.end; i++ {
		item := items[i]
		if item.kind == rItemAssistant {
			continue
		}
		if item.kind != rItemFunctionCall || !isDrainReader(item.name) || item.callID == "" {
			return "", 0, false
		}
		if _, dup := seen[item.callID]; dup {
			return "", 0, false
		}
		seen[item.callID] = struct{}{}
		if cache != nil {
			if _, ok := cache.lookupTurnForModel(protocolResponses, model, item.callID); ok {
				return "", 0, false
			}
		}
		callIDs = append(callIDs, item.callID)
	}
	if len(callIDs) == 0 {
		return "", 0, false
	}
	outputs, consumeEnd, ok := matchDrainOutputs(items, group.end, callIDs)
	if !ok {
		return "", 0, false
	}
	parts := make([]string, 0, len(outputs))
	for _, output := range outputs {
		parts = append(parts, formatNonEmptyOutput(output))
	}
	return strings.Join(parts, "\n"), consumeEnd, true
}

func matchDrainOutputs(items []responsesItemInfo, start int, callIDs []string) ([]json.RawMessage, int, bool) {
	end := start
	for end < len(items) && items[end].kind == rItemCallOutput {
		if items[end].itemType != "function_call_output" {
			return nil, 0, false
		}
		end++
	}
	if end-start != len(callIDs) {
		return nil, 0, false
	}
	byCallID := make(map[string]json.RawMessage, len(callIDs))
	for i := start; i < end; i++ {
		callID := items[i].callID
		if callID == "" {
			return nil, 0, false
		}
		if _, dup := byCallID[callID]; dup {
			return nil, 0, false
		}
		raw := responsesOutputRaw(items[i].obj)
		if !isValidResponsesOutput(raw) {
			return nil, 0, false
		}
		byCallID[callID] = raw
	}
	outputs := make([]json.RawMessage, 0, len(callIDs))
	for _, callID := range callIDs {
		raw, ok := byCallID[callID]
		if !ok {
			return nil, 0, false
		}
		outputs = append(outputs, raw)
	}
	return outputs, end, true
}

func responsesOutputRaw(obj map[string]json.RawMessage) json.RawMessage {
	if raw, ok := obj["output"]; ok {
		return raw
	}
	return obj["content"]
}

func isValidResponsesOutput(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	switch trimmed[0] {
	case '"':
		var text string
		return json.Unmarshal(trimmed, &text) == nil
	case '[':
		_, ok := decodeRawArray(trimmed)
		return ok
	default:
		return false
	}
}

func findRule3Reasoning(items []responsesItemInfo, group responsesGroup, cache *sessionCache, model string) json.RawMessage {
	for i := group.start - 1; i >= 0; i-- {
		if clone, ok := cloneRule3Reasoning(items[i].raw); ok {
			return clone
		}
	}
	for i := group.end; i < len(items); i++ {
		if clone, ok := cloneRule3Reasoning(items[i].raw); ok {
			return clone
		}
	}
	if cache != nil {
		for _, item := range cache.modelReasoning(protocolResponses, model) {
			if clone, ok := cloneRule3Reasoning(item); ok {
				return clone
			}
		}
	}
	return nil
}

func cloneRule3Reasoning(raw json.RawMessage) (json.RawMessage, bool) {
	obj, ok := decodeRawObject(raw)
	if !ok {
		return nil, false
	}
	if rawStringField(obj, "type") != "reasoning" {
		return nil, false
	}
	if !hasReasoningTextContent(obj["content"]) {
		return nil, false
	}
	delete(obj, "id")
	delete(obj, "encrypted_content")
	delete(obj, "status")
	obj["type"] = json.RawMessage(`"reasoning"`)
	if summary, ok := obj["summary"]; !ok || bytes.Equal(bytes.TrimSpace(summary), []byte("null")) {
		obj["summary"] = json.RawMessage(`[]`)
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

func hasReasoningTextContent(raw json.RawMessage) bool {
	items, ok := decodeRawArray(raw)
	if !ok {
		return false
	}
	for _, item := range items {
		obj, ok := decodeRawObject(item)
		if !ok {
			continue
		}
		if strings.TrimSpace(rawStringField(obj, "type")) != "reasoning_text" {
			continue
		}
		if strings.TrimSpace(rawStringField(obj, "text")) != "" {
			return true
		}
	}
	return false
}

func reasoningItemHasContent(obj map[string]json.RawMessage) bool {
	if obj == nil {
		return false
	}
	if hasReasoningTextContent(obj["content"]) {
		return true
	}
	return strings.TrimSpace(rawStringField(obj, "reasoning_text")) != ""
}

func marshalRawArray(items []json.RawMessage) []byte {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(bytes.TrimSpace(item))
	}
	buf.WriteByte(']')
	return buf.Bytes()
}

func marshalRawObject(obj map[string]json.RawMessage) []byte {
	keys := make([]string, 0, len(obj))
	for key := range obj {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		encodedKey, err := json.Marshal(key)
		if err != nil {
			continue
		}
		buf.Write(encodedKey)
		buf.WriteByte(':')
		buf.Write(bytes.TrimSpace(obj[key]))
	}
	buf.WriteByte('}')
	return buf.Bytes()
}
