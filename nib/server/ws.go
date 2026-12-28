package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
)

const (
	// defaultWSClientBuffer is the bounded per-subscriber frame queue.
	defaultWSClientBuffer = 512
	// TopicTaskEvents carries work-plane task lifecycle frames.
	TopicTaskEvents = "nib.task.events"
	// TopicTaskLogs carries high-volume fenced task log/runtime frames.
	TopicTaskLogs = task.TopicTaskLogs
)

// WSEvent is the unified live event envelope streamed over /api/v1/ws.
type WSEvent = client.WSEvent

type wsScope int

const (
	wsScopeTenant wsScope = iota
	wsScopeCluster
	wsScopeAdminOnly
)

type wsClient struct {
	topics    map[string]struct{}
	principal *AuthPrincipal
	ch        chan []byte
	cancel    context.CancelFunc
}

// WSHub fans out live events to WebSocket subscribers with bounded buffers.
type WSHub struct {
	mu         sync.RWMutex
	clients    map[*wsClient]struct{}
	closed     bool
	bufferSize int
}

// NewWSHub constructs a thread-safe WebSocket fan-out hub.
func NewWSHub(bufferSize int) *WSHub {
	if bufferSize <= 0 {
		bufferSize = defaultWSClientBuffer
	}
	return &WSHub{clients: make(map[*wsClient]struct{}), bufferSize: bufferSize}
}

func parseWSTopics(raw string) map[string]struct{} {
	var topics map[string]struct{}
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if topics == nil {
			topics = make(map[string]struct{}, 2)
		}
		topics[name] = struct{}{}
	}
	return topics
}

func (h *WSHub) subscribe(topics map[string]struct{}, cancel context.CancelFunc) (*wsClient, <-chan []byte, bool) {
	return h.subscribeForPrincipal(topics, nil, cancel)
}

func (h *WSHub) subscribeForPrincipal(
	topics map[string]struct{},
	principal *AuthPrincipal,
	cancel context.CancelFunc,
) (*wsClient, <-chan []byte, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, nil, false
	}
	c := &wsClient{
		topics:    topics,
		principal: clonePrincipalWithoutToken(principal),
		ch:        make(chan []byte, h.bufferSize),
		cancel:    cancel,
	}
	h.clients[c] = struct{}{}
	return c, c.ch, true
}

func (h *WSHub) unsubscribe(c *wsClient) {
	if c == nil {
		return
	}
	h.mu.Lock()
	if _, ok := h.clients[c]; ok {
		delete(h.clients, c)
		close(c.ch)
	}
	h.mu.Unlock()
}

// Publish broadcasts ev to matching subscribers without blocking. A subscriber
// that outgrows its bounded buffer is disconnected rather than stalling others.
func (h *WSHub) Publish(ev WSEvent) {
	h.publishTenant(ev, ev.Namespace)
}

func (h *WSHub) publishTenant(ev WSEvent, authNamespace string) {
	h.publishWithAuth(ev, wsScopeTenant, authNamespace)
}

// PublishCluster broadcasts a cluster-scoped frame to every authenticated subscriber.
func (h *WSHub) PublishCluster(ev WSEvent) {
	h.publishWithAuth(ev, wsScopeCluster, "")
}

// PublishAdminOnly broadcasts a frame only to wildcard cluster admins.
func (h *WSHub) PublishAdminOnly(ev WSEvent) {
	h.publishWithAuth(ev, wsScopeAdminOnly, "")
}

