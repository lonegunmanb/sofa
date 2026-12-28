package client

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const maxEventSSELineBytes = 4 << 20

func (f EventFilter) values() url.Values {
	q := url.Values{}
	if f.AfterCursor > 0 {
		q.Set("after_cursor", strconv.FormatUint(f.AfterCursor, 10))
	}
	if f.Limit != 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	setEventQueryValue(q, "namespace", f.Namespace)
	setEventQueryValue(q, "service", f.Service)
	setEventQueryValue(q, "owner_kind", f.OwnerKind)
	setEventQueryValue(q, "owner_id", f.OwnerID)
	setEventQueryValue(q, "run_id", f.RunID)
	setEventQueryValue(q, "task_id", f.TaskID)
	if types := normalizedEventTypes(f.Types); len(types) > 0 {
		q.Set("types", strings.Join(types, ","))
	}
	return q
}

func setEventQueryValue(q url.Values, key, value string) {
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		q.Set(key, trimmed)
	}
}

func normalizedEventTypes(types []string) []string {
	out := make([]string, 0, len(types))
	for _, eventType := range types {
		if trimmed := strings.TrimSpace(eventType); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// ListEvents returns one cursor page from the event journal.
func (c *Client) ListEvents(ctx context.Context, filter EventFilter) (*EventPage, error) {
	path := "/api/v1/events"
	if encoded := filter.values().Encode(); encoded != "" {
		path += "?" + encoded
	}
	var page EventPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// StreamEvents streams journal events and retention gaps.
func (c *Client) StreamEvents(ctx context.Context, filter EventFilter, onEvent func(JournalEvent) error, onGap func(EventGap) error) error {
	values := filter.values()
	values.Set("follow", "true")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL()+"/api/v1/events?"+values.Encode(), nil)
	if err != nil {
		return fmt.Errorf("nib client: build events stream request: %w", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	if c != nil && c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.streamingHTTPClient().Do(req)
	if err != nil {
		return fmt.Errorf("nib client: GET events stream: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return decodeAPIError(resp)
	}
	return decodeEventsSSE(resp.StatusCode, resp.Body, onEvent, onGap)
}

type eventsSSEParser struct {
	statusCode int
	onEvent    func(JournalEvent) error
	onGap      func(EventGap) error
	event      string
	dataLines  []string
}

func decodeEventsSSE(statusCode int, body io.Reader, onEvent func(JournalEvent) error, onGap func(EventGap) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), maxEventSSELineBytes)
	scanner.Split(splitSSELines)
	parser := &eventsSSEParser{statusCode: statusCode, onEvent: onEvent, onGap: onGap}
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
		return fmt.Errorf("nib client: read events stream: %w", err)
	}
	return parser.dispatch()
}

func (p *eventsSSEParser) consumeLine(line string) error {
	if line == "" {
		return p.dispatch()
	}
	if strings.HasPrefix(line, ":") {
		return nil
	}
	field, value, found := strings.Cut(line, ":")
	if !found {
		return nil
	}
	value = strings.TrimPrefix(value, " ")
	switch field {
	case "event":
		p.event = value
	case "data":
		p.dataLines = append(p.dataLines, value)
	default:
	}
	return nil
}

func (p *eventsSSEParser) dispatch() error {
	if len(p.dataLines) == 0 {
		p.event = ""
		return nil
	}
	raw := strings.Join(p.dataLines, "\n")
	eventType := p.event
	p.event = ""
	p.dataLines = p.dataLines[:0]
	switch eventType {
	case "gap":
		return p.dispatchGap(raw)
	case "error":
		return p.dispatchError(raw)
	default:
		return p.dispatchEvent(raw)
	}
}

func (p *eventsSSEParser) dispatchGap(raw string) error {
	var gap EventGap
	if err := json.Unmarshal([]byte(raw), &gap); err != nil {
		return fmt.Errorf("nib client: decode events gap: %w", err)
	}
	if p.onGap != nil {
		return p.onGap(gap)
	}
	return nil
}

func (p *eventsSSEParser) dispatchError(raw string) error {
	var apiErr APIError
	if err := json.Unmarshal([]byte(raw), &apiErr); err != nil {
		return fmt.Errorf("nib client: decode events error: %w", err)
	}
	if apiErr.StatusCode == 0 {
		apiErr.StatusCode = p.statusCode
	}
	return &apiErr
}

func (p *eventsSSEParser) dispatchEvent(raw string) error {
	var event JournalEvent
	if err := json.Unmarshal([]byte(raw), &event); err != nil {
		return fmt.Errorf("nib client: decode events event: %w", err)
	}
	if p.onEvent != nil {
		return p.onEvent(event)
	}
	return nil
}
