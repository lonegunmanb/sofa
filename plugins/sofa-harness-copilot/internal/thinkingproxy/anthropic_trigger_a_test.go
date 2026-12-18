package thinkingproxy

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAnthropicTriggerAPrependsCachedThinkingWhenLeadingBlockMissing(t *testing.T) {
	t.Parallel()

	cache := newSessionCache("", "anthropic-trigger-a-nonleading")
	cachedBlock := json.RawMessage(`{"type":"thinking","thinking":"cached","signature":"sig-1"}`)
	cache.addAnthropic("model-x", []string{"tool-1"}, []json.RawMessage{cachedBlock})

	request := []byte(`{"model":"model-x","thinking":{"type":"enabled","budget_tokens":1024},"max_tokens":64,"messages":[{"role":"user","content":"run"},{"role":"assistant","content":[{"type":"text","text":"prose"},{"type":"thinking","thinking":"stale-late","signature":"sig-old"},{"type":"tool_use","id":"tool-1","name":"read_bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool-1","content":"out"}]}]}`)

	repaired, changed := repairAnthropicRequest(request, cache)
	require.True(t, changed, "non-leading thinking must not suppress Trigger A repair")

	fields, ok := decodeObjectMap(repaired)
	require.True(t, ok)
	rawMessages, ok := decodeRawArray(fields["messages"])
	require.True(t, ok)
	require.Len(t, rawMessages, 3)

	assistant := parseAnthropicMessage(rawMessages[1])
	require.Len(t, assistant.blocks, 4)
	assert.Equal(t, string(cachedBlock), string(assistant.blocks[0].raw))
	assert.Equal(t, "text", assistant.blocks[1].blockType)
	assert.Equal(t, "prose", assistant.blocks[1].text)
	assert.Equal(t, "thinking", assistant.blocks[2].blockType)
	assert.Equal(t, `"stale-late"`, string(assistant.blocks[2].fields["thinking"]))
	assert.Equal(t, `"sig-old"`, string(assistant.blocks[2].fields["signature"]))
	assert.Equal(t, "tool_use", assistant.blocks[3].blockType)
	assert.Equal(t, "tool-1", assistant.blocks[3].toolUseID)
	assert.Equal(t, "read_bash", assistant.blocks[3].toolUseName)
}

func TestAnthropicTriggerADoesNotDuplicateLeadingCachedThinking(t *testing.T) {
	t.Parallel()

	cache := newSessionCache("", "anthropic-trigger-a-leading")
	cachedBlock := json.RawMessage(`{"type":"thinking","thinking":"cached","signature":"sig-1"}`)
	cache.addAnthropic("model-x", []string{"tool-1"}, []json.RawMessage{cachedBlock})

	request := []byte(`{"model":"model-x","thinking":{"type":"enabled","budget_tokens":1024},"max_tokens":64,"messages":[{"role":"user","content":"run"},{"role":"assistant","content":[{"type":"thinking","thinking":"cached","signature":"sig-1"},{"type":"tool_use","id":"tool-1","name":"read_bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool-1","content":"out"}]}]}`)

	repaired, changed := repairAnthropicRequest(request, cache)
	require.False(t, changed)
	assert.Equal(t, request, repaired)
}