func (h *WSHub) publishWithAuth(ev WSEvent, scope wsScope, authNamespace string) {
	ev.Namespace = strings.TrimSpace(ev.Namespace)
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	var slow []*wsClient
	h.mu.RLock()
	if h.closed {
		h.mu.RUnlock()
		return
	}
	for c := range h.clients {
		if !c.canReceive(ev, scope, authNamespace) {
			continue
		}
		select {
		case c.ch <- raw:
		default:
			slow = append(slow, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range slow {
		if c.cancel != nil {
			c.cancel()
		}
	}
}

func (c *wsClient) canReceive(ev WSEvent, scope wsScope, authNamespace string) bool {
	if !c.wantsTopic(ev.Topic) {
		return false
	}
	if c.principal == nil {
		return true
	}
	switch scope {
	case wsScopeAdminOnly:
		return c.principal.IsAdmin() && c.principal.IsWildcard()
	case wsScopeCluster:
		return true
	default:
		if authNamespace != "" {
			return c.principal.AllowsNamespace(authNamespace)
		}
		return c.principal.IsWildcard()
	}
}

func (c *wsClient) wantsTopic(topic string) bool {
	if len(c.topics) == 0 {
		return true
	}
	_, ok := c.topics[topic]
	return ok
}

// Close closes all active subscriber streams.
func (h *WSHub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	clients := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
		delete(h.clients, c)
		close(c.ch)
	}
	h.mu.Unlock()
	for _, c := range clients {
		if c.cancel != nil {
			c.cancel()
		}
	}
}

// PublishShutdownEvent fans one accepted worker shutdown lifecycle event out to WS clients.
// It is best-effort and never blocks the PubSub ACK path.
func (h *WSHub) PublishShutdownEvent(topic string, event registry.WorkerShutdownEvent) {
	if h == nil {
		return
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return
	}
	ts := event.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	h.Publish(WSEvent{
		Topic:     topic,
		Type:      event.Kind,
		Timestamp: ts.UTC(),
		Payload:   json.RawMessage(raw),
	})
}

// HandleWorkerLifecycle fans one worker lifecycle payload out to WS clients on topic.
func (h *WSHub) HandleWorkerLifecycle(topic string, rawData []byte) error {
	trimmed := strings.TrimSpace(string(rawData))
	if trimmed == "" {
		return nil
	}
	var ev registry.WorkerLifecycleEvent
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
		return fmt.Errorf("nib server: decode worker lifecycle event on %q: %w", topic, err)
	}
	ts := ev.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	frame := WSEvent{
		Topic:     topic,
		Type:      ev.Kind,
		Timestamp: ts.UTC(),
		Payload:   json.RawMessage(trimmed),
	}
	if isClusterWorkerLifecycle(ev) {
		h.PublishCluster(frame)
	} else {
		h.PublishAdminOnly(frame)
	}
	return nil
}

func isClusterWorkerLifecycle(ev registry.WorkerLifecycleEvent) bool {
	switch ev.Kind {
	case registry.WorkerEventDrained, registry.WorkerEventTaintsCleared, registry.WorkerEventLivenessChanged:
	default:
		return false
	}
	return ev.LeaseID == "" && ev.LeaseKey == "" && ev.RunID == "" && ev.NodeAddr == ""
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	principal, subprotocols, ok := s.authenticateWebSocket(r)
	if !ok || principal == nil {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}
	q, ok := parseRequestQuery(w, r)
	if !ok {
		return
	}
	connCtx, cancel := context.WithCancel(r.Context())
	defer cancel()
	topics := parseWSTopics(q.Get("topics"))
	sub, ch, subscribed := s.hub.subscribeForPrincipal(topics, principal, cancel)
	if !subscribed {
		writeAPIError(w, http.StatusServiceUnavailable, "SERVER_SHUTTING_DOWN", "server shutting down")
		return
	}
	defer s.hub.unsubscribe(sub)

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: subprotocols})
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()

	go drainWebSocket(conn, connCtx, cancel)
	writeWebSocketLoop(conn, connCtx, ch)
}

func (s *Server) authenticateWebSocket(r *http.Request) (*AuthPrincipal, []string, bool) {
	if s == nil || s.auth == nil {
		return nil, nil, false
	}
	tok, negotiated, hasToken := extractWebSocketAuth(r)
	var principal *AuthPrincipal
	if s.auth.tokenlessDev {
		principal = s.auth.devPrincipal()
	} else {
		if !hasToken {
			return nil, nil, false
		}
		var ok bool
		principal, ok = s.auth.authenticateToken(tok)
		if !ok {
			return nil, nil, false
		}
	}
	return principal, websocketSubprotocols(negotiated), true
}

func websocketSubprotocols(negotiated string) []string {
	if negotiated == "" {
		return nil
	}
	return []string{negotiated}
}

func drainWebSocket(conn *websocket.Conn, ctx context.Context, cancel context.CancelFunc) {
	defer cancel()
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
	}
}

func writeWebSocketLoop(conn *websocket.Conn, ctx context.Context, ch <-chan []byte) {
	for {
		select {
		case <-ctx.Done():
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return
		case msg, open := <-ch:
			if !open {
				_ = conn.Close(websocket.StatusGoingAway, "hub closed")
				return
			}
			writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := conn.Write(writeCtx, websocket.MessageText, msg)
			cancel()
			if err != nil {
				return
			}
		}
	}
}
