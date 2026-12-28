package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/coder/websocket"
)

const (
	// WebSocketSubprotocol is negotiated with the server.
	NibWebSocketSubprotocol  = "nib.v1"
	NibWebSocketBearerPrefix = "nib.bearer."
	WebSocketSubprotocol     = "sofa.v1"
	// WebSocketBearerPrefix allows browser-style token delivery through the
	// Sec-WebSocket-Protocol header.
	WebSocketBearerPrefix = "sofa.bearer."
)

// EventStream is one authenticated WebSocket subscription.
type EventStream struct {
	conn        *websocket.Conn
	mu          sync.Mutex
	closed      bool
	subprotocol string
}

// WatchEvents opens /api/v1/ws with optional topic filtering.
func (c *Client) WatchEvents(ctx context.Context, topics []string) (*EventStream, error) {
	wsURL, err := websocketURL(c.baseURL(), topics)
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	protocols := []string{NibWebSocketSubprotocol, WebSocketSubprotocol}
	if c != nil && c.Token != "" {
		headers.Set("Authorization", "Bearer "+c.Token)
		protocols = append(protocols, NibWebSocketBearerPrefix+encodeToken(c.Token))
	}
	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader:   headers,
		Subprotocols: protocols,
	})
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, fmt.Errorf("nib client: watch events: %w", err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	return &EventStream{conn: conn, subprotocol: conn.Subprotocol()}, nil
}

func websocketURL(base string, topics []string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(base), "/")
	if trimmed == "" {
		return "", errors.New("nib client: base URL is required")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("nib client: parse base URL: %w", err)
	}
	switch parsed.Scheme {
	case "http":
		parsed.Scheme = "ws"
	case "https":
		parsed.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("nib client: unsupported URL scheme %q", parsed.Scheme)
	}
	path := strings.TrimRight(parsed.Path, "/") + "/api/v1/ws"
	parsed.Path = path
	query := parsed.Query()
	filtered := make([]string, 0, len(topics))
	for _, topic := range topics {
		if trimmedTopic := strings.TrimSpace(topic); trimmedTopic != "" {
			filtered = append(filtered, trimmedTopic)
		}
	}
	if len(filtered) > 0 {
		query.Set("topics", strings.Join(filtered, ","))
	}
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

// Next blocks for the next decoded WSEvent or returns the stream error.
func (s *EventStream) Next(ctx context.Context) (WSEvent, error) {
	if s == nil || s.conn == nil {
		return WSEvent{}, errors.New("nib client: event stream is not open")
	}
	_, raw, err := s.conn.Read(ctx)
	if err != nil {
		return WSEvent{}, fmt.Errorf("nib client: read event: %w", err)
	}
	var event WSEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return WSEvent{}, fmt.Errorf("nib client: decode event: %w", err)
	}
	return event, nil
}

// Close closes the WebSocket connection.
func (s *EventStream) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.conn == nil {
		return nil
	}
	s.closed = true
	return s.conn.Close(websocket.StatusNormalClosure, "closed")
}

// CloseNow aborts the WebSocket without waiting for the peer close frame.
func (s *EventStream) CloseNow() {
	if s == nil || s.conn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	_ = s.conn.CloseNow()
}

func encodeToken(token string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(token))
}

// Subprotocol returns the negotiated WebSocket application subprotocol.
func (s *EventStream) Subprotocol() string {
	if s == nil {
		return ""
	}
	return s.subprotocol
}
