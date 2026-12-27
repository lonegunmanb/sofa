package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	maxInteractSSELineBytes  = 4 << 20
	maxInteractSSEEventBytes = 4 << 20
	maxInteractSSEFraming    = 16 // optional BOM + "data: " prefix + CRLF delimiter
)

// InteractTaskRequest is the frozen wire request for
// POST /api/v1/tasks/{task_id}/interact.
type InteractTaskRequest struct {
	Generation    uint64          `json:"generation,omitempty"`
	InteractionID string          `json:"interaction_id,omitempty"`
	Channel       string          `json:"channel,omitempty"`
	Method        string          `json:"method"`
	Payload       json.RawMessage `json:"payload,omitempty"`
}

// InteractEvent is the frozen wire event emitted by an interaction stream.
type InteractEvent struct {
	InteractionID string          `json:"interaction_id,omitempty"`
	EventType     string          `json:"event_type"`
	Payload       json.RawMessage `json:"payload,omitempty"`
	Terminal      bool            `json:"terminal,omitempty"`
	ErrorCode     string          `json:"error_code,omitempty"`
	ErrorMessage  string          `json:"error_message,omitempty"`
}

// InteractTaskResponse is the synchronous envelope returned when the caller
// does not negotiate SSE.
type InteractTaskResponse struct {
	InteractionID string          `json:"interaction_id"`
	Events        []InteractEvent `json:"events,omitempty"` //nolint:tmgocheck // optional frozen wire DTO field omitted when empty by contract
	Terminal      *InteractEvent  `json:"terminal,omitempty"`
}

func (c *Client) streamingHTTPClient() *http.Client {
	base := c.httpClient()
	if base == nil {
		return &http.Client{Timeout: 0}
	}
	clone := *base
	clone.Timeout = 0
	return &clone
}

func (c *Client) buildInteractRequest(
	ctx context.Context,
	taskID string,
	req *InteractTaskRequest,
	accept string,
) (*http.Request, error) {
	if req == nil {
		return nil, errors.New("nib client: interact request is nil")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("nib client: encode interact request: %w", err)
	}
	path := "/api/v1/tasks/" + url.PathEscape(taskID) + "/interact"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL()+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("nib client: build interact request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if accept != "" {
		httpReq.Header.Set("Accept", accept)
	}
	if c != nil && c.Token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.Token)
	}
	return httpReq, nil
}

// InteractTask posts a synchronous interaction request. The request is bounded
// only by ctx, not by DefaultHTTPTimeout.
func (c *Client) InteractTask(
	ctx context.Context,
	taskID string,
	req *InteractTaskRequest,
) (*InteractTaskResponse, error) {
	httpReq, err := c.buildInteractRequest(ctx, taskID, req, "")
	if err != nil {
		return nil, err
	}
	resp, err := c.streamingHTTPClient().Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("nib client: POST interact: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp)
	}
	var out InteractTaskResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		if errors.Is(err, io.EOF) {
			return &out, nil
		}
		return nil, fmt.Errorf("nib client: decode interact response: %w", err)
	}
	return &out, nil
}

// InteractTaskStream posts an SSE interaction request and dispatches each
// decoded event to onEvent. The request is bounded only by ctx.
func (c *Client) InteractTaskStream(
	ctx context.Context,
	taskID string,
	req *InteractTaskRequest,
	onEvent func(InteractEvent) error,
) error {
	httpReq, err := c.buildInteractRequest(ctx, taskID, req, "text/event-stream")
	if err != nil {
		return err
	}
	resp, err := c.streamingHTTPClient().Do(httpReq)
	if err != nil {
		return fmt.Errorf("nib client: POST interact stream: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return decodeAPIError(resp)
	}
	return decodeInteractSSE(resp.Body, onEvent)
}

func decodeInteractSSE(body io.Reader, onEvent func(InteractEvent) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), maxInteractSSELineBytes+maxInteractSSEFraming)
	scanner.Split(splitSSELines)
	parser := &interactSSEParser{onEvent: onEvent}
	firstLine := true
	for scanner.Scan() {
		line := scanner.Text()
		if firstLine {
			firstLine = false
			line = strings.TrimPrefix(line, "\uFEFF")
		}
		if err := parser.consumeLine(line); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return parser.dispatch()
}

// splitSSELines splits standard SSE lines terminated by LF, CRLF, or bare CR.
func splitSSELines(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	for i, b := range data {
		switch b {
		case '\n':
			return i + 1, data[:i], nil
		case '\r':
			if i+1 < len(data) {
				if data[i+1] == '\n' {
					return i + 2, data[:i], nil
				}
				return i + 1, data[:i], nil
			}
			if atEOF {
				return i + 1, data[:i], nil
			}
			return 0, nil, nil
		}
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

type interactSSEParser struct {
	onEvent   func(InteractEvent) error
	dataLines []string
	dataBytes int
}

func (p *interactSSEParser) consumeLine(line string) error {
	if line == "" {
		return p.dispatch()
	}
	if strings.HasPrefix(line, ":") {
		return nil
	}
	field, value, found := strings.Cut(line, ":")
	if !found || field != "data" {
		return nil
	}
	return p.appendData(strings.TrimPrefix(value, " "))
}

func (p *interactSSEParser) appendData(value string) error {
	if len(value) > maxInteractSSELineBytes {
		return bufio.ErrTooLong
	}
	added := len(value)
	if len(p.dataLines) > 0 {
		added++
	}
	if p.dataBytes+added > maxInteractSSEEventBytes {
		return bufio.ErrTooLong
	}
	p.dataLines = append(p.dataLines, value)
	p.dataBytes += added
	return nil
}

func (p *interactSSEParser) dispatch() error {
	if len(p.dataLines) == 0 {
		return nil
	}
	raw := p.dataLines[0]
	if len(p.dataLines) > 1 {
		raw = strings.Join(p.dataLines, "\n")
	}
	p.dataLines = p.dataLines[:0]
	p.dataBytes = 0
	var event InteractEvent
	if err := json.Unmarshal([]byte(raw), &event); err != nil {
		return fmt.Errorf("nib client: decode interact SSE event: %w", err)
	}
	if p.onEvent != nil {
		return p.onEvent(event)
	}
	return nil
}
