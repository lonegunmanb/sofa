package llmclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type openAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type jsonResponseFormat struct {
	Type string `json:"type"`
}

type completionsRequestBody struct {
	Model               string              `json:"model"`
	Messages            []openAIMessage     `json:"messages"`
	MaxTokens           *int                `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int                `json:"max_completion_tokens,omitempty"`
	ReasoningEffort     string              `json:"reasoning_effort,omitempty"`
	ResponseFormat      *jsonResponseFormat `json:"response_format,omitempty"`
}

type reasoningConfig struct {
	Effort string `json:"effort,omitempty"`
}

type responsesTextConfig struct {
	Format *jsonResponseFormat `json:"format,omitempty"`
}

type responsesRequestBody struct {
	Model           string               `json:"model"`
	Input           string               `json:"input"`
	MaxOutputTokens int                  `json:"max_output_tokens,omitempty"`
	Reasoning       *reasoningConfig     `json:"reasoning,omitempty"`
	Text            *responsesTextConfig `json:"text,omitempty"`
}

type completionsResponseBody struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

type responsesResponseBody struct {
	OutputText string `json:"output_text"`
	Output     []struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"output"`
}

func buildOpenAIWireBody(req Request) ([]byte, error) {
	if req.WireAPI == "responses" {
		return buildResponsesBody(req)
	}
	return buildCompletionsBody(req)
}

func buildCompletionsBody(req Request) ([]byte, error) {
	prompt := ensureJSONPrompt(req.Prompt)
	tokens := req.MaxOutputTokens
	body := completionsRequestBody{
		Model:           req.Model,
		Messages:        []openAIMessage{{Role: "user", Content: prompt}},
		ReasoningEffort: req.ReasoningEffort,
		ResponseFormat:  &jsonResponseFormat{Type: "json_object"},
	}
	if usesMaxCompletionTokens(req.Model, req.ReasoningEffort) {
		body.MaxCompletionTokens = &tokens
	} else {
		body.MaxTokens = &tokens
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("llmclient: encode completions request: %w", err)
	}
	return encoded, nil
}

func buildResponsesBody(req Request) ([]byte, error) {
	body := responsesRequestBody{
		Model:           req.Model,
		Input:           ensureJSONPrompt(req.Prompt),
		MaxOutputTokens: req.MaxOutputTokens,
		Text:            &responsesTextConfig{Format: &jsonResponseFormat{Type: "json_object"}},
	}
	if strings.TrimSpace(req.ReasoningEffort) != "" {
		body.Reasoning = &reasoningConfig{Effort: req.ReasoningEffort}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("llmclient: encode responses request: %w", err)
	}
	return encoded, nil
}

func usesMaxCompletionTokens(model, reasoningEffort string) bool {
	if strings.TrimSpace(reasoningEffort) != "" {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(model))
	for _, prefix := range []string{"o1", "o3", "o4", "gpt-5"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func ensureJSONPrompt(prompt string) string {
	if strings.Contains(prompt, "JSON") {
		return prompt
	}
	return strings.TrimRight(prompt, "\n") + "\n\nRespond with a valid JSON object."
}

func parseOpenAIWireResponse(req Request, raw []byte) (string, error) {
	if req.WireAPI == "responses" {
		return parseResponsesResponse(raw)
	}
	return parseCompletionsResponse(raw)
}

func parseCompletionsResponse(raw []byte) (string, error) {
	var parsed completionsResponseBody
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("llmclient: decode completions response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("llmclient: completions response has no choices")
	}
	content := parsed.Choices[0].Message.Content
	if content == "" {
		return "", errors.New("llmclient: completions response has empty content")
	}
	return content, nil
}

func parseResponsesResponse(raw []byte) (string, error) {
	var parsed responsesResponseBody
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("llmclient: decode responses response: %w", err)
	}
	if parsed.OutputText != "" {
		return parsed.OutputText, nil
	}
	var b strings.Builder
	for _, output := range parsed.Output {
		for _, content := range output.Content {
			if content.Type == "output_text" || content.Type == "text" {
				b.WriteString(content.Text)
			}
		}
	}
	if b.Len() == 0 {
		return "", errors.New("llmclient: responses response has no output text")
	}
	return b.String(), nil
}
