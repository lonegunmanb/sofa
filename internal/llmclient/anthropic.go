package llmclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type anthropicMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type anthropicRequestBody struct {
	Model     string             `json:"model"`
	MaxTokens int                `json:"max_tokens"`
	Messages  []anthropicMessage `json:"messages"`
}

type anthropicResponseBody struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

func buildAnthropicWireBody(req Request) ([]byte, error) {
	body := anthropicRequestBody{
		Model:     req.Model,
		MaxTokens: req.MaxOutputTokens,
		Messages:  []anthropicMessage{{Role: "user", Content: req.Prompt}},
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("llmclient: encode anthropic request: %w", err)
	}
	return encoded, nil
}

func parseAnthropicWireResponse(raw []byte) (string, error) {
	var parsed anthropicResponseBody
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("llmclient: decode anthropic response: %w", err)
	}
	var b strings.Builder
	for _, block := range parsed.Content {
		if block.Type == "text" {
			b.WriteString(block.Text)
		}
	}
	if b.Len() == 0 {
		return "", errors.New("llmclient: anthropic response has no text content")
	}
	return b.String(), nil
}
